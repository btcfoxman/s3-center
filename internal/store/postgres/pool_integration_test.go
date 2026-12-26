//go:build integration

package postgres

import (
	"errors"
	"testing"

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
