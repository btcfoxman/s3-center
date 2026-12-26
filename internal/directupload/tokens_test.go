package directupload

import (
	"errors"
	"github.com/afreidah/s3-orchestrator/internal/config"
	"strings"
	"testing"
)

func TestTokenPolicyRotationRevocationAndStaleEdits(t *testing.T) {
	_, store, _ := newManagerFixture(t)
	cfg := []config.DirectUploadToken{{Name: "existing", Token: "old-config-secret", Scopes: []string{"objects:list"}}}
	registry := NewTokenRegistry(cfg, store)
	ctx := t.Context()
	buckets := []string{"assets"}
	list, rev, err := registry.List(ctx)
	if err != nil || len(list) != 1 {
		t.Fatal("missing configured credential", err)
	}
	policy := TokenPolicy{"existing", []string{"uploads:read"}, buckets, []string{"results/"}, nil, ""}
	edit := TokenChange{Action: "update", OriginalName: "existing", Revision: rev, Policy: policy}
	if err := registry.Change(ctx, &edit, buckets); err != nil {
		t.Fatal(err)
	}
	if err := registry.Change(ctx, &edit, buckets); !errors.Is(err, ErrTokenConflict) {
		t.Fatal("stale edit accepted", err)
	}
	check := func(secret, scope string, want bool) {
		t.Helper()
		entry, err := NewTokenRegistry(cfg, store).Authenticate(ctx, secret, scope)
		if err != nil || (entry != nil) != want {
			t.Fatal("unexpected authentication outcome", scope, want, err)
		}
	}
	check(cfg[0].Token, "uploads:read", true)
	check(cfg[0].Token, "objects:list", false)
	cfg[0].Token = "updated-yaml-secret"
	registry = NewTokenRegistry(cfg, store)
	check(cfg[0].Token, "uploads:read", true)
	_, edit.Revision, _ = registry.List(ctx)
	edit.Secret = strings.Repeat("A", 32)
	if err := registry.Change(ctx, &edit, buckets); err != nil {
		t.Fatal(err)
	}
	check(cfg[0].Token, "uploads:read", false)
	check(edit.Secret, "uploads:read", true)
	raw, _, err := store.GetRuntimeSetting(ctx, tokenSettingKey)
	if err != nil || strings.Contains(raw, edit.Secret) || strings.Contains(raw, cfg[0].Token) {
		t.Fatal("unexpected persisted secret", err)
	}
	_, edit.Revision, _ = registry.List(ctx)
	duplicate := TokenChange{Action: "create", Policy: TokenPolicy{Name: "duplicate", Scopes: policy.Scopes}, Secret: edit.Secret, Revision: edit.Revision}
	if err := registry.Change(ctx, &duplicate, buckets); !errors.Is(err, ErrTokenPolicy) {
		t.Fatal("duplicate secret accepted", err)
	}
	edit.Action = "delete"
	if err := registry.Change(ctx, &edit, buckets); err != nil {
		t.Fatal(err)
	}
	check(edit.Secret, "uploads:read", false)
	check(cfg[0].Token, "objects:list", false)
	if err := store.SetRuntimeSetting(ctx, tokenSettingKey, "invalid"); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Authenticate(ctx, cfg[0].Token, "objects:list"); !errors.Is(err, ErrTokenStore) {
		t.Fatal("invalid registry did not fail closed")
	}
}
