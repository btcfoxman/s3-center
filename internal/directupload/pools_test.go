package directupload

import (
	"errors"
	"github.com/afreidah/s3-orchestrator/internal/backend"
	"github.com/afreidah/s3-orchestrator/internal/config"
	"github.com/afreidah/s3-orchestrator/internal/store/core"
	"slices"
	"testing"
	"time"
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
	if _, e = s.CommitUpload(a, x.Session.ID, 1, "etag"); e != nil {
		t.Fatal(e)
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
}
