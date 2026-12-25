package backend

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type corsTransport func(*http.Request) (*http.Response, error)

func (f corsTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCloudflareCORSPolicyResponses(t *testing.T) {
	const noPolicy = `{"success":false,"errors":[{"code":10059,"message":"The CORS configuration does not exist."}]}`
	for _, tc := range []struct {
		name, method    string
		status          int
		body, wantError string
		wantRules       int
	}{
		{"first policy", "GET", 404, noPolicy, "", 0},
		{"missing bucket", "GET", 404, `{"success":false,"errors":[{"code":10006}]}`, "10006", 0},
		{"ambiguous errors", "GET", 404, `{"success":false,"errors":[{"code":10059},{"code":10006}]}`, "HTTP 404", 0},
		{"missing envelope", "GET", 404, `{"errors":[{"code":10059}]}`, "HTTP 404", 0},
		{"proxy error", "GET", 404, "not found", "HTTP 404", 0},
		{"write failure", "PUT", 404, noPolicy, "PUT", 0},
		{"access denied", "GET", 403, noPolicy, ErrCORSAccess.Error(), 0},
		{"write success", "PUT", 204, "", "", 0},
		{"existing rules", "GET", 200, `{"success":true,"result":{"rules":[{"allowed":{"origins":["https://existing.example"],"methods":["GET"]}}]}}`, "", 1},
		{"invalid policy", "GET", 200, `{"success":true,"result":{}}`, "规则列表", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := strings.Repeat("a", 32)
			transport := corsTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() != "https://api.cloudflare.com/client/v4/accounts/"+account+"/r2/buckets/test-bucket/cors" || r.Method != tc.method ||
					r.Header.Get("Authorization") != "Bearer test-token" || r.Header.Get("cf-r2-jurisdiction") != "eu" {
					return nil, errors.New("unexpected Cloudflare request")
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			b := &S3Backend{client: s3.New(s3.Options{HTTPClient: &http.Client{Transport: transport}}), bucket: "test-bucket", endpoint: "https://" + account + ".eu.r2.cloudflarestorage.com"}
			if tc.method == "PUT" {
				err := b.WriteCORS(context.Background(), "test-token", nil)
				if tc.wantError == "" && err != nil || tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
					t.Fatalf("write error = %v, want %q", err, tc.wantError)
				}
				return
			}
			rules, err := b.ReadCORS(context.Background(), "test-token")
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("error = %v, want %q", err, tc.wantError)
				}
			} else if err != nil || rules == nil || len(rules) != tc.wantRules {
				t.Fatalf("rules = %+v, error = %v", rules, err)
			}
		})
	}
}
