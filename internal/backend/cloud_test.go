package backend

import (
	"io"
	"net/http"
	"net/url"
	"slices"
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

func TestNativeOSSProbe(t *testing.T) {
	for _, tc := range []string{"ok", "forbidden", "missing-etag"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			c := config.BackendConfig{Name: "test", Provider: config.OSS, AccountID: "12345678", Region: "cn-hangzhou", Bucket: "test-images", AccessKeyID: "test", SecretAccessKey: "fixture"}
			v, err := NewStorage(ctx, &c)
			if err != nil {
				t.Fatal(err)
			}
			b := v.(*cloudBackend)
			const origin = "https://web.example.org"
			var methods []string
			var marker, key string
			b.client.Transport = corsTransport(func(r *http.Request) (*http.Response, error) {
				methods = append(methods, r.Method)
				if r.URL.Host != "test-images.oss-cn-hangzhou.aliyuncs.com" || r.Method != "DELETE" && (r.Header.Get("Origin") != origin || r.URL.Query().Get("x-oss-signature") == "") {
					t.Error("incorrect signing or endpoint")
				}
				status, body := 200, ""
				h := http.Header{}
				h.Set("Access-Control-Allow-Origin", origin)
				if key != "" && r.URL.Path != key {
					t.Error("changed object")
				}
				switch r.Method {
				case "PUT":
					key = r.URL.Path
					marker = r.Header.Get("x-oss-meta-upload-id")
					if marker == "" {
						t.Fatal("missing marker")
					}
					h.Set("ETag", "object-tag")
					if tc != "missing-etag" {
						h.Set("Access-Control-Expose-Headers", "ETag")
					}
					if tc == "forbidden" {
						status, body = 403, "<Error><Code>PublicEndpointForbidden</Code><Message>hidden</Message></Error>"
					}
				case "GET":
					status, body = 206, marker[:1]
				case "HEAD":
					h.Set("x-oss-meta-upload-id", marker)
				case "DELETE":
					status = 204
				}
				return &http.Response{Request: r, StatusCode: status, Header: h, ContentLength: int64(len(body)), Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			err = b.VerifyNativeOSS(ctx, origin)
			switch tc {
			case "ok":
				if err != nil || !slices.Equal(methods, []string{"PUT", "HEAD", "GET", "DELETE"}) {
					t.Fatal(err, methods)
				}
			case "forbidden":
				if err == nil || !strings.Contains(err.Error(), "PublicEndpointForbidden") || strings.Contains(err.Error(), "hidden") || len(methods) != 1 {
					t.Fatal(err, methods)
				}
			case "missing-etag":
				if err == nil || !slices.Equal(methods, []string{"PUT", "DELETE"}) {
					t.Fatal(err, methods)
				}
			}
		})
	}
}
