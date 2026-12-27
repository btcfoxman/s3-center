// Package cloudflareonboard implements short-lived, browser-assisted
// Cloudflare sessions that discover R2 buckets and mint least-privilege S3
// credentials through an isolated local browser profile.
package cloudflareonboard

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/afreidah/s3-orchestrator/internal/backendmanage"
	"github.com/afreidah/s3-orchestrator/internal/bucketcors"
	"github.com/afreidah/s3-orchestrator/internal/config"
)

const (
	defaultAuthorizationURL        = "https://dash.cloudflare.com/"
	defaultAPIBaseURL              = "https://api.cloudflare.com/client/v4"
	bootstrapCredentialName        = "S3 Center temporary onboarding" //nolint:gosec // Public display label, not a credential.
	bootstrapPermissions           = `[{"key":"account_api_tokens","type":"edit"},{"key":"account_settings","type":"read"},{"key":"workers_r2","type":"edit"}]`
	credentialActivationTimeout    = 75 * time.Second
	credentialActivationRetryDelay = 2 * time.Second
	// ConnectorProtocolVersion rejects launchers that use automation or let Edge
	// implicit sign-in attach local browser identity to an isolated CF profile.
	ConnectorProtocolVersion = "native-browser-v2"
)

var (
	profileIDPattern           = regexp.MustCompile(`^(?:cf|oss|cos)-[a-f0-9]{16}$`)
	cloudflareAccountIDPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)
)

// BackendManager is the runtime-backend surface needed after browser-assisted
// authorization succeeds.
type BackendManager interface {
	SyncAuthorizedAccount(context.Context, string, string, string, string) (*backendmanage.View, error)
	CreateProvisioned(context.Context, *backendmanage.CreateRequest, backendmanage.Connection) (backendmanage.View, error)
	ConnectionForAccount(string) (backendmanage.AccountConnection, error)
	HasBackend(string) bool
}

// Options keeps external endpoints and time injectable for deterministic tests.
type Options struct {
	Grants           *bucketcors.R2Grants
	Config           config.CloudflareOAuthConfig
	Backends         BackendManager
	AuthorizationURL string
	APIBaseURL       string
	Now              func() time.Time
	HTTPClient       func(proxyURL string) *http.Client
}

// Service owns in-memory, expiring onboarding sessions. Bootstrap credentials
// are never persisted. Account management and bucket credentials are sealed separately.
type Service struct {
	grants            *bucketcors.R2Grants
	cfg               config.CloudflareOAuthConfig
	backends          BackendManager
	authorizationURL  string
	apiBaseURL        string
	now               func() time.Time
	httpClient        func(string) *http.Client
	activationTimeout time.Duration
	activationDelay   time.Duration

	mu           sync.Mutex
	sessions     map[string]*session
	tickets      map[string]string
	reportTokens map[string]string
}

type session struct {
	CanStoreOSSKey    bool
	Provider          string
	ID                string
	Ticket            string
	ReportToken       string
	IdentityID        string
	ProfileID         string
	IdentityLabel     string
	ProxyURL          string
	ExpectedAccountID string
	AuthorizationURL  string
	Status            string
	ExitIP            string
	LastError         string
	Accounts          []Account
	AccessToken       string
	BootstrapTokenID  string
	BootstrapOwner    string
	BootstrapAccount  string
	CreatedAt         time.Time
	ExpiresAt         time.Time
	Result            *backendmanage.View
}

// StartRequest starts a new identity, or reauthorizes an existing account when
// AccountID is set. Existing account proxy credentials never round-trip through
// the browser-facing API.
type StartRequest struct {
	Provider      string `json:"provider"`
	AccountID     string `json:"account_id"`
	IdentityLabel string `json:"identity_label"`
	ProxyURL      string `json:"proxy_url"`
}

// StartResult contains the browser URL plus an opaque, single-use connector
// ticket. The handler turns the ticket into a custom-protocol URL.
type StartResult struct {
	Session          SessionView `json:"session"`
	AuthorizationURL string      `json:"authorization_url"`
	ConnectorTicket  string      `json:"-"`
}

