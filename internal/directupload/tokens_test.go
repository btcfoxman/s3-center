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

func TestTokenCopyLifecycle(t *testing.T) {
	_, store, _ := newManagerFixture(t)
	ctx := t.Context()
	known := "abcd" + strings.Repeat("a", 32) + "wxyz"
	next := strings.Repeat("b", 40)
	cfg := []config.DirectUploadToken{{Name: "configured", Token: known, Scopes: []string{"objects:list"}}}
	registry := func(master string) *TokenRegistry {
		r := NewTokenRegistry(cfg, store)
		if master != "" {
			if err := r.EnableSecretStorage(strings.Repeat(master, 32)); err != nil {
				t.Fatal(err)
			}
		}
		return r
	}
	r := registry("k")
	settings := func() TokenSettings {
		t.Helper()
		s, err := r.Settings(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	check := func(name, want string) {
		t.Helper()
		got, err := r.CopySecret(ctx, name, settings().Revision)
		if got != want || (want == "" && !errors.Is(err, ErrTokenPolicy)) || (want != "" && err != nil) {
			t.Fatal("unexpected copy result", name, err)
		}
		raw, _, err := store.GetRuntimeSetting(ctx, tokenSettingKey)
		if err != nil || strings.Contains(raw, known) || strings.Contains(raw, next) {
			t.Fatal("raw credential persisted")
		}
	}
	change := func(action, original, name, secret string) error {
		p := TokenPolicy{Name: name, Scopes: []string{"objects:list"}, Pools: []string{"oss-only"}}
		return r.Change(ctx, &TokenChange{Action: action, OriginalName: original, Policy: p, Revision: settings().Revision, Secret: secret}, nil)
	}
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	if settings().Hints["configured"] != "abcd••••••••wxyz" {
		t.Fatal("missing masked hint")
	}
	stale := settings().Revision
	must(change("update", "configured", "configured", ""))
	check("configured", known)
	must(change("update", "configured", "renamed", ""))
	r = registry("k")
	check("configured", "")
	check("renamed", known)
	must(change("update", "renamed", "renamed", next))
	if _, err := r.CopySecret(ctx, "renamed", stale); !errors.Is(err, ErrTokenConflict) {
		t.Fatal("accepted stale list")
	}
	must(change("update", "renamed", "renamed", ""))
	check("renamed", next)
	r = registry("z")
	check("renamed", "")
	if token, err := r.Authenticate(ctx, next, "objects:list"); err != nil || token == nil {
		t.Fatal("auth depends on copy key")
	}
	r = registry("k")
	must(change("delete", "renamed", "", ""))
	check("renamed", "")
	must(change("create", "", "new", known))
	check("new", known)
	r = registry("")
	must(change("create", "", "legacy", next))
	r = registry("k")
	check("legacy", "")
	if err := change("restore", "legacy", "", known); !errors.Is(err, ErrTokenPolicy) {
		t.Fatal("mismatch allowed")
	}
	before, err := r.Authenticate(ctx, next, "objects:list")
	must(err)
	must(change("restore", "legacy", "", next))
	after, err := r.Authenticate(ctx, next, "objects:list")
	must(err)
	if before == nil || after == nil || before.owner != after.owner {
		t.Fatal("changed identity")
	}
	check("legacy", next)
}
