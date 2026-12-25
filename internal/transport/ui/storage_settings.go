package ui

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/afreidah/s3-orchestrator/internal/backend"
	"github.com/afreidah/s3-orchestrator/internal/directupload"
	"github.com/afreidah/s3-orchestrator/internal/observe/audit"
	"github.com/afreidah/s3-orchestrator/internal/store/core"
	"github.com/afreidah/s3-orchestrator/internal/transport/httputil"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"golang.org/x/net/http/httpguts"
)

func settingsHeaders(w http.ResponseWriter) {
	setSecurityHeaders(w)
	w.Header().Set("Cache-Control", "no-store")
}
func settingsPost(w http.ResponseWriter, r *http.Request, in any) bool {
	if !httputil.RequireMethod(w, r, http.MethodPost) {
		return false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(in); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		httputil.WriteJSONError(w, 400, "设置请求格式无效")
		return false
	}
	return true
}

func (h *Handler) handleTokenSettings(w http.ResponseWriter, r *http.Request) {
	settingsHeaders(w)
	if h.tokens == nil {
		httputil.WriteJSONError(w, 503, "直传 Token 管理未启用")
		return
	}
	var buckets []string
	for _, b := range h.cfg.Load().Buckets {
		buckets = append(buckets, b.Name)
	}
	if r.Method != http.MethodGet {
		var change directupload.TokenChange
		if !settingsPost(w, r, &change) {
			return
		}
		if err := h.tokens.Change(r.Context(), &change, buckets); err != nil {
			status := 503
			if errors.Is(err, directupload.ErrTokenConflict) {
				status = 409
			}
			if errors.Is(err, directupload.ErrTokenPolicy) {
				status = 400
			}
			httputil.WriteJSONError(w, status, err.Error())
			return
		}
		audit.Log(r.Context(), "direct_upload.token.changed", slog.String("action", change.Action), slog.String("original_name", change.OriginalName), slog.String("name", change.Policy.Name))
	}
	tokens, version, err := h.tokens.List(r.Context())
	if err != nil {
		httputil.WriteJSONError(w, 503, "读取 Token 列表失败")
		return
	}
	httputil.WriteJSON(w, 200, map[string]any{"tokens": tokens, "revision": version, "buckets": buckets})
}

type CORSFleet interface {
	GetBackend(string) (backend.ObjectBackend, error)
	BackendOrder() []string
}
type bucketCORS interface {
	CORSBucket() string
	CORSIdentity() string
	ReadCORS(context.Context, string) ([]types.CORSRule, error)
	WriteCORS(context.Context, string, []types.CORSRule) error
}

func (h *Handler) corsBackend(name string) (bucketCORS, bool) {
	be, err := h.corsFleet.GetBackend(name)
	if err != nil {
		return nil, false
	}
	if wrapper, ok := be.(interface{ Unwrap() backend.ObjectBackend }); ok {
		be = wrapper.Unwrap()
	}
	target, ok := be.(bucketCORS)
	return target, ok
}

type corsChange struct {
	Action          string         `json:"action"`
	Backend         string         `json:"backend"`
	Revision        string         `json:"revision"`
	Index           *int           `json:"index"`
	Rule            types.CORSRule `json:"rule"`
	CloudflareToken string         `json:"cloudflare_token"`
}
type corsSnapshot struct {
	Rules    []types.CORSRule `json:"rules"`
	Revision string           `json:"revision"`
}

func readCORS(ctx context.Context, target bucketCORS, token string) (corsSnapshot, error) {
	rules, err := target.ReadCORS(ctx, token)
	if err != nil {
		return corsSnapshot{}, err
	}
	if rules == nil {
		rules = []types.CORSRule{}
	}
	data, err := json.Marshal([]any{target.CORSIdentity(), rules})
	if err != nil {
		return corsSnapshot{}, err
	}
	return corsSnapshot{rules, fmt.Sprintf("%x", sha256.Sum256(data))}, nil
}

var errCORSConflict = errors.New("规则已变更或正在编辑，请重新读取后再保存")

