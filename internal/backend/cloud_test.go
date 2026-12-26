package backend

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/afreidah/s3-orchestrator/internal/config"
)

func TestCloudDirectSigning(t *testing.T) {
	for _, provider := range []string{config.OSS, config.COS} {
		for _, domain := range []string{"", "https://media.example.com"} {
			t.Run(provider+domain, func(t *testing.T) {
				c := config.BackendConfig{Name: "test", Provider: provider, AccountID: "12345678", Bucket: "media-12345678", Region: "cn-hangzhou", AccessKeyID: "fake-id", SecretAccessKey: "fake-secret", CustomDomain: domain}
				if provider == config.COS {
					c.Region = "ap-guangzhou"
				}
				ctx := t.Context()
				storage, e := NewStorage(ctx, &c)
				if e != nil {
					t.Fatal(e)
				}
				b := storage.(*cloudBackend)
				v, e := b.PresignPutObject(ctx, "__objects/key.png", "image/png", "marker", time.Hour)
				if e != nil {
					t.Fatal(e)
				}
				prefix := "x-oss"
				if provider == config.COS {
					prefix = "x-cos"
				}
				if v.Headers.Get(prefix+"-meta-upload-id") != "marker" || v.Headers.Get("Content-Type") != "image/png" || v.Headers.Get("Host") != "" {
					t.Error("missing upload marker or incorrect browser headers")
				}
				get, eg := b.PresignGetObject(ctx, "__objects/key.png", time.Hour)
				head, eh := b.PresignHeadObject(ctx, "__objects/key.png", time.Hour)
				part, ep := b.PresignUploadPart(ctx, "__objects/key.png", "up+id", 2, time.Hour)
				if eg != nil || eh != nil || ep != nil {
					t.Fatal("signing failed", eg, eh, ep)
				}
				for method, p := range map[string]*PresignedRequest{"GET": get, "HEAD": head, "PUT": v, "PART": part} {
					u, err := url.Parse(p.URL)
					if err != nil {
						t.Fatal("bad URL")
					}
					if domain != "" && "https://"+u.Host != domain || domain == "" && !strings.HasPrefix(u.Host, c.Bucket+".") || u.Path != "/__objects/key.png" || u.RawQuery == "" || strings.Contains(p.URL, c.SecretAccessKey) {
						t.Error("unexpected signed endpoint", method, u.Host, u.Path)
					}
					if method == "PART" && (u.Query().Get("partNumber") != "2" || u.Query().Get("uploadId") != "up+id") {
						t.Error("bad part query")
					}
					if method == "PART" && provider == config.COS && u.Query().Get("q-url-param-list") != "partnumber;uploadid" {
						t.Error("COS part signature does not cover both parameters")
					}
					if method != "PART" && p.Method != method {
						t.Error("wrong method", method)
					}
				}
			})
		}
	}
}
