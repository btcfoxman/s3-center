// Package backendmanage owns database-backed Cloudflare R2 backend onboarding.
package backendmanage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/afreidah/s3-orchestrator/internal/backend"
	"github.com/afreidah/s3-orchestrator/internal/breaker"
	"github.com/afreidah/s3-orchestrator/internal/bucketcors"
	"github.com/afreidah/s3-orchestrator/internal/config"
	"github.com/afreidah/s3-orchestrator/internal/proxy/infra"
	"github.com/afreidah/s3-orchestrator/internal/store/core"
)

const (
	defaultFreeTierBytes = int64(10_000_000_000)
	defaultBufferBytes   = int64(1_000_000_000)
	definitionVersion    = 1
)

var (
	accountIDPattern   = regexp.MustCompile(`^[a-fA-F0-9]{32}$`)
	backendNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)
	bucketNamePattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)
)

// Definition is the encrypted durable representation. Version allows future
// schema migrations without exposing secrets as relational columns.
type Definition struct {
	Version    int                  `json:"version"`
	Backend    config.BackendConfig `json:"backend"`
	Managed    bool                 `json:"managed"`
	Paused     bool                 `json:"paused,omitempty"`
	Connection *Connection          `json:"connection,omitempty"`
}

// Connection identifies the local browser identity used to authorize an R2
// backend. It deliberately contains no browser cookies or bootstrap tokens.
type Connection struct {
	IdentityID   string    `json:"identity_id"`
	ProfileID    string    `json:"profile_id"`
	AuthMode     string    `json:"auth_mode"`
	AuthorizedAt time.Time `json:"authorized_at"`
}

// AccountConnection is the internal account context used to start a fresh
// browser authorization through the same proxy and isolated browser profile.
type AccountConnection struct {
	AccountID    string
	AccountLabel string
	ProxyURL     string
	Connection   *Connection
}

// CreateRequest is accepted from the authenticated admin UI.
type CreateRequest struct {
	Provider        string `json:"provider"`
	Region          string `json:"region"`
	CustomDomain    string `json:"custom_domain"`
	QuotaBytes      int64  `json:"quota_bytes"`
	CORSToken       string `json:"cors_token,omitempty"` // Transient R2 management authorization for onboarding.
	Name            string `json:"name"`
	AccountLabel    string `json:"account_label"`
	AccountID       string `json:"account_id"`
	Jurisdiction    string `json:"jurisdiction"`
	Bucket          string `json:"bucket"`
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"` //nolint:gosec // request credential, never returned
	ProxyURL        string `json:"proxy_url"`
	WarningPercent  int    `json:"warning_percent"`
}

// UpdateProxyRequest changes the server-side egress used by every bucket
// belonging to one Cloudflare account. Config-managed definitions are adopted
// into encrypted management storage on their first online update so the
// change survives a restart. An empty ProxyURL means direct access.
type UpdateProxyRequest struct {
	AccountID string `json:"account_id"`
	ProxyURL  string `json:"proxy_url"`
}

// SetAccountPausedRequest changes new-placement eligibility for every
// backend belonging to one Cloudflare account. It does not remove the live
// clients, so existing objects remain readable and deletable.
type SetAccountPausedRequest struct {
	AccountID string `json:"account_id"`
	Paused    bool   `json:"paused"`
}

// View is safe to return to browsers. Credentials and proxy userinfo are never
// included.
type View struct {
	Region          string `json:"region"`
	CustomDomain    string `json:"custom_domain"`
	Name            string `json:"name"`
	Provider        string `json:"provider"`
	AccountLabel    string `json:"account_label"`
	AccountID       string `json:"account_id"`
	Bucket          string `json:"bucket"`
	QuotaGroup      string `json:"quota_group"`
	FreeTierBytes   int64  `json:"free_tier_bytes"`
	AdmissibleBytes int64  `json:"admissible_bytes"`
	WarningPercent  int    `json:"warning_percent"`
	Proxy           string `json:"proxy"`
	Managed         bool   `json:"managed"`
	IdentityID      string `json:"identity_id,omitempty"`
	ProfileID       string `json:"profile_id,omitempty"`
	AuthMode        string `json:"auth_mode,omitempty"`
	Paused          bool   `json:"paused"`
}

