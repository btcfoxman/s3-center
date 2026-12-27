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
	"time"

	"github.com/afreidah/s3-orchestrator/internal/backend"
	"github.com/afreidah/s3-orchestrator/internal/bucketcors"
	"github.com/afreidah/s3-orchestrator/internal/config"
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
	settings, err := h.tokens.Settings(r.Context())
	if err != nil {
		httputil.WriteJSONError(w, 503, "读取 Token 列表失败")
		return
	}
	httputil.WriteJSON(w, 200, struct {
		directupload.TokenSettings
		Buckets []string `json:"buckets"`
	}{settings, buckets})
}

// handleTokenSecret is a separate session- and CSRF-protected POST. Avoid
// sending any original in a settings, pool or dashboard response.
func (h *Handler) handleTokenSecret(w http.ResponseWriter, r *http.Request) {
	settingsHeaders(w)
	var in struct {
		Name     string `json:"name"`
		Revision string `json:"revision"`
	}
	if !settingsPost(w, r, &in) {
		return
	}
	if h.tokens == nil {
		httputil.WriteJSONError(w, 503, "直传 Token 管理未启用")
		return
	}
	secret, err := h.tokens.CopySecret(r.Context(), in.Name, in.Revision)
	if err != nil {
		switch {
		case errors.Is(err, directupload.ErrTokenConflict):
			httputil.WriteJSONError(w, 409, "Token 已变更，请重新读取后再复制。")
		case errors.Is(err, directupload.ErrTokenPolicy):
			httputil.WriteJSONError(w, 404, "无法读取该密钥原值。")
		default:
			httputil.WriteJSONError(w, 503, "读取密钥失败。")
		}
		return
	}
	audit.Log(r.Context(), "direct_upload.token.copied", slog.String("name", in.Name))
	httputil.WriteJSON(w, 200, map[string]string{"secret": secret})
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
	Rules      []types.CORSRule `json:"rules"`
	Revision   string           `json:"revision,omitempty"`
	Source     string           `json:"source"`
	ObservedAt string           `json:"observed_at,omitempty"`
}

// CORSCache stores the last observed policy for a physical endpoint and bucket.
type CORSCache interface {
	GetRuntimeSetting(context.Context, string) (string, bool, error)
	CompareAndSwapRuntimeSetting(context.Context, string, string, string) (bool, error)
}

func corsCacheKey(target bucketCORS) string {
	return fmt.Sprintf("bucket_cors.%x", sha256.Sum256([]byte(target.CORSIdentity())))
}

func cachedCORS(raw string) (corsSnapshot, error) {
	var saved corsSnapshot
	if err := json.Unmarshal([]byte(raw), &saved); err != nil {
		return corsSnapshot{}, err
	}
	if _, err := time.Parse(time.RFC3339Nano, saved.ObservedAt); err != nil || saved.Rules == nil {
		return corsSnapshot{}, errors.New("invalid CORS snapshot")
	}
	saved.Source, saved.Revision = "snapshot", ""
	return saved, nil
}

func (h *Handler) rememberCORS(ctx context.Context, target bucketCORS, state corsSnapshot) {
	if h.corsCache == nil {
		return
	}
	key := corsCacheKey(target)
	state.Source, state.Revision = "snapshot", ""
	raw, err := json.Marshal(state)
	if err != nil {
		return
	}
	for attempt := 0; attempt < 3; attempt++ {
		prior, found, err := h.corsCache.GetRuntimeSetting(ctx, key)
		if err != nil {
			break
		}
		if found {
			if previous, err := cachedCORS(prior); err == nil {
				before, _ := time.Parse(time.RFC3339Nano, previous.ObservedAt)
				now, _ := time.Parse(time.RFC3339Nano, state.ObservedAt)
				if !before.Before(now) {
					return
				}
			}
		}
		written, err := h.corsCache.CompareAndSwapRuntimeSetting(ctx, key, prior, string(raw))
		if err != nil {
			break
		}
		if written {
			return
		}
	}
	slog.WarnContext(ctx, "Could not persist bucket CORS snapshot", "bucket", target.CORSBucket())
}

