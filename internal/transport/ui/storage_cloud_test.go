package ui

import (
	"bytes"
	"os"
	"testing"

	"github.com/afreidah/s3-orchestrator/internal/proxy/dashboard"
	"github.com/afreidah/s3-orchestrator/internal/store/core"
)

func TestStorageCloudDashboard(t *testing.T) {
	var body bytes.Buffer
	page := dashboardPage{Data: &dashboard.Data{TopLevelEntries: &core.DirectoryListResult{}}, Buckets: []string{"assets"}, ManagedBackendsEnabled: true, CloudflareOAuthEnabled: true, DirectUploadEnabled: true, IndexOnly: true}
	if e := loadTemplates().ExecuteTemplate(&body, "dashboard.html", page); e != nil {
		t.Fatal(e)
	}
	for _, field := range []string{"cloud-provider", "ss-token-pools", "pool-members", "ss-pool-tab", "oauth-start-form", "name=\"region\""} {
		if !bytes.Contains(body.Bytes(), []byte(field)) {
			t.Errorf("missing %s", field)
		}
	}
	if file := os.Getenv("S3C_TEST_DASHBOARD"); file != "" {
		if err := os.WriteFile(file, body.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
}