// ConnectorPayload is returned once to the local connector. Proxy credentials
// are intentionally present only on this no-store response.
type ConnectorPayload struct {
	ProfileID        string `json:"profile_id"`
	IdentityID       string `json:"identity_id"`
	IdentityLabel    string `json:"identity_label"`
	ProxyURL         string `json:"proxy_url"`
	AuthorizationURL string `json:"authorization_url"`
	ReportToken      string `json:"report_token"`
	ReportURL        string `json:"report_url,omitempty"`
}

// ConnectorReport is the narrow status and one-time secret surface accepted
// from the local agent. BootstrapToken is consumed into server memory only and
// never included in a SessionView or log record.
type ConnectorReport struct {
	Token            string `json:"token"`
	ConnectorVersion string `json:"connector_version"`
	Status           string `json:"status"`
	ExitIP           string `json:"exit_ip"`
	Error            string `json:"error"`
	AccountID        string `json:"account_id,omitempty"`
	BootstrapToken   string `json:"bootstrap_token,omitempty"`
}

// Bucket is a selectable R2 bucket discovered with the one-time bootstrap
// token.
type Bucket struct {
	Name         string `json:"name"`
	Jurisdiction string `json:"jurisdiction"`
	Location     string `json:"location,omitempty"`
	StorageClass string `json:"storage_class,omitempty"`
}

// Account is a Cloudflare account visible to the authorizing identity.
type Account struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Buckets []Bucket `json:"buckets"`
	Error   string   `json:"error,omitempty"`
}

// SessionView is safe for the authenticated administration UI.
type SessionView struct {
	CanStoreOSSKey bool                `json:"can_store_oss_key,omitempty"`
	ID             string              `json:"id"`
	Status         string              `json:"status"`
	IdentityID     string              `json:"identity_id"`
	ProfileID      string              `json:"profile_id"`
	IdentityLabel  string              `json:"identity_label"`
	Proxy          string              `json:"proxy"`
	ExitIP         string              `json:"exit_ip,omitempty"`
	Error          string              `json:"error,omitempty"`
	Accounts       []Account           `json:"accounts,omitempty"`
	Result         *backendmanage.View `json:"result,omitempty"`
	ExpiresAt      time.Time           `json:"expires_at"`
}

// CompleteRequest chooses one discovered bucket and provisions it.
type CompleteRequest struct {
	StoreOSSKey    bool   `json:"store_oss_key,omitempty"`
	CustomDomain   string `json:"custom_domain"`
	QuotaBytes     int64  `json:"quota_bytes"`
	SessionID      string `json:"session_id"`
	AccountID      string `json:"account_id"`
	Bucket         string `json:"bucket"`
	BackendName    string `json:"backend_name"`
	WarningPercent int    `json:"warning_percent"`
}

