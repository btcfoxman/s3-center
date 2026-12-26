package config

import (
	"strings"
	"testing"
)

func TestValidateIndexOnlyModeAcceptsControlPlaneOnlyFeatures(t *testing.T) {
	t.Parallel()
	cfg := Config{DirectUpload: DirectUploadConfig{Enabled: true, IndexOnly: true}}
	if errs := cfg.validateIndexOnlyMode(); len(errs) != 0 {
		t.Fatalf("valid index-only config returned errors: %v", errs)
	}
}

func TestValidateIndexOnlyModeRejectsBodyTransformFeatures(t *testing.T) {
	t.Parallel()
	cfg := Config{
		DirectUpload: DirectUploadConfig{IndexOnly: true},
		Encryption:   EncryptionConfig{Enabled: true},
		Compression:  CompressionConfig{Enabled: true},
		Cache:        CacheConfig{Enabled: true},
		Replication:  ReplicationConfig{Factor: 2},
		Rebalance:    RebalanceConfig{Enabled: true},
		Integrity:    IntegrityConfig{Enabled: true},
	}
	errs := cfg.validateIndexOnlyMode()
	if len(errs) != 7 {
		t.Fatalf("index-only validation returned %d errors, want 7: %v", len(errs), errs)
	}
	joined := make([]string, len(errs))
	for i := range errs {
		joined[i] = errs[i].Error()
	}
	message := strings.Join(joined, "\n")
	for _, field := range []string{"direct_upload.enabled", "encryption.enabled", "compression.enabled", "cache.enabled", "replication.factor", "rebalance.enabled", "integrity.enabled"} {
		if !strings.Contains(message, field) {
			t.Errorf("validation errors do not mention %s: %s", field, message)
		}
	}
}

func TestDirectUploadChangesRequireRestart(t *testing.T) {
	t.Parallel()
	oldConfig := Config{DirectUpload: DirectUploadConfig{Enabled: true, Tokens: []DirectUploadToken{{Name: "client", Token: "old"}}}}
	newConfig := oldConfig
	newConfig.DirectUpload.Tokens = []DirectUploadToken{{Name: "client", Token: "rotated"}}
	changed := NonReloadableFieldsChanged(&oldConfig, &newConfig)
	for _, field := range changed {
		if field == "direct_upload" {
			return
		}
	}
	t.Fatalf("direct upload token rotation was not marked non-reloadable: %v", changed)
}

func TestDirectUploadPoolValidation(t *testing.T) {
	cfg := DirectUploadConfig{Enabled: true, Tokens: []DirectUploadToken{{Name: "app", Token: "example"}}}
	if errs := cfg.setDefaultsAndValidate(); len(errs) > 0 {
		t.Fatal(errs)
	}
	cfg.Tokens[0].Pools = []string{}
	if len(cfg.setDefaultsAndValidate()) == 0 {
		t.Fatal("explicit empty pools must not grant legacy access")
	}
	cfg.Tokens[0].Pools = []string{"r2-only"}
	for _, pool := range []StoragePool{
		{ID: "r2-only", Name: "shadow", Backends: []string{"other"}},
		{ID: "media", Name: "invalid", Providers: []string{"wrong"}},
		{ID: "media", Name: "mixed", Providers: []string{COS}, Backends: []string{"other"}},
	} {
		cfg.Pools = []StoragePool{pool}
		if len(cfg.setDefaultsAndValidate()) == 0 {
			t.Fatal("accepted invalid pool", pool)
		}
	}
}
