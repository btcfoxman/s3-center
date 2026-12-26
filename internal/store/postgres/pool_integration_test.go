//go:build integration

package postgres

import (
	"errors"
	"testing"
	"time"

	"github.com/afreidah/s3-orchestrator/internal/config"
	"github.com/afreidah/s3-orchestrator/internal/store/core"
)

func TestPoolVisibilityBeforePagination(t *testing.T) {
	s := adapterPgStore(t)
	ctx := t.Context()
	prefix := "pool-boundary/"
	for _, item := range []struct{ key, name string }{{"a", "pool-a"}, {"b", "pool-b"}, {"c", "pool-a"}} {
		_, err := s.pool.Exec(ctx, `INSERT INTO backend_quotas(backend_name,bytes_limit,bytes_used) VALUES($1,1000,0) ON CONFLICT DO NOTHING`, item.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.RecordObject(ctx, prefix+item.key, item.name, 1, nil); err != nil {
			t.Fatal(err)
		}
	}
	defer func() { _, _ = s.DeleteObjectsBatch(ctx, []string{prefix + "a", prefix + "b", prefix + "c"}) }()
	scoped := core.WithScope(ctx, &core.StorageScope{Owner: "test", Backends: []string{"pool-b"}})
	page, err := s.ListObjects(scoped, prefix, "", 1)
	if err != nil || len(page.Objects) != 1 || page.Objects[0].ObjectKey != prefix+"b" || page.IsTruncated {
		t.Fatal(page, err)
	}
	if _, err = s.DeleteObject(scoped, prefix+"a"); !errors.Is(err, core.ErrOutsidePool) {
		t.Fatal(err)
	}
}

func TestLegacyReservationRetry(t *testing.T) {
	s := adapterPgStore(t)
	ctx := t.Context()
	const name = "legacy-upgrade"
	if err := s.SyncQuotaLimits(ctx, []config.BackendConfig{{Name: name, QuotaGroup: name, QuotaBytes: 1024, RawLimitBytes: 1024, BillingPolicy: "free_capped"}}); err != nil {
		t.Fatal(err)
	}
	params := core.ReserveUploadParams{ID: "old-session", IdempotencyKey: "legacy-request", LogicalKey: "assets/original", PhysicalKey: "__objects/original", DeclaredBytes: 5, ExpiresAt: time.Now().Add(time.Hour), Candidates: []string{name}}
	old, err := s.ReserveUpload(ctx, &params)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.AbortUpload(ctx, old.ID, "test cleanup", false) }()
	params.LegacyIdempotencyKey = params.IdempotencyKey
	params.IdempotencyKey = "pool2:client:request"
	params.ID = "new-session"
	got, err := s.ReserveUpload(ctx, &params)
	if err != nil || got.ID != old.ID {
		t.Fatal("failed to resume existing upload", err)
	}
	params.LegacyIdempotencyKey = ""
	got, err = s.ReserveUpload(ctx, &params)
	if err != nil || got.ID != params.ID {
		t.Fatal("fresh upload failed", err)
	}
	if err = s.AbortUpload(ctx, got.ID, "test cleanup", false); err != nil {
		t.Fatal(err)
	}
}