type Store interface {
	core.ManagedBackendStore
	SyncQuotaLimits(ctx context.Context, backends []config.BackendConfig) error
}

// BucketBackend is an object backend that can verify its configured bucket.
// Keeping the factory injectable makes account-level proxy replacement
// testable without contacting Cloudflare.
type BucketBackend interface {
	backend.ObjectBackend
	CheckBucket(ctx context.Context) error
}

// BackendFactory creates a bucket client from one validated definition.
type BackendFactory func(ctx context.Context, cfg *config.BackendConfig) (BucketBackend, error)

type Manager struct {
	SharedCORS            *bucketcors.Service
	enabled               bool
	cipher                *definitionCipher
	store                 Store
	runtime               *infra.BackendRuntime
	breakerConfig         config.BackendCircuitBreakerConfig
	breakerRegistry       *breaker.Registry
	maxObjectSize         int64
	defaultWarningPercent int
	backendFactory        BackendFactory

	createMu    sync.Mutex
	mu          sync.RWMutex
	definitions map[string]*Definition
}

type proxyReplacement struct {
	definition        *Definition
	encrypted         []byte
	previousEncrypted []byte
	previousManaged   bool
	live              backend.ObjectBackend
	previousLive      backend.ObjectBackend
	cb                *backend.CircuitBreakerBackend
	previousCB        *backend.CircuitBreakerBackend
}

type ManagerDeps struct {
	SharedCORS      *bucketcors.Service
	Config          *config.Config
	Store           Store
	Runtime         *infra.BackendRuntime
	BreakerRegistry *breaker.Registry
	Definitions     []Definition
	BackendFactory  BackendFactory
}

func New(deps ManagerDeps) (*Manager, error) {
	backendFactory := deps.BackendFactory
	if backendFactory == nil {
		backendFactory = func(ctx context.Context, cfg *config.BackendConfig) (BucketBackend, error) {
			return backend.NewStorage(ctx, cfg)
		}
	}
	m := &Manager{
		SharedCORS:            deps.SharedCORS,
		enabled:               deps.Config.ManagedBackends.Enabled,
		store:                 deps.Store,
		runtime:               deps.Runtime,
		breakerConfig:         deps.Config.BackendCircuitBreaker,
		breakerRegistry:       deps.BreakerRegistry,
		maxObjectSize:         deps.Config.Server.MaxObjectSize,
		defaultWarningPercent: deps.Config.ManagedBackends.DefaultWarningPercent,
		backendFactory:        backendFactory,
		definitions:           make(map[string]*Definition, len(deps.Definitions)),
	}
	for idx := range deps.Definitions {
		definition := deps.Definitions[idx]
		m.definitions[definition.Backend.Name] = &definition
	}
	if m.enabled {
		cipher, err := newDefinitionCipher(deps.Config.ManagedBackends.MasterKey)
		if err != nil {
			return nil, err
		}
		m.cipher = cipher
	}
	return m, nil
}

func (m *Manager) Enabled() bool { return m != nil && m.enabled }

func (m *Manager) List() []View {
	m.mu.RLock()
	defer m.mu.RUnlock()
	views := make([]View, 0, len(m.definitions))
	for _, definition := range m.definitions {
		views = append(views, viewOf(definition))
	}
	slices.SortFunc(views, func(a, b View) int { return strings.Compare(a.Name, b.Name) })
	return views
}

func (m *Manager) HasBackend(name string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.definitions[name]
	return ok
}

func viewOf(definition *Definition) View {
	b := definition.Backend
	proxy := "直连"
	if b.ProxyURL != "" {
		if parsed, err := url.Parse(b.ProxyURL); err == nil {
			proxy = parsed.Scheme + "://" + parsed.Host
		}
	}
	view := View{Region: b.Region, CustomDomain: b.CustomDomain,
		Name: b.Name, Provider: b.Provider, AccountLabel: b.AccountLabel, AccountID: b.AccountID,
		Bucket: b.Bucket, QuotaGroup: b.QuotaGroup, FreeTierBytes: b.RawLimitBytes,
		AdmissibleBytes: b.QuotaBytes, WarningPercent: b.WarningPercent,
		Proxy: proxy, Managed: definition.Managed,
		Paused: definition.Paused,
	}
	if definition.Connection != nil {
		view.IdentityID = definition.Connection.IdentityID
		view.ProfileID = definition.Connection.ProfileID
		view.AuthMode = definition.Connection.AuthMode
	}
	return view
}

