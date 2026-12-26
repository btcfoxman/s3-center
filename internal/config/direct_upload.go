package config

import (
	"fmt"
	"strings"
	"time"
)

// DirectUploadConfig controls browser-to-backend uploads. Tokens are read from
// environment-expanded YAML and are never returned by the public API.
type DirectUploadConfig struct {
	Enabled                bool                `yaml:"enabled"`
	IndexOnly              bool                `yaml:"index_only"`
	PresignTTL             time.Duration       `yaml:"presign_ttl"`
	AccessPresignTTL       time.Duration       `yaml:"access_presign_ttl"`
	SessionTTL             time.Duration       `yaml:"session_ttl"`
	ReaperInterval         time.Duration       `yaml:"reaper_interval"`
	MaxObjectSize          int64               `yaml:"max_object_size"`
	MaxMultipartObjectSize int64               `yaml:"max_multipart_object_size"`
	ConsoleHost            string              `yaml:"console_host"`
	Pools                  []StoragePool       `yaml:"pools"`
	Tokens                 []DirectUploadToken `yaml:"tokens"`
}

const (
	// DefaultAccessPresignTTL is the product default for direct GET/HEAD grants.
	// Upload and multipart signatures continue to use PresignTTL independently.
	DefaultAccessPresignTTL = 3 * time.Hour
	// MaxAccessPresignTTL follows the SigV4/R2 maximum for presigned URLs.
	MaxAccessPresignTTL = 7 * 24 * time.Hour
)

type StoragePool struct {
	ID        string   `json:"id" yaml:"id"`
	Name      string   `json:"name" yaml:"name"`
	Providers []string `json:"providers" yaml:"providers"`
	Backends  []string `json:"backends" yaml:"backends"`
}

type DirectUploadToken struct {
	Pools    []string `yaml:"pools"`
	Name     string   `yaml:"name"`
	Token    string   `yaml:"token"`
	Scopes   []string `yaml:"scopes"`
	Buckets  []string `yaml:"buckets"`
	Prefixes []string `yaml:"prefixes"`
}

//nolint:gocognit // Defaults and per-token policy checks intentionally stay in one validation pass.
func (c *DirectUploadConfig) setDefaultsAndValidate() []error {
	if !c.Enabled {
		return nil
	}
	if c.PresignTTL <= 0 {
		c.PresignTTL = 10 * time.Minute
	}
	if c.AccessPresignTTL == 0 {
		c.AccessPresignTTL = DefaultAccessPresignTTL
	}
	if c.SessionTTL <= 0 {
		c.SessionTTL = 10 * time.Minute
	}
	if c.ReaperInterval <= 0 {
		c.ReaperInterval = time.Minute
	}
	if c.MaxObjectSize <= 0 {
		c.MaxObjectSize = 256 * 1024 * 1024
	}
	if c.MaxMultipartObjectSize <= 0 {
		c.MaxMultipartObjectSize = 5 * 1024 * 1024 * 1024 * 1024
	}
	var errs []error
	if c.PresignTTL > c.SessionTTL {
		errs = append(errs, fmt.Errorf("direct_upload.presign_ttl must not exceed session_ttl"))
	}
	if c.AccessPresignTTL < time.Hour || c.AccessPresignTTL > MaxAccessPresignTTL || c.AccessPresignTTL%time.Hour != 0 {
		errs = append(errs, fmt.Errorf("direct_upload.access_presign_ttl must be a whole number of hours between 1h and 168h"))
	}
	if len(c.Tokens) == 0 {
		errs = append(errs, fmt.Errorf("direct_upload.tokens requires at least one token"))
	}
	seen := make(map[string]struct{}, len(c.Tokens))
	seenValues := make(map[string]struct{}, len(c.Tokens))
	for i, tok := range c.Tokens {
		if strings.TrimSpace(tok.Name) == "" || strings.TrimSpace(tok.Token) == "" {
			errs = append(errs, fmt.Errorf("direct_upload.tokens[%d] requires name and token", i))
		}
		if _, ok := seen[tok.Name]; ok {
			errs = append(errs, fmt.Errorf("direct_upload token name %q is duplicated", tok.Name))
		}
		seen[tok.Name] = struct{}{}
		if _, ok := seenValues[tok.Token]; ok {
			errs = append(errs, fmt.Errorf("direct_upload token value is duplicated"))
		}
		seenValues[tok.Token] = struct{}{}
		if len(tok.Scopes) == 0 {
			c.Tokens[i].Scopes = []string{"uploads:write", "uploads:read", "objects:read", "objects:list"}
		}
		for j, prefix := range tok.Prefixes {
			clean := strings.TrimPrefix(strings.TrimSpace(prefix), "/")
			if strings.Contains(clean, "..") {
				errs = append(errs, fmt.Errorf("direct_upload.tokens[%d].prefixes[%d] is invalid", i, j))
				continue
			}
			c.Tokens[i].Prefixes[j] = clean
		}
	}
	return errs
}
