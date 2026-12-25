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
	rules      []types.CORSRule
	needsToken bool
	writes     int
}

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
	available, err := s.Eligible(ctx, f.BackendOrder())
	if err != nil || !slices.Equal(available, []string{"a"}) {
		t.Fatal(available, err)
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
