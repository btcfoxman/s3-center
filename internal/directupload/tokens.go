package directupload

import (
	"context"
	"crypto/cipher"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/afreidah/s3-orchestrator/internal/config"
	"github.com/afreidah/s3-orchestrator/internal/store/core"
)

const tokenSettingKey = "direct_upload.token_overrides.v1"

var ErrTokenConflict = errors.New("Token 列表已变更，请刷新后再保存")
var ErrTokenPolicy = errors.New("无效的 Token 设置")
var ErrTokenStore = errors.New("Token 设置存储不可用")

type TokenPolicy struct {
	Name     string   `json:"name"`
	Scopes   []string `json:"scopes"`
	Buckets  []string `json:"buckets"`
	Prefixes []string `json:"prefixes"`
	Pools    []string `json:"pools"`
	owner    string
}

type storedToken struct {
	Sealed   []byte `json:"sealed,omitempty"`
	Identity string `json:"identity,omitempty"`
	TokenPolicy
	Digest string `json:"digest,omitempty"`
}

// A missing override follows YAML. A null override revokes that name, including
// after restart. A policy-only edit continues to follow the configured secret.
type TokenRegistry struct {
	edit              sync.Mutex
	seeds             []config.StoragePool
	fleet             Fleet
	configured        map[string]storedToken
	configuredSecrets map[string]string
	secretCipher      cipher.AEAD
	store             core.RuntimeSettingsStore
}

func tokenDigest(raw string) string {
	digest := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(digest[:])
}

func NewTokenRegistry(tokens []config.DirectUploadToken, store core.RuntimeSettingsStore) *TokenRegistry {
	r := &TokenRegistry{configured: make(map[string]storedToken), configuredSecrets: make(map[string]string), store: store}
	for _, t := range tokens {
		r.configuredSecrets[t.Name] = t.Token
		r.configured[t.Name] = storedToken{TokenPolicy: TokenPolicy{Name: t.Name, Scopes: t.Scopes, Buckets: t.Buckets, Prefixes: t.Prefixes, Pools: t.Pools}, Digest: tokenDigest(t.Token)}
	}
	return r
}

type tokenSnapshot struct {
	raw       string
	overrides map[string]*storedToken
	effective map[string]storedToken
}

func (r *TokenRegistry) load(ctx context.Context) (tokenSnapshot, error) {
	state := tokenSnapshot{overrides: make(map[string]*storedToken), effective: maps.Clone(r.configured)}
	if r.store == nil {
		return state, nil
	}
	raw, found, err := r.store.GetRuntimeSetting(ctx, tokenSettingKey)
	if err != nil {
		return state, ErrTokenStore
	}
	if !found {
		return state, nil
	}
	if err = json.Unmarshal([]byte(raw), &state.overrides); err != nil || state.overrides == nil {
		return state, ErrTokenStore
	}
	state.raw = raw
	for name, entry := range state.overrides {
		if entry == nil {
			delete(state.effective, name)
			continue
		}
		item := *entry
		if item.Digest == "" {
			item.Digest = r.configured[name].Digest
		}
		if item.Digest == "" {
			delete(state.effective, name)
			continue
		}
		if item.Name != name || len(item.Digest) != sha256.Size*2 {
			return state, ErrTokenStore
		}
		state.effective[name] = item
	}
	return state, nil
}

func (r *TokenRegistry) Authenticate(ctx context.Context, raw, scope string) (*TokenPolicy, error) {
	if raw == "" {
		return nil, nil
	}
	state, err := r.load(ctx)
	if err != nil {
		return nil, err
	}
	digest := tokenDigest(raw)
	var matched *TokenPolicy
	for _, entry := range state.effective {
		if subtle.ConstantTimeCompare([]byte(digest), []byte(entry.Digest)) == 1 && slices.Contains(entry.Scopes, scope) {
			policy := entry.TokenPolicy
			policy.owner = entry.ownerID()
			matched = &policy
		}
	}
	return matched, nil
}

func (s tokenSnapshot) version() string {
	data, _ := json.Marshal(s.effective)
	return tokenDigest(string(data))
}

func (r *TokenRegistry) List(ctx context.Context) ([]TokenPolicy, string, error) {
	state, err := r.load(ctx)
	if err != nil {
		return nil, "", err
	}
	return state.policies(), state.version(), nil
}

func (state tokenSnapshot) policies() []TokenPolicy {
	result := make([]TokenPolicy, 0, len(state.effective))
	for _, name := range slices.Sorted(maps.Keys(state.effective)) {
		result = append(result, state.effective[name].TokenPolicy)
	}
	return result
}

type TokenChange struct {
	Action       string      `json:"action"`
	OriginalName string      `json:"original_name"`
	Revision     string      `json:"revision"`
	Policy       TokenPolicy `json:"policy"`
	Secret       string      `json:"secret"`
}

