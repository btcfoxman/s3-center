package ui

import (
	"encoding/json"
	"github.com/afreidah/s3-orchestrator/internal/config"
	"github.com/afreidah/s3-orchestrator/internal/directupload"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTokenSecretAdminOnly(t *testing.T) {
	h, mux := newTestHandler(t)
	const key = "test-credential-just-a-fixture-1234"
	const path = "/ui/api/token-secret"
	h.tokens = directupload.NewTokenRegistry([]config.DirectUploadToken{{Name: "client", Token: key}}, nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, authedRequest(t, h, mux, "GET", "/ui/api/token-settings", nil))
	var out directupload.TokenSettings
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Hints["client"] != "test••••••••1234" || strings.Contains(w.Body.String(), key) {
		t.Fatal("unexpected settings result")
	}
	for _, tc := range []struct {
		mode   string
		status int
	}{{"anon", 401}, {"csrf", 403}, {"GET", 405}, {"stale", 409}, {"ok", 200}} {
		t.Run(tc.mode, func(t *testing.T) {
			rev := out.Revision
			if tc.mode == "stale" {
				rev = "old"
			}
			body := strings.NewReader(`{"name":"client","revision":"` + rev + `"}`)
			method := http.MethodPost
			if tc.mode == "GET" {
				method = http.MethodGet
			}
			r := authedRequest(t, h, mux, method, path, body)
			if tc.mode == "anon" {
				r.Header.Del("Cookie")
			}
			if tc.mode == "csrf" {
				r.Header.Del(csrfHeaderName)
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			if w.Code != tc.status || strings.Contains(w.Body.String(), key) != (w.Code == 200) {
				t.Fatal("unexpected response", w.Code)
			}
			if w.Code == 200 && w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("cacheable secret")
			}
		})
	}
}
