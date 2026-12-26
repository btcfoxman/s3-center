package directupload

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"errors"
	"strings"
)

// EnableSecretStorage is called during construction. Authentication always uses
// the digest and remains available even if the optional copy cannot be opened.
func (r *TokenRegistry) EnableSecretStorage(master string) error {
	if len(master) < 32 {
		return errors.New("token storage requires a managed backend master key")
	}
	key := sha256.Sum256([]byte("s3-center/direct-upload-token/v1/" + master))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return err
	}
	r.secretCipher, err = cipher.NewGCMWithRandomNonce(block)
	return err
}

// Bind to the stable owner so a rename can retain the encrypted copy.
func (r *TokenRegistry) sealSecret(t storedToken, raw string) []byte {
	if r.secretCipher == nil || raw == "" {
		return nil
	}
	return r.secretCipher.Seal(nil, nil, []byte(raw), []byte(t.ownerID()))
}

func (r *TokenRegistry) original(t storedToken) string {
	if raw := r.configuredSecrets[t.Name]; raw != "" && tokenDigest(raw) == t.Digest {
		return raw
	}
	if r.secretCipher != nil && len(t.Sealed) > 0 {
		raw, err := r.secretCipher.Open(nil, nil, t.Sealed, []byte(t.ownerID()))
		if err == nil && tokenDigest(string(raw)) == t.Digest {
			return string(raw)
		}
	}
	return ""
}

type TokenSettings struct {
	Tokens   []TokenPolicy     `json:"tokens"`
	Revision string            `json:"revision"`
	Hints    map[string]string `json:"secret_hints"`
	CanStore bool              `json:"can_store_secret"`
}

// Settings is for the authenticated dashboard only. Never send originals in a list.
func (r *TokenRegistry) Settings(ctx context.Context) (TokenSettings, error) {
	s, err := r.load(ctx)
	if err != nil {
		return TokenSettings{}, err
	}
	result := TokenSettings{Tokens: s.policies(), Revision: s.version(), Hints: make(map[string]string), CanStore: r.secretCipher != nil}
	for name, t := range s.effective {
		if raw := r.original(t); raw != "" {
			hint := strings.Repeat("•", 8)
			if len(raw) >= 16 {
				hint = raw[:4] + hint + raw[len(raw)-4:]
			}
			result.Hints[name] = hint
		}
	}
	return result, nil
}

func (r *TokenRegistry) CopySecret(ctx context.Context, name, revision string) (string, error) {
	s, err := r.load(ctx)
	if err != nil {
		return "", err
	}
	if s.version() != revision {
		return "", ErrTokenConflict
	}
	if t, ok := s.effective[name]; ok {
		if raw := r.original(t); raw != "" {
			return raw, nil
		}
	}
	return "", ErrTokenPolicy
}
