package bucketcors

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/afreidah/s3-orchestrator/internal/backend"
	"github.com/afreidah/s3-orchestrator/internal/config"
	"github.com/afreidah/s3-orchestrator/internal/store/sqlite"
)

func TestR2GrantPersistenceAndIsolation(t *testing.T) {
	ctx := t.Context()
	store, err := sqlite.NewStore(ctx, &config.DatabaseConfig{Path: filepath.Join(t.TempDir(), "settings.db")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	master, account, other := strings.Repeat("m", 32), strings.Repeat("a", 32), strings.Repeat("b", 32)
	g, err := NewR2Grants(store, master)
	if err != nil {
		t.Fatal(err)
	}
	grant := R2Grant{ID: "management-id", Token: "test-credential"}
	if err := g.Save(ctx, account, "", grant); err != nil {
		t.Fatal(err)
	}
	if err := g.Save(ctx, account, "", grant); err == nil {
		t.Fatal("stale write succeeded")
	}
	restarted, err := NewR2Grants(store, master)
	if err != nil {
		t.Fatal(err)
	}
	saved, ciphertext, err := restarted.Load(ctx, account)
	if err != nil || saved != grant || ciphertext == "" || strings.Contains(ciphertext, grant.Token) || strings.Contains(ciphertext, grant.ID) {
		t.Fatal("grant encryption or recovery failed")
	}
	s := Service{Store: store, R2: restarted}
	const suffix = ".r2.cloudflarestorage.com"
	for _, tc := range []struct{ provider, host, explicit, want string }{
		{"cloudflare_r2", account + suffix, "", grant.Token},
		{"cloudflare_r2", account + ".eu" + suffix, "", grant.Token},
		{"cloudflare_r2", account + suffix, "manual", "manual"},
		{"cloudflare_r2", other + suffix, "", ""},
		{"cloudflare_r2", account + suffix + ".example.org", "", ""},
		{config.OSS, account + suffix, "", ""},
		{config.COS, account + suffix, "", ""},
		{"", account + suffix, "", ""},
	} {
		b, err := backend.NewS3Backend(ctx, &config.BackendConfig{Provider: tc.provider, Endpoint: "https://" + tc.host, Region: "auto", AccessKeyID: "access", SecretAccessKey: "secret", Bucket: "data"})
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.ForProvider("cloudflare_r2").ManagementToken(ctx, b, tc.explicit)
		if err != nil || got != tc.want {
			t.Errorf("unexpected credential selection for %s %s", tc.provider, tc.host)
		}
	}
	if err := store.SetRuntimeSetting(ctx, r2Key(other), ciphertext); err != nil {
		t.Fatal(err)
	}
	if got, _, err := g.Load(ctx, other); err == nil || got.Token != "" {
		t.Fatal("cross-account substitution succeeded")
	}
	wrong, err := NewR2Grants(store, strings.Repeat("y", 32))
	if err != nil {
		t.Fatal(err)
	}
	if got, _, err := wrong.Load(ctx, account); err == nil || got.Token != "" {
		t.Fatal("wrong master key accepted")
	}
}