func (h *Handler) handleBucketCORS(w http.ResponseWriter, r *http.Request) {
	settingsHeaders(w)
	if h.corsFleet == nil {
		httputil.WriteJSONError(w, 503, "存储后端不可用")
		return
	}
	if r.Method == http.MethodGet {
		targets := make([]map[string]string, 0)
		for _, name := range h.corsFleet.BackendOrder() {
			if t, ok := h.corsBackend(name); ok {
				targets = append(targets, map[string]string{"name": name, "bucket": t.CORSBucket()})
			}
		}
		httputil.WriteJSON(w, 200, map[string]any{"backends": targets})
		return
	}
	var change corsChange
	if !settingsPost(w, r, &change) {
		return
	}
	target, ok := h.corsBackend(change.Backend)
	if !ok {
		httputil.WriteJSONError(w, 404, "存储后端不存在或不支持 CORS")
		return
	}
	change.CloudflareToken = strings.TrimSpace(change.CloudflareToken)
	if change.Action == "read" {
		snapshot, err := readCORS(r.Context(), target, change.CloudflareToken)
		if err != nil {
			writeCORSError(w, err)
			return
		}
		httputil.WriteJSON(w, 200, snapshot)
		return
	}
	switch change.Action {
	case "create", "update":
		if err := validateCORSRule(&change.Rule); err != nil {
			httputil.WriteJSONError(w, 400, err.Error())
			return
		}
	case "delete":
	default:
		httputil.WriteJSONError(w, 400, "未知 CORS 操作")
		return
	}
	if h.corsLock == nil {
		httputil.WriteJSONError(w, 503, "桶设置存储不可用")
		return
	}
	locked, err := h.corsLock.WithAdvisoryLock(r.Context(), core.LockBucketCORS, func(ctx context.Context) error {
		snapshot, err := readCORS(ctx, target, change.CloudflareToken)
		if err != nil {
			return err
		}
		if snapshot.Revision != change.Revision {
			return errCORSConflict
		}
		rules := snapshot.Rules
		if change.Action == "create" {
			rules = append(rules, change.Rule)
		} else {
			if change.Index == nil || *change.Index < 0 || *change.Index >= len(rules) {
				return errCORSConflict
			}
			i := *change.Index
			if change.Action == "delete" {
				rules = slices.Delete(rules, i, i+1)
			} else {
				rules[i] = change.Rule
			}
		}
		return target.WriteCORS(ctx, change.CloudflareToken, rules)
	})
	if err != nil {
		writeCORSError(w, err)
		return
	}
	if !locked {
		writeCORSError(w, errCORSConflict)
		return
	}
	audit.Log(r.Context(), "bucket.cors.changed", slog.String("backend", change.Backend), slog.String("action", change.Action))
	w.WriteHeader(http.StatusNoContent)
}

func writeCORSError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errCORSConflict):
		httputil.WriteJSONError(w, 409, err.Error())
	case errors.Is(err, backend.ErrCORSAccess):
		httputil.WriteJSONError(w, 403, err.Error())
	default:
		httputil.WriteJSONError(w, 502, "桶 CORS 操作失败："+err.Error())
	}
}

func validateCORSRule(r *types.CORSRule) error {
	if len(r.AllowedOrigins) == 0 || len(r.AllowedMethods) == 0 {
		return errors.New("请填写来源并选择 HTTP 方法")
	}
	for _, s := range r.AllowedOrigins {
		if s == "*" {
			continue
		}
		u, err := url.Parse(s)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Path != "" || strings.ContainsAny(s, "?#") || strings.Count(s, "*") > 1 {
			return errors.New("来源须为 HTTP(S) Origin，例如 https://*.example.com")
		}
	}
	for _, m := range r.AllowedMethods {
		switch m {
		case "PUT", "GET", "HEAD", "POST", "DELETE":
		default:
			return errors.New("不支持的 HTTP 方法")
		}
	}
	for _, headers := range [][]string{r.AllowedHeaders, r.ExposeHeaders} {
		for _, header := range headers {
			if !httpguts.ValidHeaderFieldName(header) {
				return errors.New("Header 名称无效")
			}
		}
	}
	if r.MaxAgeSeconds != nil && *r.MaxAgeSeconds < 0 {
		return errors.New("缓存秒数必须大于或等于 0")
	}
	return nil
}