// New constructs a browser-assisted onboarding service.
func New(options *Options) (*Service, error) {
	if options == nil {
		return nil, errors.New("cloudflare onboarding options are required")
	}
	if options.Config.Enabled && options.Backends == nil {
		return nil, errors.New("cloudflare onboarding requires backend management")
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	httpClient := options.HTTPClient
	if httpClient == nil {
		httpClient = proxyHTTPClient
	}
	return &Service{
		grants: options.Grants, cfg: options.Config, backends: options.Backends,
		authorizationURL: firstNonEmpty(options.AuthorizationURL, defaultAuthorizationURL),
		apiBaseURL:       strings.TrimRight(firstNonEmpty(options.APIBaseURL, defaultAPIBaseURL), "/"),
		now:              now, httpClient: httpClient,
		activationTimeout: credentialActivationTimeout,
		activationDelay:   credentialActivationRetryDelay,
		sessions:          make(map[string]*session),
		tickets:           make(map[string]string), reportTokens: make(map[string]string),
	}, nil
}

func firstNonEmpty(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}

// Enabled reports whether browser-assisted Cloudflare onboarding is enabled.
func (s *Service) Enabled() bool { return s != nil && s.cfg.Enabled }

// ConnectorScheme returns the registered local URI scheme.
func (s *Service) ConnectorScheme() string { return s.cfg.ConnectorScheme }

// PublicURL returns the trusted public base used to derive connector endpoints
// without trusting an inbound Host header. Its config field retains the legacy
// redirect_url name for deployment compatibility.
func (s *Service) PublicURL() string { return s.cfg.RedirectURL }

// Start creates an expiring browser-assisted authorization session.
//
//nolint:gocognit // Session setup intentionally keeps validation and secret generation in one fail-closed transaction.
func (s *Service) Start(ctx context.Context, request StartRequest) (StartResult, error) {
	if !s.Enabled() {
		return StartResult{}, errors.New("cloudflare browser onboarding is disabled")
	}
	now := s.now()
	s.mu.Lock()
	s.cleanupLocked(now)
	s.mu.Unlock()

	request.AccountID = strings.ToLower(strings.TrimSpace(request.AccountID))
	request.IdentityLabel = strings.TrimSpace(request.IdentityLabel)
	request.ProxyURL = normalizeProxyURL(request.ProxyURL)

	identityID, err := randomID("cfi-", 12)
	if err != nil {
		return StartResult{}, err
	}
	prefix := "cf-"
	switch request.Provider {
	case "", "cloudflare_r2":
		request.Provider = "cloudflare_r2"
	case "aliyun_oss":
		prefix = "oss-"
	case "tencent_cos":
		prefix = "cos-"
	default:
		return StartResult{}, errors.New("unsupported provider")
	}
	if request.AccountID != "" && ((prefix != "cf-" && !strings.HasPrefix(request.AccountID, prefix)) || (prefix == "cf-" && strings.Contains(request.AccountID, "-"))) {
		return StartResult{}, errors.New("provider and account mismatch")
	}
	profileID, err := randomID(prefix, 8)
	if err != nil {
		return StartResult{}, err
	}
	expectedAccountID := ""
	if request.AccountID != "" {
		existing, lookupErr := s.backends.ConnectionForAccount(request.AccountID)
		if lookupErr != nil {
			return StartResult{}, lookupErr
		}
		expectedAccountID = existing.AccountID
		request.IdentityLabel = firstNonEmpty(request.IdentityLabel, existing.AccountLabel)
		request.ProxyURL = existing.ProxyURL
		if existing.Connection != nil {
			identityID = existing.Connection.IdentityID
			profileID = existing.Connection.ProfileID
		} else if prefix == "cf-" && s.grants != nil {
			// Manual and YAML backends have no Connection. Only reuse a Profile
			// after the same account has authorized it on this proxy.
			grant, _, loadErr := s.grants.Load(ctx, existing.AccountID)
			if loadErr != nil {
				return StartResult{}, loadErr
			}
			if grant.ProfileID != "" && grant.IdentityID != "" && grant.ProxyDigest == sha256.Sum256([]byte(request.ProxyURL)) {
				identityID, profileID = grant.IdentityID, grant.ProfileID
			}
		}
	}
	if request.IdentityLabel == "" {
		switch prefix {
		case "oss-":
			request.IdentityLabel = "阿里云 OSS"
		case "cos-":
			request.IdentityLabel = "腾讯云 COS"
		default:
			request.IdentityLabel = "Cloudflare R2 identity"
		}
	}
	if len(request.IdentityLabel) > 80 {
		return StartResult{}, errors.New("identity label must not exceed 80 characters")
	}
	if err := validateProxyURL(request.ProxyURL); err != nil {
		return StartResult{}, err
	}
	if !profileIDPattern.MatchString(profileID) || !strings.HasPrefix(profileID, prefix) {
		return StartResult{}, errors.New("invalid browser profile identifier")
	}

	id, err := randomID("cfs-", 16)
	if err != nil {
		return StartResult{}, err
	}
	ticket, err := randomToken(32)
	if err != nil {
		return StartResult{}, err
	}
	reportToken, err := randomToken(32)
	if err != nil {
		return StartResult{}, err
	}
	authorizationURL, err := s.buildAuthorizationURL(expectedAccountID)
	if err != nil {
		return StartResult{}, err
	}
	if prefix == "oss-" {
		authorizationURL = "https://ram.console.aliyun.com/users"
	}
	if prefix == "cos-" {
		authorizationURL = "https://console.cloud.tencent.com/cam/user"
	}
	item := &session{Provider: request.Provider,
		ID: id, Ticket: ticket, ReportToken: reportToken,
		IdentityID: identityID, ProfileID: profileID, IdentityLabel: request.IdentityLabel,
		ProxyURL: request.ProxyURL, ExpectedAccountID: expectedAccountID,
		AuthorizationURL: authorizationURL,
		Status:           "waiting_connector", CreatedAt: now, ExpiresAt: now.Add(s.cfg.SessionTTL),
	}
	s.mu.Lock()
	s.sessions[id] = item
	s.tickets[ticket] = id
	s.reportTokens[reportToken] = id
	view := viewOfSession(item)
	s.mu.Unlock()
	return StartResult{Session: view, AuthorizationURL: authorizationURL, ConnectorTicket: ticket}, nil
}

func (s *Service) buildAuthorizationURL(accountID string) (string, error) {
	authorize, err := url.Parse(s.authorizationURL)
	if err != nil {
		return "", fmt.Errorf("parse Cloudflare authorization URL: %w", err)
	}
	query := authorize.Query()
	accountPath := "/:account/api-tokens"
	if accountID != "" {
		accountPath = "/" + accountID + "/api-tokens"
	}
	query.Set("to", accountPath)
	query.Set("permissionGroupKeys", bootstrapPermissions)
	query.Set("name", bootstrapCredentialName)
	authorize.RawQuery = query.Encode()
	return authorize.String(), nil
}

// ConsumeConnectorTicket returns a connector launch payload exactly once.
func (s *Service) ConsumeConnectorTicket(ticket string) (ConnectorPayload, error) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupLocked(now)
	id, ok := s.tickets[ticket]
	if !ok {
		return ConnectorPayload{}, errors.New("connector ticket is invalid, expired, or already used")
	}
	delete(s.tickets, ticket)
	item := s.sessions[id]
	if item == nil {
		return ConnectorPayload{}, errors.New("connector session no longer exists")
	}
	item.Status = "opening_browser"
	return ConnectorPayload{
		ProfileID: item.ProfileID, IdentityID: item.IdentityID, IdentityLabel: item.IdentityLabel,
		ProxyURL: item.ProxyURL, AuthorizationURL: item.AuthorizationURL, ReportToken: item.ReportToken,
	}, nil
}

