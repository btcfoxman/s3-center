package directupload

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/afreidah/s3-orchestrator/internal/backend"
	"github.com/afreidah/s3-orchestrator/internal/config"
	"github.com/afreidah/s3-orchestrator/internal/store/core"
)

const poolKey = "direct_upload.pools.v1"

func (t storedToken) ownerID() string {
	if t.Identity != "" {
		return t.Identity
	}
	return tokenDigest("owner:" + t.Name + ":" + t.Digest)
}

func (r *TokenRegistry) Pools(ctx context.Context) (map[string]config.StoragePool, string, error) {
	m := config.BuiltinStoragePools()
	for _, p := range r.seeds {
		if _, ok := m[p.ID]; ok || !p.Valid() {
			return nil, "", ErrTokenPolicy
		}
		m[p.ID] = p
	}
	raw := ""
	if r.store != nil {
		var e error
		raw, _, e = r.store.GetRuntimeSetting(ctx, poolKey)
		if e != nil {
			return nil, "", ErrTokenStore
		}
		if raw != "" {
			var custom map[string]config.StoragePool
			if json.Unmarshal([]byte(raw), &custom) != nil || custom == nil {
				return nil, "", ErrTokenStore
			}
			for id, p := range custom {
				if _, ok := m[id]; ok || p.ID != id || !p.Valid() {
					return nil, "", ErrTokenStore
				}
				m[id] = p
			}
		}
	}
	return m, raw, nil
}

func (r *TokenRegistry) ReadOnlyPools() map[string]bool {
	m := map[string]bool{}
	for id := range config.BuiltinStoragePools() {
		m[id] = true
	}
	for _, p := range r.seeds {
		m[p.ID] = true
	}
	return m
}

func (r *TokenRegistry) ChangePool(ctx context.Context, action, revision string, p config.StoragePool) error {
	r.edit.Lock()
	defer r.edit.Unlock()
	all, raw, e := r.Pools(ctx)
	if e != nil {
		return e
	}
	if PoolRevision(raw) != revision {
		return ErrTokenConflict
	}
	if r.ReadOnlyPools()[p.ID] {
		return ErrTokenPolicy
	}
	custom := map[string]config.StoragePool{}
	if raw != "" {
		if json.Unmarshal([]byte(raw), &custom) != nil {
			return ErrTokenStore
		}
	}
	_, exists := all[p.ID]
	switch action {
	case "delete":
		if !exists {
			return ErrTokenPolicy
		}
		tokens, _, err := r.List(ctx)
		if err != nil {
			return err
		}
		for _, t := range tokens {
			if slices.Contains(t.Pools, p.ID) {
				return ErrTokenConflict
			}
		}
		for _, t := range r.configured {
			if slices.Contains(t.Pools, p.ID) {
				return ErrTokenConflict
			}
		}
		delete(custom, p.ID)
	case "create", "update":
		if exists != (action == "update") || !p.Valid() {
			return ErrTokenPolicy
		}
		for _, name := range p.Backends {
			if r.fleet == nil || !slices.Contains(r.fleet.BackendOrder(), name) {
				return ErrTokenPolicy
			}
		}
		custom[p.ID] = p
	default:
		return ErrTokenPolicy
	}
	a, ok := r.store.(interface {
		CompareAndSwapRuntimeSetting(context.Context, string, string, string) (bool, error)
	})
	if !ok {
		return ErrTokenStore
	}
	data, _ := json.Marshal(custom)
	ok, e = a.CompareAndSwapRuntimeSetting(ctx, poolKey, raw, string(data))
	if e != nil {
		return ErrTokenStore
	}
	if !ok {
		return ErrTokenConflict
	}
	return nil
}

func PoolRevision(raw string) string { return tokenDigest(raw) }

func (r *TokenRegistry) Scope(ctx context.Context, t *TokenPolicy) (*core.StorageScope, error) {
	if t.Pools != nil && len(t.Pools) == 0 {
		return nil, ErrTokenPolicy
	}
	pools, _, err := r.Pools(ctx)
	if err != nil {
		return nil, err
	}
	s := &core.StorageScope{Owner: t.owner, LegacySessions: t.Pools == nil}
	if r.fleet == nil {
		return s, nil
	}
	for _, name := range r.fleet.BackendOrder() {
		be, e := r.fleet.GetBackend(name)
		if e != nil {
			continue
		}
		provider := backend.ProviderOf(be)
		// Unbound pre-upgrade credentials keep legacy S3 and R2, never new paid providers.
		allowed := len(t.Pools) == 0 && provider != "aliyun_oss" && provider != "tencent_cos"
		for _, id := range t.Pools {
			p, ok := pools[id]
			if !ok {
				return nil, ErrTokenStore
			}
			allowed = allowed || slices.Contains(p.Backends, name) || slices.Contains(p.Providers, provider)
		}
		if allowed {
			s.Backends = append(s.Backends, name)
		}
	}
	return s, nil
}

func SessionAllowed(s *core.StorageScope, u *core.UploadSession) bool {
	if s == nil {
		return true
	}
	if !s.Allows(u.BackendName) {
		return false
	}
	if !strings.HasPrefix(u.IdempotencyKey, "pool2:") {
		return s.LegacySessions
	}
	return s.Owner != "" && strings.HasPrefix(u.IdempotencyKey, "pool2:"+s.Owner+":")
}

func (r *TokenRegistry) recoveryScope(ctx context.Context, u *core.UploadSession) (context.Context, bool, error) {
	if !strings.HasPrefix(u.IdempotencyKey, "pool2:") {
		legacy, e := r.Scope(ctx, &TokenPolicy{})
		if e != nil {
			return ctx, false, e
		}
		return core.WithScope(ctx, legacy), legacy.Allows(u.BackendName), nil
	}
	state, e := r.load(ctx)
	if e != nil {
		return ctx, false, e
	}
	bucket, key, ok := strings.Cut(u.LogicalKey, "/")
	for _, t := range state.effective {
		t.owner = t.ownerID()
		if !ok || !strings.HasPrefix(u.IdempotencyKey, "pool2:"+t.owner+":") || !slices.Contains(t.Scopes, "uploads:write") || len(t.Buckets) > 0 && !slices.Contains(t.Buckets, bucket) || len(t.Prefixes) > 0 && !slices.ContainsFunc(t.Prefixes, func(p string) bool { return strings.HasPrefix(key, p) }) {
			continue
		}
		s, e := r.Scope(ctx, &t.TokenPolicy)
		if e != nil {
			return ctx, false, e
		}
		return core.WithScope(ctx, s), SessionAllowed(s, u), nil
	}
	return ctx, false, nil
}
