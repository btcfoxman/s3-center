package bucketcors

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"

	"github.com/afreidah/s3-orchestrator/internal/backend"
)

// R2Grants keeps the R2 management credential separate from object signing
// credentials. Each ciphertext is bound to its Cloudflare account.
type R2Grants struct {
	store Store
	aead  cipher.AEAD
}

type R2Grant struct {
	ID    string
	Token string
	// Older manually configured buckets may have no Connector metadata.
	IdentityID  string
	ProfileID   string
	ProxyDigest [sha256.Size]byte
}

var accountPattern = regexp.MustCompile("^[a-f0-9]{32}$")
var errGrant = errors.New("R2 管理凭据不可用，请检查存储和账号授权")

func NewR2Grants(store Store, master string) (*R2Grants, error) {
	if store == nil || len(master) < 32 {
		return nil, errGrant
	}
	key := sha256.Sum256([]byte("s3-center/r2-management/v1/" + master))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &R2Grants{store: store, aead: aead}, nil
}

func r2Key(account string) string { return "bucket_cors.r2_grant.v1." + account }

func (g *R2Grants) Load(ctx context.Context, account string) (R2Grant, string, error) {
	if g == nil || !accountPattern.MatchString(account) {
		return R2Grant{}, "", errGrant
	}
	key := r2Key(account)
	raw, found, err := g.store.GetRuntimeSetting(ctx, key)
	if err != nil {
		return R2Grant{}, "", errGrant
	}
	if !found {
		return R2Grant{}, "", nil
	}
	encrypted, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return R2Grant{}, "", errGrant
	}
	plain, err := g.aead.Open(nil, nil, encrypted, []byte(key))
	var grant R2Grant
	if err != nil || json.Unmarshal(plain, &grant) != nil || grant.Token == "" || grant.ID == "" {
		return R2Grant{}, "", errGrant
	}
	return grant, raw, nil
}

func (g *R2Grants) Save(ctx context.Context, account, revision string, grant R2Grant) error {
	if g == nil || !accountPattern.MatchString(account) || grant.ID == "" || grant.Token == "" {
		return errGrant
	}
	key := r2Key(account)
	plain, err := json.Marshal(grant)
	if err != nil {
		return errGrant
	}
	next := base64.StdEncoding.EncodeToString(g.aead.Seal(nil, nil, plain, []byte(key)))
	ok, err := g.store.CompareAndSwapRuntimeSetting(ctx, key, revision, next)
	if err != nil {
		return errGrant
	}
	if !ok {
		return errors.New("R2 账号授权已更新，请重试")
	}
	return nil
}

// Only an R2 backend using the official endpoint may receive a stored token.
// Explicit one-time credentials always take precedence.
func (s *Service) ManagementToken(ctx context.Context, t Target, explicit string) (string, error) {
	if explicit != "" || s == nil || s.R2 == nil {
		return explicit, nil
	}
	b, ok := t.(*backend.S3Backend)
	if !ok {
		return "", nil
	}
	account := b.R2AccountID()
	if account == "" {
		return "", nil
	}
	grant, _, err := s.R2.Load(ctx, account)
	return grant.Token, err
}