// ReportConnector records fail-closed proxy validation and browser startup,
// then consumes the one-time bootstrap token supplied from the isolated local
// browser. Network discovery always uses the exact same configured proxy.
//
//nolint:gocognit // The guarded report transitions form one fail-closed state machine and are clearer together.
func (s *Service) ReportConnector(ctx context.Context, report *ConnectorReport) error {
	if report == nil {
		return errors.New("connector report is required")
	}
	s.mu.Lock()
	s.cleanupLocked(s.now())
	id, ok := s.reportTokens[report.Token]
	if !ok {
		s.mu.Unlock()
		return errors.New("connector report token is invalid or expired")
	}
	item := s.sessions[id]
	if item == nil {
		s.mu.Unlock()
		return errors.New("connector session no longer exists")
	}
	if report.ConnectorVersion != ConnectorProtocolVersion {
		item.Status = "error"
		item.LastError = "本机 Connector 版本过旧：请重新下载并安装 Connector 2.1；新版使用专用 Chrome Profile，禁止 Edge 隐式登录串入本机账号"
		s.mu.Unlock()
		return errors.New("local connector is outdated; install Connector 2.1 and start a new onboarding session")
	}
	if item.Status != "waiting_connector" && item.Status != "opening_browser" && item.Status != "waiting_authorization" {
		s.mu.Unlock()
		return errors.New("connector session no longer accepts browser reports")
	}
	if report.Error != "" {
		item.Status = "error"
		item.LastError = truncate(strings.TrimSpace(report.Error), 300)
		s.mu.Unlock()
		return nil
	}
	if report.ExitIP != "" {
		if net.ParseIP(strings.TrimSpace(report.ExitIP)) == nil {
			s.mu.Unlock()
			return errors.New("connector exit_ip is invalid")
		}
		item.ExitIP = strings.TrimSpace(report.ExitIP)
	}
	if report.Status == "proxy_verified" || report.Status == "browser_open" {
		item.Status = "waiting_authorization"
		s.mu.Unlock()
		return nil
	}
	if report.Status != "bootstrap_token" {
		s.mu.Unlock()
		return errors.New("unsupported connector status")
	}
	if item.Provider == "aliyun_oss" || item.Provider == "tencent_cos" {
		return s.discoverCloudLocked(ctx, item, report.BootstrapToken)
	}
	bootstrapToken, err := validateBootstrapToken(report.BootstrapToken)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	accountID := strings.ToLower(strings.TrimSpace(report.AccountID))
	if !cloudflareAccountIDPattern.MatchString(accountID) {
		s.mu.Unlock()
		return errors.New("cloudflare account ID is unavailable; create the token from the guided account page")
	}
	proxyURL := item.ProxyURL
	expectedAccountID := item.ExpectedAccountID
	if expectedAccountID != "" && accountID != expectedAccountID {
		s.mu.Unlock()
		return errors.New("the isolated Cloudflare profile selected a different account than the one being reauthorized")
	}
	item.Status = "discovering"
	item.LastError = ""
	s.mu.Unlock()

	client := s.httpClient(proxyURL)
	accounts, identity, err := s.discoverBootstrapAccount(ctx, client, bootstrapToken, accountID)
	if err == nil && len(accounts) == 0 {
		err = errors.New("cloudflare returned no accessible accounts")
	}
	if err != nil {
		err = redactProxyError(err, proxyURL)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.sessions[id]
	if current == nil {
		return errors.New("connector session no longer exists")
	}
	if err != nil {
		current.Status = "waiting_authorization"
		current.LastError = truncate(err.Error(), 300)
		return err
	}
	current.AccessToken = bootstrapToken
	current.BootstrapTokenID = identity.ID
	current.BootstrapOwner = identity.Owner
	current.BootstrapAccount = identity.AccountID
	current.Accounts = accounts
	current.Status = "authorized"
	current.LastError = ""
	current.ExpiresAt = s.now().Add(s.cfg.SessionTTL)
	delete(s.reportTokens, current.ReportToken)
	return nil
}

func validateBootstrapToken(raw string) (string, error) {
	token := strings.TrimSpace(raw)
	if len(token) < 20 || len(token) > 512 || strings.ContainsAny(token, " \t\r\n") {
		return "", errors.New("cloudflare bootstrap token is invalid")
	}
	if strings.HasPrefix(token, "cfoat_") {
		return "", errors.New("cloudflare OAuth access tokens cannot mint bucket credentials; use the API token shown by the guided page")
	}
	if !strings.HasPrefix(token, "cfat_") {
		return "", errors.New("only a Cloudflare account API token created by the guided page can be used")
	}
	return token, nil
}

// Status returns the safe view polled by the administration UI.
func (s *Service) Status(id string) (SessionView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupLocked(s.now())
	item := s.sessions[id]
	if item == nil {
		return SessionView{}, errors.New("onboarding session is invalid or expired")
	}
	return viewOfSession(item), nil
}

// Complete provisions credentials for the selected bucket and activates its backend.
//
//nolint:gocognit // Provision, compensate, and revoke transitions stay together as one auditable transaction.
func (s *Service) Complete(ctx context.Context, request CompleteRequest) (backendmanage.View, error) {
	if !s.Enabled() {
		return backendmanage.View{}, errors.New("cloudflare browser onboarding is disabled")
	}
	s.mu.Lock()
	s.cleanupLocked(s.now())
	item := s.sessions[strings.TrimSpace(request.SessionID)]
	if item == nil {
		s.mu.Unlock()
		return backendmanage.View{}, errors.New("onboarding session is invalid or expired")
	}
	if item.Status != "authorized" || item.AccessToken == "" {
		s.mu.Unlock()
		return backendmanage.View{}, errors.New("cloudflare bootstrap authorization is not ready")
	}
	if request.StoreOSSKey && (item.Provider != "aliyun_oss" || !item.CanStoreOSSKey) {
		s.mu.Unlock()
		return backendmanage.View{}, errors.New("仅可保存已导入的 OSS 长期密钥，STS 临时凭据只用于引导")
	}
	account, bucket, ok := selectedBucket(item.Accounts, request.AccountID, request.Bucket)
	if !ok {
		s.mu.Unlock()
		return backendmanage.View{}, errors.New("selected Cloudflare account or R2 bucket was not discovered in this session")
	}
	accessToken := item.AccessToken
	proxyURL := item.ProxyURL
	identityID, profileID := item.IdentityID, item.ProfileID
	bootstrap := bootstrapIdentity{
		ID: item.BootstrapTokenID, Owner: item.BootstrapOwner, AccountID: item.BootstrapAccount,
	}
	item.Status = "provisioning"
	item.LastError = ""
	// Once accepted, finish this submission even if the browser loses its
	// connection. The original session expiry still bounds the operation.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), item.ExpiresAt.Sub(s.now()))
	defer cancel()
	s.mu.Unlock()

	backendName := strings.TrimSpace(request.BackendName)
	if backendName == "" {
		backendName = s.uniqueBackendName(account.ID, bucket.Name)
	}
	if item.Provider == "aliyun_oss" || item.Provider == "tencent_cos" {
		return s.provisionCloud(ctx, item, request, account, bucket, backendName)
	}
	client := s.httpClient(proxyURL)
	pending, err := s.prepareManagement(ctx, client, accessToken, bootstrap, bucket)
	var selected *backendmanage.View
	if err == nil {
		selected, err = s.backends.SyncAuthorizedAccount(ctx, account.ID, bucket.Name, bucket.Jurisdiction, pending.grant.Token)
	}
	var view backendmanage.View
	if selected != nil {
		view = *selected
	}
	if err == nil && selected == nil {
		var accessKeyID, secretAccessKey string
		accessKeyID, secretAccessKey, err = s.createBucketToken(ctx, client, accessToken, account, bucket)
		if err == nil {
			view, err = s.createProvisionedAfterActivation(ctx, &backendmanage.CreateRequest{
				Name: backendName, AccountLabel: account.Name, AccountID: account.ID,
				Jurisdiction: bucket.Jurisdiction, Bucket: bucket.Name,
				AccessKeyID: accessKeyID, SecretAccessKey: secretAccessKey,
				ProxyURL: proxyURL, WarningPercent: request.WarningPercent, CORSToken: pending.grant.Token,
			}, backendmanage.Connection{
				IdentityID: identityID, ProfileID: profileID,
				AuthMode: "cloudflare_connector", AuthorizedAt: s.now().UTC(),
			})
			if err != nil {
				if revokeErr := s.deleteAccountToken(ctx, client, accessToken, account.ID, accessKeyID); revokeErr != nil {
					err = errors.Join(err, fmt.Errorf("revoke unused R2 token: %w", revokeErr))
				}
			}
		}
	}
	warning := ""
	if err == nil && (pending.fresh || (item.ExpectedAccountID == account.ID && pending.grant.ProfileID != profileID)) {
		pending.grant.IdentityID, pending.grant.ProfileID = identityID, profileID
		pending.grant.ProxyDigest = sha256.Sum256([]byte(proxyURL))
		err = s.grants.Save(ctx, account.ID, pending.revision, pending.grant)
	}
	if pending.fresh {
		if err != nil {
			if !s.cleanupManagement(ctx, client, accessToken, account.ID, pending.grant.ID) {
				err = errors.Join(err, errors.New("请在 Cloudflare 手动撤销本次未保存的 s3-center/settings 管理令牌"))
			}
		} else if pending.previousID != "" && pending.previousID != pending.grant.ID && pending.previousID != bootstrap.ID {
			if !s.cleanupManagement(ctx, client, accessToken, account.ID, pending.previousID) {
				warning = "请在 Cloudflare 检查旧的 s3-center/settings 管理令牌是否已撤销。"
			}
		}
	}
	if err == nil {
		revokeErr := s.deleteBootstrapToken(ctx, client, accessToken, bootstrap)
		if revokeErr != nil {
			warning += "Bucket is connected, but the temporary Cloudflare bootstrap token could not be revoked automatically; revoke it in Cloudflare"
		}
		s.mu.Lock()
		if current := s.sessions[item.ID]; current != nil {
			current.Status = "complete"
			current.AccessToken = ""
			current.BootstrapTokenID = ""
			current.LastError = warning
			copyOfView := view
			current.Result = &copyOfView
			delete(s.tickets, current.Ticket)
			delete(s.reportTokens, current.ReportToken)
		}
		s.mu.Unlock()
		return view, nil
	}
	err = redactProxyError(err, proxyURL)
	s.mu.Lock()
	if current := s.sessions[item.ID]; current != nil {
		current.Status = "authorized"
		current.LastError = truncate(err.Error(), 300)
	}
	s.mu.Unlock()
	return backendmanage.View{}, err
}

// createProvisionedAfterActivation waits only for newly minted Cloudflare R2
// credentials. R2 IAM changes are eventually consistent and can briefly return
// 401/403 even though the Create Token API has already succeeded.
func (s *Service) createProvisionedAfterActivation(
	ctx context.Context,
	request *backendmanage.CreateRequest,
	connection backendmanage.Connection,
) (backendmanage.View, error) {
	activationCtx, cancel := context.WithTimeout(ctx, s.activationTimeout)
	defer cancel()
	var lastErr error
	for {
		view, err := s.backends.CreateProvisioned(activationCtx, request, connection)
		if err == nil {
			return view, nil
		}
		lastErr = err
		if activationCtx.Err() != nil {
			break
		}
		if !isCredentialActivationPending(err) {
			return backendmanage.View{}, err
		}
		timer := time.NewTimer(s.activationDelay)
		select {
		case <-timer.C:
		case <-activationCtx.Done():
			timer.Stop()
		}
		if activationCtx.Err() != nil {
			break
		}
	}
	if ctx.Err() != nil {
		return backendmanage.View{}, fmt.Errorf("cloudflare R2 credential activation interrupted: %w", ctx.Err())
	}
	return backendmanage.View{}, fmt.Errorf(
		"cloudflare R2 credential remained unauthorized after waiting %s for IAM propagation: %w",
		s.activationTimeout,
		lastErr,
	)
}

type httpStatusError interface {
	HTTPStatusCode() int
}

type apiCodeError interface {
	ErrorCode() string
}

func isCredentialActivationPending(err error) bool {
	var statusErr httpStatusError
	if errors.As(err, &statusErr) {
		status := statusErr.HTTPStatusCode()
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return true
		}
	}
	var codeErr apiCodeError
	if !errors.As(err, &codeErr) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(codeErr.ErrorCode())) {
	case "unauthorized", "accessdenied", "invalidaccesskeyid":
		return true
	default:
		return false
	}
}