func (r *TokenRegistry) Change(ctx context.Context, in *TokenChange, buckets []string) error {
	r.edit.Lock()
	defer r.edit.Unlock()
	atomic, ok := r.store.(interface {
		CompareAndSwapRuntimeSetting(context.Context, string, string, string) (bool, error)
	})
	if !ok {
		return ErrTokenStore
	}
	state, err := r.load(ctx)
	if err != nil {
		return err
	}
	if state.version() != in.Revision {
		return ErrTokenConflict
	}
	current, exists := state.effective[in.OriginalName]
	switch in.Action {
	case "restore":
		// Backfill only a known, matching value. Never change identity or grants.
		if !exists || r.secretCipher == nil || in.Secret == "" || subtle.ConstantTimeCompare([]byte(tokenDigest(in.Secret)), []byte(current.Digest)) != 1 {
			return ErrTokenPolicy
		}
		entry := state.overrides[in.OriginalName]
		if entry == nil || entry.Digest == "" || len(entry.Sealed) != 0 {
			return ErrTokenConflict
		}
		entry.Sealed = r.sealSecret(current, in.Secret)
	case "delete":
		if !exists {
			return ErrTokenConflict
		}
		state.overrides[in.OriginalName] = nil
	case "create", "update":
		if in.Action == "create" && in.OriginalName != "" {
			return ErrTokenPolicy
		}
		if in.Action == "update" && !exists {
			return ErrTokenConflict
		}
		if err := in.validate(buckets); err != nil {
			return err
		}
		if _, taken := state.effective[in.Policy.Name]; taken && (in.Action == "create" || in.Policy.Name != in.OriginalName) {
			return fmt.Errorf("%w：名称已存在", ErrTokenPolicy)
		}
		if in.Policy.Pools == nil && exists {
			in.Policy.Pools = current.Pools
		}
		if len(in.Policy.Pools) == 0 && (!exists || in.Policy.Pools != nil) {
			return ErrTokenPolicy
		}
		pools, _, err := r.Pools(ctx)
		if err != nil {
			return err
		}
		for _, id := range in.Policy.Pools {
			if _, ok := pools[id]; !ok {
				return ErrTokenPolicy
			}
		}
		entry := storedToken{TokenPolicy: in.Policy}
		if exists {
			entry.Identity = current.ownerID()
		} else {
			entry.Identity, err = newID()
			if err != nil {
				return err
			}
		}
		switch {
		case in.Secret != "":
			entry.Digest = tokenDigest(in.Secret)
			entry.Sealed = r.sealSecret(entry, in.Secret)
		case in.Action == "create":
			return fmt.Errorf("%w：请生成或填写密钥", ErrTokenPolicy)
		case in.Policy.Name != in.OriginalName:
			entry.Digest = current.Digest
			entry.Sealed = current.Sealed
			if len(entry.Sealed) == 0 {
				entry.Sealed = r.sealSecret(entry, r.original(current))
			}
		case state.overrides[in.OriginalName] != nil:
			entry.Digest = state.overrides[in.OriginalName].Digest
			entry.Sealed = current.Sealed
		}
		if entry.Digest != "" {
			for name, other := range state.effective {
				if (in.Action == "create" || name != in.OriginalName) && entry.Digest == other.Digest {
					return fmt.Errorf("%w：密钥已被使用", ErrTokenPolicy)
				}
			}
		}
		if in.Action == "update" && in.Policy.Name != in.OriginalName {
			state.overrides[in.OriginalName] = nil
		}
		state.overrides[in.Policy.Name] = &entry
	default:
		return ErrTokenPolicy
	}
	data, err := json.Marshal(state.overrides)
	if err != nil {
		return err
	}
	written, err := atomic.CompareAndSwapRuntimeSetting(ctx, tokenSettingKey, state.raw, string(data))
	if err != nil {
		return ErrTokenStore
	}
	if !written {
		return ErrTokenConflict
	}
	return nil
}

func (in *TokenChange) validate(buckets []string) error {
	p := &in.Policy
	if strings.TrimSpace(p.Name) == "" || p.Name != strings.TrimSpace(p.Name) || len(p.Name) > 128 || strings.IndexFunc(p.Name, unicode.IsControl) >= 0 {
		return fmt.Errorf("%w：请填写有效名称", ErrTokenPolicy)
	}
	if in.Secret != "" && (len(in.Secret) < 24 || len(in.Secret) > 1024 || strings.ContainsFunc(in.Secret, func(r rune) bool { return r < 33 || r > 126 })) {
		return fmt.Errorf("%w：新密钥需为 24 至 1024 个可见 ASCII 字符", ErrTokenPolicy)
	}
	if len(p.Scopes) == 0 {
		return fmt.Errorf("%w：请至少选择一项权限", ErrTokenPolicy)
	}
	for _, s := range p.Scopes {
		switch s {
		case "uploads:write", "uploads:read", "objects:read", "objects:list", "objects:delete":
		default:
			return fmt.Errorf("%w：不支持的权限", ErrTokenPolicy)
		}
	}
	for _, b := range p.Buckets {
		if !slices.Contains(buckets, b) {
			return fmt.Errorf("%w：逻辑 Bucket 不存在", ErrTokenPolicy)
		}
	}
	for _, prefix := range p.Prefixes {
		if prefix == "" || strings.HasPrefix(prefix, "/") || strings.Contains(prefix, "..") || strings.TrimSpace(prefix) != prefix || strings.IndexFunc(prefix, unicode.IsControl) >= 0 {
			return fmt.Errorf("%w：前缀需使用相对路径", ErrTokenPolicy)
		}
	}
	return nil
}
