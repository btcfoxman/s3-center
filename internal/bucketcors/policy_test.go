package bucketcors

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/afreidah/s3-orchestrator/internal/backend"
	"github.com/afreidah/s3-orchestrator/internal/config"
	"github.com/afreidah/s3-orchestrator/internal/store/sqlite"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

type testTarget struct {
	backend.ObjectBackend
	name       string
	vendor     string
	rules      []types.CORSRule
	needsToken bool
	writes     int
}

func (t *testTarget) ProviderName() string { return t.vendor }
func (t *testTarget) CORSIdentity() string { return "test/" + t.name }
func (t *testTarget) CORSBucket() string   { return t.name }
func (t *testTarget) ReadCORS(_ context.Context, token string) ([]types.CORSRule, error) {
	if t.needsToken && token != "temporary" {
		return nil, backend.ErrCORSAccess
	}
	return slices.Clone(t.rules), nil
}
func (t *testTarget) WriteCORS(_ context.Context, _ string, r []types.CORSRule) error {
	t.rules = slices.Clone(r)
	if t.vendor == config.OSS {
		for i := range t.rules {
			t.rules[i].ID = nil
		}
	}
	t.writes++
	return nil
}

type testFleet map[string]*testTarget

func (f testFleet) BackendOrder() []string {
	var keys []string
	for name := range f {
		keys = append(keys, name)
	}
	slices.Sort(keys)
	return keys
}
func (f testFleet) GetBackend(name string) (backend.ObjectBackend, error) { return f[name], nil }
func TestSharedPolicyAcrossExistingAndNewBuckets(t *testing.T) {
	ctx := t.Context()
	store, err := sqlite.NewStore(ctx, &config.DatabaseConfig{Path: filepath.Join(t.TempDir(), "policy.db")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	local := types.CORSRule{AllowedOrigins: []string{"https://local.example"}, AllowedMethods: []string{"PUT"}}
	read := types.CORSRule{AllowedOrigins: []string{"https://view.example"}, AllowedMethods: []string{"GET", "HEAD"}, AllowedHeaders: []string{"Range"}, ExposeHeaders: []string{"ETag", "Content-Range"}}
	f := testFleet{"a": {name: "a", rules: []types.CORSRule{local, read}}, "b": {name: "b", rules: []types.CORSRule{local}, needsToken: true}}
	s := Service{Store: store, Fleet: f}
	p, err := s.Policy(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Change(ctx, "create", nil, read, p.Revision); err != nil {
		t.Fatal(err)
	}
	if err = s.Change(ctx, "create", nil, read, p.Revision); !errors.Is(err, ErrConflict) {
		t.Fatal("stale edit accepted")
	}
	s.SyncFleet(ctx, false)
	if f["a"].writes != 0 || f["b"].writes != 0 {
		t.Fatal("duplicate or unauthorized write")
	}
	status := s.Targets(ctx, p)
	if len(status) != 2 || status[0].State != "verified" || status[1].State != "authorization_required" {
		t.Fatal(status)
	}
	f["c"] = &testTarget{name: "c"}
	if err = s.Sync(ctx, f["b"], "temporary", true); err != nil {
		t.Fatal(err)
	}
	s.SyncFleet(ctx, false)
	if len(f["b"].rules) != 2 || !sameRule(f["b"].rules[1], local) || len(f["c"].rules) != 1 {
		t.Fatal("failed to merge or inherit")
	}
	p, _ = s.Policy(ctx)
	index := 0
	if err = s.Change(ctx, "delete", &index, types.CORSRule{}, p.Revision); err != nil {
		t.Fatal(err)
	}
	if err = s.Sync(ctx, f["b"], "temporary", true); err != nil {
		t.Fatal(err)
	}
	s.SyncFleet(ctx, false)
	if len(f["a"].rules) != 2 || len(f["b"].rules) != 1 || !sameRule(f["b"].rules[0], local) || len(f["c"].rules) != 0 {
		t.Fatal("removal affected bucket-local policy")
	}
}

func TestProviderRulesAndOSSOwnership(t *testing.T) {
	ctx := t.Context()
	store, e := sqlite.NewStore(ctx, &config.DatabaseConfig{Path: filepath.Join(t.TempDir(), "policy.db")}, nil)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(store.Close)
	local := types.CORSRule{AllowedOrigins: []string{"https://local.test"}, AllowedMethods: []string{"GET"}}
	desired := types.CORSRule{AllowedOrigins: []string{"https://web.test"}, AllowedMethods: []string{"PUT"}}
	f := testFleet{"oss": {name: "oss", vendor: config.OSS, rules: []types.CORSRule{local}}, "cos": {name: "cos", vendor: config.COS}}
	svc := Service{Store: store, Fleet: f}
	ali := svc.ForProvider(config.OSS)
	p, e := ali.Policy(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if e = ali.Change(ctx, "create", nil, desired, p.Revision); e != nil {
		t.Fatal(e)
	}
	if targets := ali.Targets(ctx, p); len(targets) != 1 || targets[0].State != "pending" {
		t.Fatal(targets)
	}
	svc.SyncFleet(ctx, false)
	if targets := ali.Targets(ctx, p); len(targets) != 1 || targets[0].State != "verified" || len(f["oss"].rules) != 2 || f["cos"].writes != 0 {
		t.Fatal(targets)
	}
	p, _ = ali.Policy(ctx)
	i := 0
	if e = ali.Change(ctx, "delete", &i, types.CORSRule{}, p.Revision); e != nil {
		t.Fatal(e)
	}
	svc.SyncFleet(ctx, false)
	if len(f["oss"].rules) != 1 || !sameRule(f["oss"].rules[0], local) {
		t.Fatal("retired rules or changed local rules")
	}

	shared, err := svc.Policy(ctx)
	if err != nil {
		t.Fatal(err)
	}
	desired.AllowedHeaders = []string{"Content-Type", "X-Amz-Meta-Upload-Id"}
	if err = svc.Change(ctx, "create", nil, desired, shared.Revision); err != nil {
		t.Fatal(err)
	}
	svc.SyncFleet(ctx, false)
	for name, marker := range map[string]string{"oss": "x-oss-meta-upload-id", "cos": "x-cos-meta-upload-id"} {
		rules := f[name].rules
		if len(rules) == 0 || !slices.Equal(rules[0].AllowedHeaders, append(slices.Clone(desired.AllowedHeaders), marker)) {
			t.Fatal(name, rules)
		}
	}
	shared, err = svc.Policy(ctx)
	if err != nil || len(shared.Rules) != 1 || len(shared.Rules[0].AllowedHeaders) != 2 {
		t.Fatal(shared, err)
	}
}

func TestMergeCopiedRulesAcrossScopes(t *testing.T) {
	globalID, vendorID := "global", "vendor"
	a := types.CORSRule{ID: &globalID, AllowedOrigins: []string{"https://client.example"}, AllowedMethods: []string{"PUT"}, AllowedHeaders: []string{"Content-Type", "X-Oss-Meta-Upload-Id"}}
	b := a
	b.ID = &vendorID
	b.AllowedHeaders = []string{"x-oss-meta-upload-id", "content-type"}
	p := Policy{Rules: []types.CORSRule{a, b}}
	merged := Merge([]types.CORSRule{b}, p)
	if len(merged) != 1 || !sameRule(merged[0], a) {
		t.Fatal("overlapping copies should produce one effective rule")
	}
	p.Rules = []types.CORSRule{b}
	p.Retired = []string{globalID}
	remaining := Merge(merged, p)
	if len(remaining) != 1 || remaining[0].ID != &vendorID {
		t.Fatal("retiring global copy removed provider rule")
	}
	local := a
	local.ID = nil
	if got := Merge([]types.CORSRule{local}, p); len(got) != 1 || got[0].ID != nil {
		t.Fatal("local rule changed ownership")
	}
	b.AllowedOrigins = []string{"https://other.example"}
	if len(Merge(nil, Policy{Rules: []types.CORSRule{a, b}})) != 2 {
		t.Fatal("distinct rules must be retained")
	}
}