func selectedBucket(accounts []Account, accountID, bucketName string) (Account, Bucket, bool) {
	accountID = strings.ToLower(strings.TrimSpace(accountID))
	bucketName = strings.TrimSpace(bucketName)
	for _, account := range accounts {
		if account.ID != accountID {
			continue
		}
		for _, bucket := range account.Buckets {
			if bucket.Name == bucketName {
				return account, bucket, true
			}
		}
	}
	return Account{}, Bucket{}, false
}

func (s *Service) uniqueBackendName(accountID, bucket string) string {
	base := "r2-" + accountID[:min(6, len(accountID))] + "-" + strings.ToLower(bucket)
	if strings.HasPrefix(accountID, "oss-") || strings.HasPrefix(accountID, "cos-") {
		base = accountID + "-" + bucket
	}
	base = sanitizeBackendName(base)
	if len(base) > 63 {
		base = strings.TrimRight(base[:63], "-._")
	}
	if !s.backends.HasBackend(base) {
		return base
	}
	suffix, err := randomID("-", 3)
	if err != nil {
		suffix = fmt.Sprintf("-%d", s.now().Unix()%1_000_000)
	}
	if len(base)+len(suffix) > 63 {
		base = strings.TrimRight(base[:63-len(suffix)], "-._")
	}
	return base + suffix
}

