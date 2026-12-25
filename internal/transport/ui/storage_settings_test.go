package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/afreidah/s3-orchestrator/internal/backend"
	"github.com/afreidah/s3-orchestrator/internal/config"
	"github.com/afreidah/s3-orchestrator/internal/store/sqlite"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

type corsFixture struct {
	backend.ObjectBackend
	rules      []types.CORSRule
	needsToken bool
}

func (f *corsFixture) CORSBucket() string                               { return "physical-bucket" }
func (f *corsFixture) CORSIdentity() string                             { return "test/physical-bucket" }
func (f *corsFixture) BackendOrder() []string                           { return []string{"r2"} }
func (f *corsFixture) GetBackend(string) (backend.ObjectBackend, error) { return f, nil }
func (f *corsFixture) ReadCORS(_ context.Context, token string) ([]types.CORSRule, error) {
	if f.needsToken && token != "accepted" {
		return nil, backend.ErrCORSAccess
	}
	return append([]types.CORSRule{}, f.rules...), nil
}

func TestBucketCORSReadOnlyFallback(t *testing.T) {
	h, mux := newTestHandler(t)
	store, err := sqlite.NewStore(t.Context(), &config.DatabaseConfig{Path: filepath.Join(t.TempDir(), "metadata.db")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	f := &corsFixture{needsToken: true, rules: []types.CORSRule{{AllowedMethods: []string{"PUT"}, AllowedOrigins: []string{"https://*.example.org"}}}}
	h.corsCache, h.corsLock, h.corsFleet = store, f, f
	post := func(action, token, revision string, status int) corsSnapshot {
		t.Helper()
		body, _ := json.Marshal(corsChange{Action: action, Backend: "r2", CloudflareToken: token, Revision: revision})
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, authedRequest(t, h, mux, "POST", "/ui/api/bucket-cors", bytes.NewReader(body)))
		if recorder.Code != status {
			t.Fatalf("%s: got %d, want %d", action, recorder.Code, status)
		}
		var state corsSnapshot
		if status == 200 {
			if err := json.Unmarshal(recorder.Body.Bytes(), &state); err != nil {
				t.Fatal(err)
			}
		}
		return state
	}
	if state := post("read", "", "", 200); state.Source != "authorization_required" || state.ObservedAt != "" {
		t.Fatal(state)
	}
	live := post("read", "accepted", "", 200)
	saved := post("read", "", "", 200)
	if live.Source != "live" || live.Revision == "" || saved.Source != "snapshot" || saved.Revision != "" || saved.ObservedAt == "" || saved.ObservedAt != live.ObservedAt || !reflect.DeepEqual(live.Rules, saved.Rules) {
		t.Fatal("invalid live/read-only CORS states")
	}
	post("read", "invalid", "", 403)
	post("delete", "", live.Revision, 403)
	if !reflect.DeepEqual(f.rules, live.Rules) {
		t.Fatal("snapshot access changed the bucket")
	}
}
func (f *corsFixture) WriteCORS(_ context.Context, _ string, r []types.CORSRule) error {
	f.rules = r
	return nil
}
func (f *corsFixture) WithAdvisoryLock(ctx context.Context, _ int64, fn func(context.Context) error) (bool, error) {
	return true, fn(ctx)
}

func TestBucketCORSChangesOnlySelectedRule(t *testing.T) {
	h, mux := newTestHandler(t)
	original := types.CORSRule{AllowedMethods: []string{"GET", "HEAD"}, AllowedOrigins: []string{"https://example.org"}, ExposeHeaders: []string{"ETag"}}
	fixture := &corsFixture{rules: []types.CORSRule{original}}
	h.corsFleet = fixture
	h.corsLock = fixture
	post := func(req corsChange, wantStatus int) *httptest.ResponseRecorder {
		t.Helper()
		req.Backend = "r2"
		data, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		r := authedRequest(t, h, mux, http.MethodPost, "/ui/api/bucket-cors", bytes.NewReader(data))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != wantStatus {
			t.Fatalf("status=%d want=%d: %s", w.Code, wantStatus, w.Body.String())
		}
		return w
	}
	revision := func() string {
		w := post(corsChange{Action: "read"}, 200)
		var state corsSnapshot
		if err := json.Unmarshal(w.Body.Bytes(), &state); err != nil {
			t.Fatal(err)
		}
		return state.Revision
	}
	next := corsChange{Action: "create", Revision: revision(), Rule: types.CORSRule{AllowedMethods: []string{"PUT"}, AllowedOrigins: []string{"https://*.example.org"}, ExposeHeaders: []string{"ETag"}}}
	post(next, 204)
	post(next, 409)
	i := 1
	next.Index = &i
	next.Action = "update"
	next.Revision = revision()
	next.Rule.AllowedOrigins = []string{"https://site.example.org"}
	post(next, 204)
	if len(fixture.rules) != 2 || !reflect.DeepEqual(fixture.rules[0], original) || !reflect.DeepEqual(fixture.rules[1], next.Rule) {
		t.Fatalf("unexpected updated rules: %#v", fixture.rules)
	}
	post(corsChange{Action: "delete", Index: &i, Revision: revision()}, 204)
	if len(fixture.rules) != 1 || !reflect.DeepEqual(fixture.rules[0], original) {
		t.Fatal("unrelated rule was modified")
	}
}