func (m *Manager) Create(ctx context.Context, request *CreateRequest) (View, error) {
	return m.create(ctx, request, nil)
}

// SyncAuthorizedAccount uses the dedicated R2 settings credential for this account.
// Returning the existing selection prevents enrolling the same physical bucket twice.
func (m *Manager) SyncAuthorizedAccount(ctx context.Context, account, bucket, jurisdiction, token string) (*View, error) {
	var selected *View
	if jurisdiction == "default" {
		jurisdiction = ""
	}
	if jurisdiction != "" {
		jurisdiction = "." + jurisdiction
	}
	identity := "https://" + account + jurisdiction + ".r2.cloudflarestorage.com/" + bucket
	var failures []error
	for _, v := range m.List() {
		if v.AccountID != account || v.Provider != "cloudflare_r2" {
			continue
		}
		be, err := m.runtime.GetBackend(v.Name)
		if err != nil {
			return nil, err
		}
		t, ok := bucketcors.TargetOf(be)
		if !ok {
			continue
		}
		if t.CORSIdentity() == identity {
			copy := v
			selected = &copy
		}
		if m.SharedCORS != nil {
			if err := m.SharedCORS.Sync(ctx, t, token, true); err != nil {
				failures = append(failures, fmt.Errorf("%s: %w", v.Bucket, err))
			}
		}
	}
	return selected, errors.Join(failures...)
}

// CreateProvisioned registers a backend whose bucket-scoped credentials were
// created during a browser-assisted Cloudflare onboarding session.
func (m *Manager) CreateProvisioned(ctx context.Context, request *CreateRequest, connection Connection) (View, error) {
	if connection.IdentityID == "" || connection.ProfileID == "" || !isCloudflareConnectorAuth(connection.AuthMode) {
		return View{}, errors.New("invalid Cloudflare connector metadata")
	}
	return m.create(ctx, request, &connection)
}

func (m *Manager) create(ctx context.Context, request *CreateRequest, connection *Connection) (View, error) {
	if !m.Enabled() {
		return View{}, errors.New("managed backends are disabled")
	}
	m.createMu.Lock()
	defer m.createMu.Unlock()
	definition, err := buildDefinition(request, m.maxObjectSize, m.defaultWarningPercent)
	if err != nil {
		return View{}, err
	}
	definition.Connection = connection
	name := definition.Backend.Name

	m.mu.RLock()
	if _, exists := m.definitions[name]; exists {
		m.mu.RUnlock()
		return View{}, fmt.Errorf("backend %q already exists", name)
	}
	for _, d := range m.definitions {
		if d.Backend.Endpoint == definition.Backend.Endpoint && d.Backend.Bucket == definition.Backend.Bucket {
			m.mu.RUnlock()
			return View{}, errors.New("bucket already exists")
		}
	}
	definition.Paused = m.accountWritePausedLocked(definition.Backend.AccountID)
	m.mu.RUnlock()

	live, cbBackend, err := m.probeBackend(ctx, definition)
	if err != nil {
		return View{}, err
	}
	if m.SharedCORS != nil {
		target, ok := bucketcors.TargetOf(live)
		if !ok {
			return View{}, errors.New("存储后端无法验证共享 CORS 规则")
		}
		if err := m.SharedCORS.Sync(ctx, target, request.CORSToken, true); err != nil {
			return View{}, fmt.Errorf("接入前同步共享 CORS：%w", err)
		}
	}

	encrypted, err := m.cipher.seal(name, definition)
	if err != nil {
		return View{}, err
	}
	if err := m.store.UpsertManagedBackend(ctx, name, encrypted); err != nil {
		return View{}, err
	}
	rollback := true
	defer func() {
		if rollback {
			_ = m.store.DeleteManagedBackend(context.Background(), name)
		}
	}()
	if err := m.store.SyncQuotaLimits(ctx, []config.BackendConfig{definition.Backend}); err != nil {
		return View{}, err
	}

	limits := core.UsageLimits{
		APIRequestLimit:  definition.Backend.APIRequestLimit,
		EgressByteLimit:  definition.Backend.EgressByteLimit,
		IngressByteLimit: definition.Backend.IngressByteLimit,
	}
	if err := m.runtime.AddBackend(name, live, definition.Backend.MaxObjectSize, limits, definition.Paused); err != nil {
		return View{}, err
	}
	if cbBackend != nil && m.breakerRegistry != nil {
		m.breakerRegistry.Register(cbBackend)
	}
	m.mu.Lock()
	m.definitions[name] = definition
	m.mu.Unlock()
	rollback = false
	return viewOf(definition), nil
}