func sanitizeBackendName(value string) string {
	var builder strings.Builder
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') || char == '-' || char == '.' || char == '_' {
			builder.WriteRune(char)
		} else {
			builder.WriteByte('-')
		}
	}
	return strings.Trim(builder.String(), "-._")
}

func viewOfSession(item *session) SessionView {
	accounts := make([]Account, len(item.Accounts))
	for idx := range item.Accounts {
		accounts[idx] = item.Accounts[idx]
		accounts[idx].Buckets = slices.Clone(item.Accounts[idx].Buckets)
	}
	var result *backendmanage.View
	if item.Result != nil {
		copyOfResult := *item.Result
		result = &copyOfResult
	}
	return SessionView{
		ID: item.ID, Status: item.Status, IdentityID: item.IdentityID,
		ProfileID: item.ProfileID, IdentityLabel: item.IdentityLabel,
		Proxy: displayProxy(item.ProxyURL), ExitIP: item.ExitIP, Error: item.LastError,
		Accounts: accounts, Result: result, ExpiresAt: item.ExpiresAt,
		CanStoreOSSKey: item.Status == "authorized" && item.CanStoreOSSKey,
	}
}

func (s *Service) cleanupLocked(now time.Time) {
	for id, item := range s.sessions {
		if now.Before(item.ExpiresAt) {
			continue
		}
		delete(s.sessions, id)
		delete(s.tickets, item.Ticket)
		delete(s.reportTokens, item.ReportToken)
	}
}