func readCORS(ctx context.Context, target bucketCORS, token string) (corsSnapshot, error) {
	observed := time.Now().UTC().Format(time.RFC3339Nano)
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
	return corsSnapshot{Rules: rules, Revision: fmt.Sprintf("%x", sha256.Sum256(data)), Source: "live", ObservedAt: observed}, nil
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
		domains := map[string]string{}
		if h.backendManagement.Enabled() {
			for _, view := range h.backendManagement.List() {
				if view.Managed && view.Provider == "aliyun_oss" && view.CustomDomain != "" {
					domains[view.Name] = view.CustomDomain
				}
			}
		}
		for _, name := range h.corsFleet.BackendOrder() {
			if t, ok := h.corsBackend(name); ok {
				be, _ := h.corsFleet.GetBackend(name)
				targets = append(targets, map[string]string{"name": name, "bucket": t.CORSBucket(), "provider": backend.ProviderOf(be), "custom_domain": domains[name]})
			}
		}
		httputil.WriteJSON(w, 200, map[string]any{"backends": targets, "shared": h.backendManagement != nil && h.backendManagement.SharedCORS != nil})
		return
	}
	var change corsChange
	if !settingsPost(w, r, &change) {
		return
	}
	if slices.Contains([]string{"@all", "@cloudflare_r2", "@aliyun_oss", "@tencent_cos"}, change.Backend) {
		h.sharedCORSSettings(w, r, &change)
		return
	}
	target, ok := h.corsBackend(change.Backend)
	if !ok {
		httputil.WriteJSONError(w, 404, "存储后端不存在或不支持 CORS")
		return
	}
	change.CloudflareToken = strings.TrimSpace(change.CloudflareToken)
	if change.Action == "check_browser_read" {
		if err := validateCORSRule(&change.Rule); err != nil {
			httputil.WriteJSONError(w, 400, err.Error())
			return
		}
		probe, ok := target.(interface {
			CheckBrowserReads(context.Context, []types.CORSRule) bool
		})
		verified := ok && probe.CheckBrowserReads(r.Context(), []types.CORSRule{change.Rule})
		httputil.WriteJSON(w, 200, map[string]bool{"verified": verified})
		return
	}
	if change.Action == "sync_shared" {
		if h.backendManagement == nil || h.backendManagement.SharedCORS == nil {
			httputil.WriteJSONError(w, 503, "共享 CORS 存储不可用")
			return
		}
		if err := h.backendManagement.SharedCORS.Sync(r.Context(), target, change.CloudflareToken, true); err != nil {
			writeCORSError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if change.Action == "read" {
		token := change.CloudflareToken
		if h.backendManagement != nil {
			var grantErr error
			token, grantErr = h.backendManagement.SharedCORS.ManagementToken(r.Context(), target, token)
			if grantErr != nil {
				writeCORSError(w, grantErr)
				return
			}
		}
		snapshot, err := readCORS(r.Context(), target, token)
		if errors.Is(err, backend.ErrCORSAccess) && change.CloudflareToken == "" {
			snapshot = corsSnapshot{Source: "authorization_required", Rules: []types.CORSRule{}}
			if h.corsCache != nil {
				raw, found, cacheErr := h.corsCache.GetRuntimeSetting(r.Context(), corsCacheKey(target))
				if found && cacheErr == nil {
					snapshot, cacheErr = cachedCORS(raw)
				}
				if cacheErr != nil {
					httputil.WriteJSONError(w, 503, "最近同步的规则暂时无法读取，请重试或使用管理凭据连接")
					return
				}
			}
			httputil.WriteJSON(w, 200, snapshot)
			return
		}
		if err != nil {
			writeCORSError(w, err)
			return
		}
		h.rememberCORS(r.Context(), target, snapshot)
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
	var written corsSnapshot
	locked, err := h.corsLock.WithAdvisoryLock(r.Context(), core.LockBucketCORS, func(ctx context.Context) error {
		var shared bucketcors.Policy
		if h.backendManagement != nil && h.backendManagement.SharedCORS != nil {
			var err error
			change.CloudflareToken, err = h.backendManagement.SharedCORS.ManagementToken(ctx, target, change.CloudflareToken)
			if err != nil {
				return err
			}
			shared, err = h.backendManagement.SharedCORS.Effective(ctx, target)
			if err != nil {
				return err
			}
		}
		snapshot, err := readCORS(ctx, target, change.CloudflareToken)
		if err != nil {
			return err
		}
		if snapshot.Revision != change.Revision {
			return errCORSConflict
		}
		rules := snapshot.Rules
		if h.backendManagement != nil && h.backendManagement.SharedCORS != nil {
			if e := h.backendManagement.SharedCORS.RestoreIDs(ctx, target, rules); e != nil {
				return e
			}
		}
		if change.Action == "create" {
			rules = append(rules, change.Rule)
		} else {
			if change.Index == nil || *change.Index < 0 || *change.Index >= len(rules) {
				return errCORSConflict
			}
			i := *change.Index
			if slices.ContainsFunc(shared.Rules, func(r types.CORSRule) bool { return r.ID != nil && rules[i].ID != nil && *r.ID == *rules[i].ID }) {
				return errors.New("请在「所有桶」中编辑共享规则")
			}
			if change.Action == "delete" {
				rules = slices.Delete(rules, i, i+1)
			} else {
				rules[i] = change.Rule
			}
		}
		rules = bucketcors.Merge(rules, shared)
		if err := target.WriteCORS(ctx, change.CloudflareToken, rules); err != nil {
			return err
		}
		if h.backendManagement != nil && h.backendManagement.SharedCORS != nil {
			if e := h.backendManagement.SharedCORS.RememberIDs(ctx, target, rules); e != nil {
				return e
			}
		}
		written = corsSnapshot{Rules: rules, ObservedAt: time.Now().UTC().Format(time.RFC3339Nano)}
		return nil
	})
	if err != nil {
		writeCORSError(w, err)
		return
	}
	if !locked {
		writeCORSError(w, errCORSConflict)
		return
	}
	h.rememberCORS(r.Context(), target, written)
	audit.Log(r.Context(), "bucket.cors.changed", slog.String("backend", change.Backend), slog.String("action", change.Action))
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) sharedCORSSettings(w http.ResponseWriter, r *http.Request, c *corsChange) {
	if h.backendManagement == nil || h.backendManagement.SharedCORS == nil {
		httputil.WriteJSONError(w, 503, "共享 CORS 存储不可用")
		return
	}
	svc := h.backendManagement.SharedCORS
	if c.Backend != "@all" {
		svc = svc.ForProvider(strings.TrimPrefix(c.Backend, "@"))
	}
	ctx := r.Context()
	switch c.Action {
	case "read":
	case "sync":
		svc.SyncFleet(ctx, true)
	case "create", "update", "delete":
		if c.Action != "delete" {
			if err := validateCORSRule(&c.Rule); err != nil {
				httputil.WriteJSONError(w, 400, err.Error())
				return
			}
		}
		if err := svc.Change(ctx, c.Action, c.Index, c.Rule, c.Revision); err != nil {
			writeCORSError(w, err)
			return
		}
		audit.Log(ctx, "bucket.cors.shared.changed", slog.String("action", c.Action))
		svc.SyncFleet(ctx, false)
	default:
		httputil.WriteJSONError(w, 400, "未知共享规则操作")
		return
	}
	p, err := svc.Policy(ctx)
	if err != nil {
		writeCORSError(w, err)
		return
	}
	httputil.WriteJSON(w, 200, map[string]any{"source": "shared", "rules": p.Rules, "revision": p.Revision, "targets": svc.Targets(ctx, p)})
}

func writeCORSError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errCORSConflict), errors.Is(err, bucketcors.ErrConflict):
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

func (h *Handler) handlePools(w http.ResponseWriter, r *http.Request) {
	settingsHeaders(w)
	if h.tokens == nil {
		httputil.WriteJSONError(w, 503, "直传未启用")
		return
	}
	ctx := r.Context()
	if r.Method != "GET" {
		var in struct {
			Action   string             `json:"action"`
			Revision string             `json:"revision"`
			Pool     config.StoragePool `json:"pool"`
		}
		if !settingsPost(w, r, &in) {
			return
		}
		if e := h.tokens.ChangePool(ctx, in.Action, in.Revision, in.Pool); e != nil {
			status := 400
			msg := "请检查桶池 ID、名称或成员"
			if errors.Is(e, directupload.ErrTokenConflict) {
				status = 409
				msg = "桶池已变更或仍有 Token 引用"
			}
			if errors.Is(e, directupload.ErrTokenStore) {
				status = 503
				msg = "桶池存储不可用"
			}
			httputil.WriteJSONError(w, status, msg)
			return
		}
		audit.Log(ctx, "storage.pool.changed", slog.String("action", in.Action), slog.String("pool", in.Pool.ID))
	}
	pools, raw, e := h.tokens.Pools(ctx)
	tokens, _, te := h.tokens.List(ctx)
	if e != nil || te != nil {
		httputil.WriteJSONError(w, 503, "读取桶池失败")
		return
	}
	var backends any
	if h.backendManagement != nil {
		backends = h.backendManagement.List()
	}
	httputil.WriteJSON(w, 200, map[string]any{"revision": directupload.PoolRevision(raw), "pools": pools, "backends": backends, "readonly": h.tokens.ReadOnlyPools(), "tokens": tokens})
}

func (h *Handler) handleNativeOSS(w http.ResponseWriter, r *http.Request) {
	settingsHeaders(w)
	var in struct {
		Backend string `json:"backend"`
		Domain  string `json:"expected_domain"`
		Origin  string `json:"origin"`
	}
	if !settingsPost(w, r, &in) {
		return
	}
	if err := h.backendManagement.UseNativeOSS(r.Context(), in.Backend, in.Domain, in.Origin); err != nil {
		httputil.WriteJSONError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	audit.Log(r.Context(), "storage.oss.native", slog.String("backend", in.Backend))
	w.WriteHeader(http.StatusNoContent)
}
