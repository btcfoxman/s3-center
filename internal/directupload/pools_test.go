package directupload

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/afreidah/s3-orchestrator/internal/backend"
	"github.com/afreidah/s3-orchestrator/internal/config"
	"github.com/afreidah/s3-orchestrator/internal/store/core"
)

type namedFake struct {
	*fakeDirectBackend
	provider string
}

func (f namedFake) ProviderName() string { return f.provider }

func TestPoolBoundaries(t *testing.T) {
	m, s, f := newManagerFixture(t)
	ctx := t.Context()
	if e := s.SyncQuotaLimits(ctx, []config.BackendConfig{{Name: "oss", QuotaGroup: "oss", BillingPolicy: "metered"}}); e != nil {
		t.Fatal(e)
	}
	fleet := staticFleet{order: []string{"r2-one", "oss"}, backends: map[string]backend.ObjectBackend{"r2-one": namedFake{f, "cloudflare_r2"}, "oss": namedFake{newFakeDirectBackend(), config.OSS}}}
	m.fleet = fleet
	m.sharedCORS.Fleet = fleet
	m.Tokens.fleet = fleet
	pool := config.StoragePool{ID: "private", Name: "private", Backends: []string{"oss"}}
	if e := m.Tokens.ChangePool(ctx, "create", PoolRevision(""), pool); e != nil {
		t.Fatal(e)
	}
	for _, tc := range []struct{ pools, want []string }{{nil, []string{"r2-one"}}, {[]string{"oss-cos"}, []string{"oss"}}, {[]string{"cos-only"}, nil}, {[]string{"private", "r2-only"}, fleet.order}} {
		sc, e := m.Tokens.Scope(ctx, &TokenPolicy{Pools: tc.pools})
		if e != nil || !slices.Equal(sc.Backends, tc.want) {
			t.Fatal(sc, e)
		}
	}
	a := core.WithScope(ctx, &core.StorageScope{Owner: "a", Backends: []string{"r2-one"}})
	b := core.WithScope(ctx, &core.StorageScope{Owner: "b", Backends: []string{"oss"}})
	req := CreateRequest{Bucket: "assets", Key: "a.png", IdempotencyKey: "same", ContentType: "image/png", Size: 1}
	x, e := m.Create(a, req)
	if e != nil {
		t.Fatal(e)
	}
	y, e := m.Create(b, req)
	if e != nil {
		t.Fatal(e)
	}
	if x.Session.ID == y.Session.ID || y.Session.BackendName != "oss" || SessionAllowed(core.Scope(a), y.Session) {
		t.Fatal("cross token session")
	}
	if _, e = m.Get(b, x.Session.ID); !errors.Is(e, core.ErrUploadSessionNotFound) {
		t.Fatal("cross-pool get", e)
	}
	if e = m.Abort(a, y.Session.ID); !errors.Is(e, core.ErrUploadSessionNotFound) {
		t.Fatal("cross-pool abort", e)
	}
	if _, e = m.PresignMultipartPart(b, x.Session.ID, 1); !errors.Is(e, core.ErrUploadSessionNotFound) {
		t.Fatal("cross-pool part", e)
	}
	if _, e = s.CommitUpload(b, x.Session.ID, 1, "etag"); !errors.Is(e, core.ErrOutsidePool) {
		t.Fatal("commit outside pool", e)
	}
	if _, e = s.CommitUpload(a, x.Session.ID, 1, "etag"); e != nil {
		t.Fatal(e)
	}
	page, err := m.ListIndex(a, "assets", "A.", "", 1)
	if err != nil || len(page.Objects) != 0 || page.IsTruncated {
		t.Fatal("prefix permissions must be case-sensitive", page, err)
	}
	if _, e = s.CommitUpload(b, y.Session.ID, 1, "etag"); !errors.Is(e, core.ErrOutsidePool) {
		t.Fatal("concurrent overwrite", e)
	}
	if _, e = m.Create(b, req); !errors.Is(e, core.ErrOutsidePool) {
		t.Fatal("overwrite", e)
	}
	if _, e = s.DeleteObject(b, "assets/a.png"); !errors.Is(e, core.ErrOutsidePool) {
		t.Fatal("delete", e)
	}
	if _, e = m.PresignAccess(b, &AccessRequest{Bucket: "assets", Key: req.Key, Method: "GET", Expires: time.Minute}); !errors.Is(e, core.ErrObjectNotFound) {
		t.Fatal("read", e)
	}
	for _, sc := range []*core.StorageScope{core.Scope(b), {Owner: "x"}} {
		page, e := m.ListIndex(core.WithScope(ctx, sc), "assets", "", "", 1)
		if e != nil || len(page.Objects) != 0 || page.IsTruncated {
			t.Fatal(page, e)
		}
	}
	if _, allowed, e := m.Tokens.recoveryScope(ctx, y.Session); allowed || e != nil {
		t.Fatal("revoked session", e)
	}
	if e = s.AbortUpload(ctx, y.Session.ID, "expired", true); e != nil {
		t.Fatal(e)
	}
	if _, e = s.CommitUpload(b, y.Session.ID, 1, "etag"); !errors.Is(e, core.ErrUploadSessionConflict) {
		t.Fatal("late commit", e)
	}
}

func TestPoolChangesRecheckSessionAccess(t *testing.T) {
	m, _, _ := newManagerFixture(t)
	ctx := t.Context()
	pool := config.StoragePool{ID: "team", Name: "Team", Backends: []string{"r2-one"}}
	if err := m.Tokens.ChangePool(ctx, "create", PoolRevision(""), pool); err != nil {
		t.Fatal(err)
	}
	_, rev, err := m.Tokens.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	change := &TokenChange{Action: "create", Revision: rev, Secret: "token-for-a-test-of-pool-changes", Policy: TokenPolicy{Name: "app", Scopes: []string{"uploads:write"}, Pools: []string{pool.ID}}}
	if err = m.Tokens.Change(ctx, change, nil); err != nil {
		t.Fatal(err)
	}
	policy, err := m.Tokens.Authenticate(ctx, change.Secret, "uploads:write")
	if err != nil || policy == nil {
		t.Fatal("authentication failed", err)
	}
	scope, err := m.Tokens.Scope(ctx, policy)
	if err != nil {
		t.Fatal(err)
	}
	upload, err := m.Create(core.WithScope(ctx, scope), CreateRequest{Bucket: "assets", Key: "photo", IdempotencyKey: "first", Size: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, e := m.Tokens.recoveryScope(ctx, upload.Session); !ok || e != nil {
		t.Fatal("active session denied", e)
	}
	_, raw, err := m.Tokens.Pools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Tokens.ChangePool(ctx, "delete", PoolRevision(raw), pool); !errors.Is(err, ErrTokenConflict) {
		t.Fatal("deleted pool in use", err)
	}
	pool.Backends = nil
	pool.Providers = []string{config.COS}
	if err = m.Tokens.ChangePool(ctx, "update", PoolRevision(raw), pool); err != nil {
		t.Fatal(err)
	}
	if _, ok, e := m.Tokens.recoveryScope(ctx, upload.Session); ok || e != nil {
		t.Fatal("recovery ignored pool update", e)
	}
	scope, err = m.Tokens.Scope(ctx, policy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.Get(core.WithScope(ctx, scope), upload.Session.ID); !errors.Is(err, core.ErrUploadSessionNotFound) {
		t.Fatal("session visible after narrowing pool", err)
	}
}