func (m *Manager) accountWritePausedLocked(accountID string) bool {
	for _, existing := range m.definitions {
		if existing.Backend.AccountID == accountID && existing.Paused {
			return true
		}
	}
	return false
}

// ConnectionForAccount returns the encrypted-definition fields needed to
// relaunch the isolated connector for an existing account. Callers must not
// expose ProxyURL.
func (m *Manager) ConnectionForAccount(accountID string) (AccountConnection, error) {
	accountID = strings.ToLower(strings.TrimSpace(accountID))
	if !managedAccountID.MatchString(accountID) {
		return AccountConnection{}, errors.New("cloudflare account ID must be 32 hexadecimal characters")
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var selected *Definition
	for _, definition := range m.definitions {
		if definition.Backend.AccountID != accountID {
			continue
		}
		if selected == nil || preferAccountConnection(definition, selected) {
			selected = definition
		}
	}
	if selected == nil {
		return AccountConnection{}, errors.New("no backends found for account")
	}
	result := AccountConnection{
		AccountID: accountID, AccountLabel: selected.Backend.AccountLabel,
		ProxyURL: selected.Backend.ProxyURL,
	}
	if selected.Connection != nil {
		copyOfConnection := *selected.Connection
		result.Connection = &copyOfConnection
	}
	return result, nil
}

func preferAccountConnection(candidate, current *Definition) bool {
	candidateConnector := candidate.Connection != nil && isCloudflareConnectorAuth(candidate.Connection.AuthMode)
	currentConnector := current.Connection != nil && isCloudflareConnectorAuth(current.Connection.AuthMode)
	if candidateConnector != currentConnector {
		return candidateConnector
	}
	if candidateConnector && !candidate.Connection.AuthorizedAt.Equal(current.Connection.AuthorizedAt) {
		return candidate.Connection.AuthorizedAt.After(current.Connection.AuthorizedAt)
	}
	return candidate.Backend.Name < current.Backend.Name
}

func isCloudflareConnectorAuth(mode string) bool {
	return mode == "cloud_connector" || mode == "cloudflare_connector" || mode == "cloudflare_oauth"
}

// UpdateAccountProxy validates a candidate egress against every bucket in the
// account, then persists and hot-swaps all clients as one logical operation.
// Config-managed definitions are adopted into encrypted management storage.
// A failed validation leaves the previous proxy untouched.
func (m *Manager) UpdateAccountProxy(ctx context.Context, request *UpdateProxyRequest) ([]View, error) {
	if !m.Enabled() {
		return nil, errors.New("managed backends are disabled")
	}
	request.AccountID = strings.ToLower(strings.TrimSpace(request.AccountID))
	request.ProxyURL = normalizeProxyURL(request.ProxyURL)
	if !managedAccountID.MatchString(request.AccountID) {
		return nil, errors.New("cloudflare account ID must be 32 hexadecimal characters")
	}

	m.createMu.Lock()
	defer m.createMu.Unlock()

	targets, err := m.accountProxyTargets(request.AccountID)
	if err != nil {
		return nil, err
	}
	replacements, err := m.prepareProxyReplacements(ctx, targets, request.ProxyURL)
	if err != nil {
		return nil, err
	}
	return m.applyReplacements(ctx, replacements)
}

func (m *Manager) applyReplacements(ctx context.Context, replacements []proxyReplacement) ([]View, error) {
	if err := m.persistProxyReplacements(ctx, replacements); err != nil {
		return nil, err
	}
	if err := m.replaceProxyClients(replacements); err != nil {
		return nil, errors.Join(err, m.restoreStoredProxies(replacements))
	}
	return m.commitProxyReplacements(replacements), nil
}

type pauseReplacement struct {
	definition        *Definition
	previous          Definition
	encrypted         []byte
	previousEncrypted []byte
}

// SetAccountPaused persists and hot-applies one account-wide placement state.
// Pausing only affects allocations made after the update; existing requests
// and already-issued upstream presigned URLs are intentionally not revoked.
func (m *Manager) SetAccountPaused(ctx context.Context, request *SetAccountPausedRequest) ([]View, error) {
	if !m.Enabled() {
		return nil, errors.New("managed backends are disabled")
	}
	if request == nil {
		return nil, errors.New("account state is required")
	}
	request.AccountID = strings.ToLower(strings.TrimSpace(request.AccountID))
	if !managedAccountID.MatchString(request.AccountID) {
		return nil, errors.New("cloudflare account ID must be 32 hexadecimal characters")
	}

	m.createMu.Lock()
	defer m.createMu.Unlock()
	targets, err := m.accountProxyTargets(request.AccountID)
	if err != nil {
		return nil, err
	}

	replacements := make([]pauseReplacement, 0, len(targets))
	for idx := range targets {
		previous := targets[idx]
		updated := previous
		updated.Managed = true
		updated.Paused = request.Paused
		encrypted, sealErr := m.cipher.seal(updated.Backend.Name, &updated)
		if sealErr != nil {
			return nil, sealErr
		}
		previousEncrypted, sealErr := m.cipher.seal(previous.Backend.Name, &previous)
		if sealErr != nil {
			return nil, sealErr
		}
		replacements = append(replacements, pauseReplacement{
			definition: &updated, previous: previous,
			encrypted: encrypted, previousEncrypted: previousEncrypted,
		})
	}

	if err := m.persistPauseReplacements(ctx, replacements); err != nil {
		return nil, err
	}
	applied := 0
	for idx := range replacements {
		item := &replacements[idx]
		if err := m.runtime.SetBackendWritePaused(item.definition.Backend.Name, request.Paused); err != nil {
			runtimeErr := m.restoreRuntimePause(replacements[:applied])
			storeErr := m.restoreStoredPause(replacements)
			return nil, errors.Join(err, runtimeErr, storeErr)
		}
		applied++
	}

	m.mu.Lock()
	for idx := range replacements {
		item := &replacements[idx]
		m.definitions[item.definition.Backend.Name] = item.definition
	}
	m.mu.Unlock()

	views := make([]View, 0, len(replacements))
	for idx := range replacements {
		views = append(views, viewOf(replacements[idx].definition))
	}
	return views, nil
}

func (m *Manager) persistPauseReplacements(ctx context.Context, replacements []pauseReplacement) error {
	persisted := 0
	for idx := range replacements {
		item := &replacements[idx]
		if err := m.store.UpsertManagedBackend(ctx, item.definition.Backend.Name, item.encrypted); err != nil {
			return errors.Join(err, m.restoreStoredPause(replacements[:persisted]))
		}
		persisted++
	}
	return nil
}

func (m *Manager) restoreRuntimePause(replacements []pauseReplacement) error {
	var restoreErr error
	for idx := len(replacements) - 1; idx >= 0; idx-- {
		item := &replacements[idx]
		if err := m.runtime.SetBackendWritePaused(item.previous.Backend.Name, item.previous.Paused); err != nil {
			restoreErr = errors.Join(restoreErr, err)
		}
	}
	return restoreErr
}

func (m *Manager) restoreStoredPause(replacements []pauseReplacement) error {
	restoreCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var restoreErr error
	for idx := range replacements {
		item := &replacements[idx]
		var err error
		if item.previous.Managed {
			err = m.store.UpsertManagedBackend(restoreCtx, item.previous.Backend.Name, item.previousEncrypted)
		} else {
			err = m.store.DeleteManagedBackend(restoreCtx, item.previous.Backend.Name)
		}
		if err != nil {
			restoreErr = errors.Join(restoreErr, fmt.Errorf("restore backend %q pause state: %w", item.previous.Backend.Name, err))
		}
	}
	return restoreErr
}

func (m *Manager) accountProxyTargets(accountID string) ([]Definition, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	targets := make([]Definition, 0)
	for _, definition := range m.definitions {
		if definition.Backend.AccountID != accountID {
			continue
		}
		targets = append(targets, *definition)
	}
	if len(targets) == 0 {
		return nil, errors.New("no backends found for account")
	}
	slices.SortFunc(targets, func(a, b Definition) int {
		return strings.Compare(a.Backend.Name, b.Backend.Name)
	})
	return targets, nil
}

//nolint:gocognit // Preparing an atomic multi-backend replacement requires all rollback state to be assembled together.
func (m *Manager) prepareProxyReplacements(ctx context.Context, targets []Definition, proxyURL string) ([]proxyReplacement, error) {
	profileID := ""
	for idx := range targets {
		if targets[idx].Connection != nil && targets[idx].Backend.ProxyURL != proxyURL {
			var err error
			profileID, err = newProfileID()
			if err != nil {
				return nil, err
			}
			break
		}
	}
	replacements := make([]proxyReplacement, 0, len(targets))
	for idx := range targets {
		previous := targets[idx]
		updated := previous
		updated.Managed = true
		updated.Backend.ProxyURL = proxyURL
		if updated.Connection != nil {
			connection := *updated.Connection
			if profileID != "" {
				connection.ProfileID = profileID
				if updated.Backend.Provider == config.OSS || updated.Backend.Provider == config.COS {
					connection.ProfileID = updated.Backend.AccountID[:3] + profileID[2:]
				}
			}
			updated.Connection = &connection
		}
		item, err := m.prepareReplacement(ctx, previous, updated)
		if err != nil {
			return nil, err
		}
		replacements = append(replacements, item)
	}
	return replacements, nil
}

func (m *Manager) prepareReplacement(ctx context.Context, previous, updated Definition) (proxyReplacement, error) {
	if err := config.NormalizeAndValidateBackend(&updated.Backend); err != nil {
		return proxyReplacement{}, err
	}
	live, cbBackend, err := m.probeBackend(ctx, &updated)
	if err != nil {
		return proxyReplacement{}, fmt.Errorf("validate backend %q with new connection: %w", updated.Backend.Name, err)
	}
	previousLive, err := m.runtime.GetBackend(updated.Backend.Name)
	if err != nil {
		return proxyReplacement{}, err
	}
	encrypted, err := m.cipher.seal(updated.Backend.Name, &updated)
	if err != nil {
		return proxyReplacement{}, err
	}
	previousEncrypted, err := m.cipher.seal(previous.Backend.Name, &previous)
	if err != nil {
		return proxyReplacement{}, err
	}
	previousCB, _ := previousLive.(*backend.CircuitBreakerBackend)
	return proxyReplacement{
		definition: &updated, encrypted: encrypted, previousEncrypted: previousEncrypted,
		previousManaged: previous.Managed, live: live, previousLive: previousLive, cb: cbBackend, previousCB: previousCB,
	}, nil
}

// UseNativeOSS changes only the selected managed bucket and preserves its profile,
// identity, proxy, quota and placement state. Reject stale dashboard submissions.
func (m *Manager) UseNativeOSS(ctx context.Context, name, expectedDomain, origin string) error {
	if !m.Enabled() {
		return errors.New("managed storage is disabled")
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || origin != "https://"+u.Host || strings.Contains(origin, "*") {
		return errors.New("expected an exact HTTPS origin")
	}
	m.createMu.Lock()
	defer m.createMu.Unlock()
	m.mu.RLock()
	d := m.definitions[name]
	if d == nil || !d.Managed || d.Backend.Provider != config.OSS || expectedDomain == "" || d.Backend.CustomDomain != expectedDomain {
		m.mu.RUnlock()
		return errors.New("OSS bucket or custom domain changed")
	}
	previous := *d
	m.mu.RUnlock()
	updated := previous
	updated.Backend.CustomDomain = ""
	item, err := m.prepareReplacement(ctx, previous, updated)
	if err != nil {
		return err
	}
	be := item.live
	if item.cb != nil {
		be = item.cb.Unwrap()
	}
	probe, ok := be.(interface {
		VerifyNativeOSS(context.Context, string) error
	})
	if !ok {
		return errors.New("OSS verification unavailable")
	}
	probeCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if err = probe.VerifyNativeOSS(probeCtx, origin); err != nil {
		return err
	}
	_, err = m.applyReplacements(ctx, []proxyReplacement{item})
	return err
}

func newProfileID() (string, error) {
	random := make([]byte, 8)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("create browser profile ID: %w", err)
	}
	return "cf-" + hex.EncodeToString(random), nil
}

func (m *Manager) persistProxyReplacements(ctx context.Context, replacements []proxyReplacement) error {
	persisted := 0
	for idx := range replacements {
		item := &replacements[idx]
		if err := m.store.UpsertManagedBackend(ctx, item.definition.Backend.Name, item.encrypted); err != nil {
			return errors.Join(err, m.restoreStoredProxies(replacements[:persisted]))
		}
		persisted++
	}
	return nil
}

func (m *Manager) replaceProxyClients(replacements []proxyReplacement) error {
	replaced := 0
	for idx := range replacements {
		item := &replacements[idx]
		if _, err := m.runtime.ReplaceBackend(item.definition.Backend.Name, item.live); err != nil {
			for rollbackIdx := replaced - 1; rollbackIdx >= 0; rollbackIdx-- {
				rollback := &replacements[rollbackIdx]
				_, _ = m.runtime.ReplaceBackend(rollback.definition.Backend.Name, rollback.previousLive)
			}
			return err
		}
		replaced++
	}
	return nil
}

func (m *Manager) commitProxyReplacements(replacements []proxyReplacement) []View {
	m.mu.Lock()
	for idx := range replacements {
		item := &replacements[idx]
		m.definitions[item.definition.Backend.Name] = item.definition
	}
	m.mu.Unlock()

	views := make([]View, 0, len(replacements))
	for idx := range replacements {
		item := &replacements[idx]
		if m.breakerRegistry != nil {
			m.breakerRegistry.Unregister(item.previousCB)
			m.breakerRegistry.Register(item.cb)
		}
		views = append(views, viewOf(item.definition))
	}
	return views
}

func (m *Manager) restoreStoredProxies(replacements []proxyReplacement) error {
	restoreCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var restoreErr error
	for idx := range replacements {
		item := &replacements[idx]
		var err error
		if item.previousManaged {
			err = m.store.UpsertManagedBackend(restoreCtx, item.definition.Backend.Name, item.previousEncrypted)
		} else {
			err = m.store.DeleteManagedBackend(restoreCtx, item.definition.Backend.Name)
		}
		if err != nil {
			restoreErr = errors.Join(restoreErr, fmt.Errorf("restore backend %q: %w", item.definition.Backend.Name, err))
		}
	}
	return restoreErr
}

func (m *Manager) probeBackend(ctx context.Context, definition *Definition) (backend.ObjectBackend, *backend.CircuitBreakerBackend, error) {
	candidate, err := m.backendFactory(ctx, &definition.Backend)
	if err != nil {
		return nil, nil, err
	}
	checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := candidate.CheckBucket(checkCtx); err != nil {
		return nil, nil, err
	}
	if !m.breakerConfig.Enabled {
		return candidate, nil, nil
	}
	cbBackend := backend.NewCircuitBreakerBackend(candidate, backend.CircuitBreakerConfig{
		Name: definition.Backend.Name, Threshold: m.breakerConfig.FailureThreshold, Timeout: m.breakerConfig.OpenTimeout,
	})
	return cbBackend, cbBackend, nil
}

func normalizeProxyURL(raw string) string {
	proxyURL := strings.TrimSpace(raw)
	if proxyURL != "" && !strings.Contains(proxyURL, "://") {
		proxyURL = "http://" + proxyURL
	}
	return proxyURL
}

func buildDefinition(request *CreateRequest, maxObjectSize int64, defaultWarningPercent int) (*Definition, error) {
	request.Name = strings.TrimSpace(request.Name)
	request.AccountLabel = strings.TrimSpace(request.AccountLabel)
	request.AccountID = strings.ToLower(strings.TrimSpace(request.AccountID))
	request.Bucket = strings.TrimSpace(request.Bucket)
	request.AccessKeyID = strings.TrimSpace(request.AccessKeyID)
	request.SecretAccessKey = strings.TrimSpace(request.SecretAccessKey)
	request.ProxyURL = normalizeProxyURL(request.ProxyURL)
	if !backendNamePattern.MatchString(request.Name) {
		return nil, errors.New("backend name must be 1-63 letters, numbers, dots, underscores, or hyphens")
	}
	if len(request.AccountLabel) > 80 {
		return nil, errors.New("account label must not exceed 80 characters")
	}
	if request.Provider == config.OSS || request.Provider == config.COS {
		b := config.BackendConfig{Name: request.Name, Provider: request.Provider, AccountLabel: request.AccountLabel, AccountID: request.AccountID, Region: request.Region, Bucket: request.Bucket, CustomDomain: request.CustomDomain, AccessKeyID: request.AccessKeyID, SecretAccessKey: request.SecretAccessKey, ProxyURL: request.ProxyURL, MaxObjectSize: maxObjectSize, QuotaBytes: request.QuotaBytes, RawLimitBytes: request.QuotaBytes, WarningPercent: request.WarningPercent}
		if err := config.NormalizeAndValidateBackend(&b); err != nil {
			return nil, err
		}
		return &Definition{Version: definitionVersion, Backend: b, Managed: true}, nil
	}
	if request.Provider != "" && request.Provider != "cloudflare_r2" {
		return nil, errors.New("unsupported cloud provider")
	}
	if !accountIDPattern.MatchString(request.AccountID) {
		return nil, errors.New("cloudflare account ID must be 32 hexadecimal characters")
	}
	if !bucketNamePattern.MatchString(request.Bucket) {
		return nil, errors.New("R2 bucket name must be 3-63 lowercase letters, numbers, or hyphens")
	}
	if request.AccessKeyID == "" || request.SecretAccessKey == "" {
		return nil, errors.New("R2 access key ID and secret access key are required")
	}
	warning := request.WarningPercent
	if warning == 0 {
		warning = defaultWarningPercent
	}
	endpointSuffix, ok := map[string]string{
		"":        ".r2.cloudflarestorage.com",
		"default": ".r2.cloudflarestorage.com",
		"eu":      ".eu.r2.cloudflarestorage.com",
		"fedramp": ".fedramp.r2.cloudflarestorage.com",
		"us":      ".us.r2.cloudflarestorage.com",
	}[strings.ToLower(strings.TrimSpace(request.Jurisdiction))]
	if !ok {
		return nil, errors.New("unsupported R2 jurisdiction")
	}
	backendConfig := config.BackendConfig{
		Name: request.Name, Provider: "cloudflare_r2", AccountID: request.AccountID,
		AccountLabel: request.AccountLabel, Endpoint: "https://" + request.AccountID + endpointSuffix,
		Region: "auto", Bucket: request.Bucket, AccessKeyID: request.AccessKeyID,
		SecretAccessKey: request.SecretAccessKey, CredentialSource: config.CredentialSourceStatic,
		ForcePathStyle: true, QuotaBytes: defaultFreeTierBytes - 2*defaultBufferBytes,
		MaxObjectSize: maxObjectSize, QuotaGroup: "cf-" + request.AccountID,
		RawLimitBytes: defaultFreeTierBytes, StaticBufferBytes: defaultBufferBytes,
		DynamicBufferBytes: defaultBufferBytes, BillingPolicy: "free_capped",
		ProxyURL: request.ProxyURL, WarningPercent: warning,
	}
	if err := config.NormalizeAndValidateBackend(&backendConfig); err != nil {
		return nil, err
	}
	return &Definition{Version: definitionVersion, Backend: backendConfig, Managed: true}, nil
}

// Load decrypts every persisted definition during startup.
func Load(ctx context.Context, store core.ManagedBackendStore, masterKey string) ([]Definition, error) {
	cipher, err := newDefinitionCipher(masterKey)
	if err != nil {
		return nil, err
	}
	records, err := store.ListManagedBackends(ctx)
	if err != nil {
		return nil, err
	}
	definitions := make([]Definition, 0, len(records))
	for _, record := range records {
		definition, err := cipher.open(record.Name, record.EncryptedConfig)
		if err != nil {
			return nil, err
		}
		if definition.Backend.Name != record.Name {
			return nil, fmt.Errorf("managed backend name mismatch: row %q payload %q", record.Name, definition.Backend.Name)
		}
		if err := config.NormalizeAndValidateBackend(&definition.Backend); err != nil {
			return nil, fmt.Errorf("validate managed backend %q: %w", record.Name, err)
		}
		definition.Managed = true
		definitions = append(definitions, definition)
	}
	return definitions, nil
}

var managedAccountID = regexp.MustCompile("^(?:[a-f0-9]{32}|(?:oss|cos)-[0-9]{4,22})$")