func normalizeProxyURL(raw string) string {
	value := strings.TrimSpace(raw)
	if value != "" && !strings.Contains(value, "://") {
		value = "http://" + value
	}
	return value
}

func validateProxyURL(raw string) error {
	if raw == "" {
		return nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return errors.New("proxy URL must be an absolute URL")
	}
	switch parsed.Scheme {
	case "http", "https", "socks5", "socks5h":
		return nil
	default:
		return errors.New("proxy URL scheme must be http, https, socks5, or socks5h")
	}
}

func displayProxy(raw string) string {
	if raw == "" {
		return "Direct"
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "Proxy configured"
	}
	return parsed.Scheme + "://" + parsed.Host
}

func proxyHTTPClient(proxyURL string) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 20
	transport.MaxIdleConnsPerHost = 10
	transport.IdleConnTimeout = 60 * time.Second
	transport.ResponseHeaderTimeout = 30 * time.Second
	if proxyURL != "" {
		parsed, _ := url.Parse(proxyURL)
		transport.Proxy = http.ProxyURL(parsed)
	}
	return &http.Client{Transport: transport, Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func redactProxyError(err error, proxyURL string) error {
	if err == nil || proxyURL == "" {
		return err
	}
	message := strings.ReplaceAll(err.Error(), proxyURL, displayProxy(proxyURL))
	if parsed, parseErr := url.Parse(proxyURL); parseErr == nil && parsed.User != nil {
		message = strings.ReplaceAll(message, parsed.User.String()+"@", "***@")
	}
	return errors.New(message)
}

func randomID(prefix string, byteCount int) (string, error) {
	raw := make([]byte, byteCount)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("create onboarding identifier: %w", err)
	}
	return prefix + hex.EncodeToString(raw), nil
}

func randomToken(byteCount int) (string, error) {
	raw := make([]byte, byteCount)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("create onboarding token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func truncate(value string, maxLength int) string {
	if len(value) <= maxLength {
		return value
	}
	return value[:maxLength] + "..."
}
