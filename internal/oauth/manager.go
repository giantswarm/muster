package oauth

import (
	"context"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/giantswarm/mcp-oauth/providers/oidc"
	"github.com/giantswarm/mcp-oauth/security"

	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/egress"
	"github.com/giantswarm/muster/v5/pkg/logging"
	"github.com/giantswarm/muster/v5/pkg/tlsutil"
)

// AuthCompletionCallback is called after successful OAuth authentication.
type AuthCompletionCallback func(ctx context.Context, sessionID, userID, serverName, accessToken string) error

// Manager coordinates OAuth flows for remote MCP server authentication.
// It manages the OAuth MCP client, HTTP handlers, and integrates with the aggregator.
type Manager struct {
	mu sync.RWMutex

	// Configuration (OAuth MCP client/proxy configuration for authenticating TO remote MCP servers)
	config config.OAuthMCPClientConfig

	// Core components
	client         *Client
	handler        *Handler
	tokenExchanger *TokenExchanger
	idJAGProvider  *config.DexConfig
	// idJAGCIMD is muster's ID-JAG Client ID Metadata Document, or nil
	// without a client assertion signing key.
	idJAGCIMD []byte

	// Server authentication metadata: serverName -> AuthServerConfig
	serverConfigs map[string]*AuthServerConfig

	// Callback to establish session connection after authentication
	authCompletionCallback AuthCompletionCallback
}

// parsePostLoginRedirect validates an operator-configured post-login redirect
// target: it must be an absolute http(s) URL. The value never comes from
// request input, so this guards against misconfiguration, not attackers.
func parsePostLoginRedirect(raw string) (*url.URL, error) {
	target, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if (target.Scheme != "https" && target.Scheme != "http") || target.Host == "" {
		return nil, fmt.Errorf("must be an absolute http(s) URL")
	}
	return target, nil
}

// AuthServerConfig holds OAuth configuration for a specific remote MCP server.
type AuthServerConfig struct {
	ServerName string
	Issuer     string
	Scope      string
}

// ManagerOption configures optional Manager parameters.
type ManagerOption func(*managerOptions)

type managerOptions struct {
	clientOpts                  []ClientOption
	idJAGProvider               *config.DexConfig
	clientAssertionKeyEncryptor *security.Encryptor
}

// WithValkeyTokenStore injects a Valkey-backed TokenStorer into the OAuth client.
func WithValkeyTokenStore(ts TokenStorer) ManagerOption {
	return func(o *managerOptions) {
		o.clientOpts = append(o.clientOpts, WithTokenStorer(ts))
	}
}

// WithValkeyStateStore injects a Valkey-backed StateStorer into the OAuth client.
func WithValkeyStateStore(ss StateStorer) ManagerOption {
	return func(o *managerOptions) {
		o.clientOpts = append(o.clientOpts, WithStateStorer(ss))
	}
}

// WithValkeyClientCredentialStore injects a Valkey-backed
// ClientCredentialStorer into the OAuth client, so DCR-issued client
// credentials are shared across replicas.
func WithValkeyClientCredentialStore(cs ClientCredentialStorer) ManagerOption {
	return func(o *managerOptions) {
		o.clientOpts = append(o.clientOpts, WithClientCredentialStorer(cs))
	}
}

// NewManager creates a new OAuth manager with the given configuration.
// The cfg parameter contains the OAuth MCP client/proxy configuration for
// authenticating TO remote MCP servers.
func NewManager(cfg config.OAuthMCPClientConfig, opts ...ManagerOption) *Manager {
	if !cfg.Enabled {
		logging.Info("OAuth", "OAuth proxy is disabled")
		return nil
	}

	var mopts managerOptions
	for _, opt := range opts {
		opt(&mopts)
	}

	// Use the effective client ID (auto-derived from PublicURL if not explicitly set)
	effectiveClientID := cfg.GetEffectiveClientID()
	// Use the effective CIMD scopes (defaults to comprehensive Google API scopes for SSO)
	cimdScopes := cfg.GetCIMDScopes()
	client := NewClient(effectiveClientID, cfg.PublicURL, cfg.CallbackPath, cimdScopes, mopts.clientOpts...)

	handler := NewHandler(client)
	if len(cfg.PostLoginRedirectAllowlist) > 0 {
		var prefixes []*url.URL
		for _, raw := range cfg.PostLoginRedirectAllowlist {
			prefix, err := parsePostLoginRedirect(raw)
			if err != nil {
				logging.Warn("OAuth", "Ignoring invalid oauth.mcpClient.postLoginRedirectAllowlist entry %q: %v", raw, err)
				continue
			}
			prefixes = append(prefixes, prefix)
		}
		handler.SetPostLoginRedirectAllowlist(prefixes)
		logging.Info("OAuth", "Post-login redirect allowlist enabled with %d entries", len(prefixes))
	}

	exchangeOptions := tokenExchangerOptions(cfg)
	var idJAGCIMD []byte
	if mopts.clientAssertionKeyEncryptor != nil && cfg.GetIDJAGCIMDClientID() != "" {
		signer, keys, err := clientAssertionKeys(mopts.clientAssertionKeyEncryptor, cfg.GetClientAssertionKeyVersion())
		if err == nil {
			idJAGCIMD, err = marshalIDJAGCIMD(cfg.GetIDJAGCIMDClientID(), keys)
		}
		if err != nil {
			logging.Error("OAuth", err, "ID-JAG redemption is disabled: no client assertion signing key")
		} else {
			exchangeOptions.ClientAssertionSigner = signer
			exchangeOptions.IDJAGCIMDClientID = cfg.GetIDJAGCIMDClientID()
		}
	}
	tokenExchanger := NewTokenExchangerWithOptions(exchangeOptions)

	m := &Manager{
		config:         cfg,
		client:         client,
		handler:        handler,
		tokenExchanger: tokenExchanger,
		idJAGProvider:  mopts.idJAGProvider,
		idJAGCIMD:      idJAGCIMD,
		serverConfigs:  make(map[string]*AuthServerConfig),
	}

	// Set manager reference on handler for callback handling
	handler.SetManager(m)

	// Log whether we're serving our own CIMD
	if cfg.ShouldServeCIMD() {
		logging.Info("OAuth", "OAuth manager initialized with self-hosted CIMD (publicURL=%s, clientID=%s, cimdPath=%s)",
			cfg.PublicURL, effectiveClientID, cfg.GetCIMDPath())
	} else {
		logging.Info("OAuth", "OAuth manager initialized with external CIMD (publicURL=%s, clientID=%s)",
			cfg.PublicURL, effectiveClientID)
	}

	return m
}

// IsEnabled returns whether OAuth proxy is enabled.
func (m *Manager) IsEnabled() bool {
	return m != nil && m.config.Enabled
}

// GetHTTPHandler returns the HTTP handler for OAuth endpoints.
func (m *Manager) GetHTTPHandler() http.Handler {
	if m == nil {
		return nil
	}
	return m.handler
}

// GetCallbackPath returns the configured callback path.
func (m *Manager) GetCallbackPath() string {
	if m == nil {
		return ""
	}
	return m.config.CallbackPath
}

// GetStartPath returns the path of the OAuth proxy start endpoint.
func (m *Manager) GetStartPath() string {
	if m == nil {
		return ""
	}
	return config.DefaultOAuthProxyStartPath
}

// GetStartHandler returns the HTTP handler for the OAuth proxy start endpoint.
func (m *Manager) GetStartHandler() http.HandlerFunc {
	if m == nil {
		return nil
	}
	return m.handler.HandleStart
}

// GetCIMDPath returns the path for serving the CIMD.
func (m *Manager) GetCIMDPath() string {
	if m == nil {
		return ""
	}
	return m.config.GetCIMDPath()
}

// ShouldServeCIMD returns true if muster should serve its own CIMD.
func (m *Manager) ShouldServeCIMD() bool {
	if m == nil {
		return false
	}
	return m.config.ShouldServeCIMD()
}

// GetCIMDHandler returns the HTTP handler for serving the CIMD.
func (m *Manager) GetCIMDHandler() http.HandlerFunc {
	if m == nil || m.handler == nil {
		return nil
	}
	return m.handler.ServeCIMD
}

// ClientIDMetadataDocuments returns the handlers of the Client ID Metadata
// Documents muster serves itself, keyed by request path: the public sign-in
// client when muster hosts its own, and the ID-JAG client when a public URL and
// a client assertion signing key are configured.
func (m *Manager) ClientIDMetadataDocuments() map[string]http.HandlerFunc {
	if m == nil || m.handler == nil {
		return nil
	}
	documents := map[string]http.HandlerFunc{}
	if path := m.config.GetCIMDPath(); m.config.ShouldServeCIMD() && path != "" {
		documents[path] = m.handler.ServeCIMD
	}
	if m.idJAGCIMD != nil {
		documents[config.DefaultOAuthIDJAGCIMDPath] = serveIDJAGCIMD(m.idJAGCIMD)
	}
	return documents
}

// RegisterServer registers OAuth configuration for a remote MCP server.
func (m *Manager) RegisterServer(serverName, issuer, scope string) {
	if m == nil {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.serverConfigs[serverName] = &AuthServerConfig{
		ServerName: serverName,
		Issuer:     issuer,
		Scope:      scope,
	}

	logging.Debug("OAuth", "Registered OAuth config for server=%s issuer=%s scope=%s",
		serverName, issuer, scope)
}

// GetServerConfig returns the OAuth configuration for a server.
func (m *Manager) GetServerConfig(serverName string) *AuthServerConfig {
	if m == nil {
		return nil
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	return m.serverConfigs[serverName]
}

// GetToken retrieves a valid token for the given session and server.
// mcp-go handles token refresh via its transport layer, so this method
// simply returns the stored token without proactive refresh.
func (m *Manager) GetToken(sessionID, serverName string) *pkgoauth.Token {
	if m == nil {
		return nil
	}

	m.mu.RLock()
	serverCfg := m.serverConfigs[serverName]
	m.mu.RUnlock()

	if serverCfg == nil {
		return nil
	}

	return m.client.GetToken(sessionID, serverCfg.Issuer, serverCfg.Scope)
}

// GetTokenByIssuer retrieves a valid token for the given session and issuer.
// This is used for SSO when we have the issuer from a 401 response.
func (m *Manager) GetTokenByIssuer(sessionID, issuer string) *pkgoauth.Token {
	if m == nil {
		return nil
	}

	return m.client.tokenStore.GetByIssuer(sessionID, issuer)
}

// PinIssuer records an operator-configured authorization server, see
// Client.PinIssuer.
func (m *Manager) PinIssuer(issuer string, pin IssuerPin, metadata *pkgoauth.Metadata) {
	if m == nil {
		return
	}
	m.client.PinIssuer(issuer, pin, metadata)
}

// UnpinIssuer forgets an operator-configured authorization server, see
// Client.UnpinIssuer.
func (m *Manager) UnpinIssuer(issuer string) {
	if m == nil {
		return
	}
	m.client.UnpinIssuer(issuer)
}

// ForgetTenantIssuers removes the stored state of an organization namespace,
// see Client.ForgetTenantIssuers.
func (m *Manager) ForgetTenantIssuers(ctx context.Context, namespace string, issuerKeys []string) error {
	if m == nil {
		return nil
	}
	return m.client.ForgetTenantIssuers(ctx, namespace, issuerKeys)
}

// GetTokenByIssuerForUser is GetTokenByIssuer with the subject-scoped grant
// fallback, see Client.GetByIssuerForUser.
func (m *Manager) GetTokenByIssuerForUser(sessionID, userID, issuer string) *pkgoauth.Token {
	if m == nil {
		return nil
	}
	return m.client.GetByIssuerForUser(sessionID, userID, issuer)
}

// SubjectGrantForRelease returns the person's grant for a subject-scoped
// issuer, refreshed when due, for release to a trusted relying party through
// the token broker; nil when the person holds none. See Client.SubjectGrant.
//
// A grant of a server outside muster's namespace is never released: a relying
// party names a plain issuer, and a tenant key is refused if named.
func (m *Manager) SubjectGrantForRelease(ctx context.Context, userID, issuer string) *pkgoauth.Token {
	if m == nil || api.IsTenantIssuerKey(issuer) {
		return nil
	}
	return m.client.SubjectGrant(ctx, userID, issuer)
}

// ForgetSubjectGrant drops the person's grant for an issuer whatever its pin
// says now, see Client.ForgetSubjectGrant.
func (m *Manager) ForgetSubjectGrant(userID, issuer string) {
	if m == nil {
		return
	}
	m.client.ForgetSubjectGrant(userID, issuer)
}

// ClearTokenByIssuerForUser removes the session's tokens for an issuer and,
// for a subject-scoped issuer, the person's grant, see
// Client.DeleteByIssuerForUser.
func (m *Manager) ClearTokenByIssuerForUser(sessionID, userID, issuer string) {
	if m == nil {
		return
	}
	m.client.DeleteByIssuerForUser(sessionID, userID, issuer)
	logging.Debug("OAuth", "Cleared tokens for session=%s user=%s issuer=%s",
		logging.TruncateIdentifier(sessionID), logging.TruncateIdentifier(userID), issuer)
}

// IssuerSubjectScoped reports whether the issuer's grants belong to the
// person, see Client.IssuerSubjectScoped.
func (m *Manager) IssuerSubjectScoped(issuer string) bool {
	if m == nil {
		return false
	}
	return m.client.IssuerSubjectScoped(issuer)
}

// ClearTokenByIssuer removes all tokens for a given session and issuer.
func (m *Manager) ClearTokenByIssuer(sessionID, issuer string) {
	if m == nil {
		return
	}

	m.client.tokenStore.DeleteByIssuer(sessionID, issuer)
	logging.Debug("OAuth", "Cleared tokens for session=%s issuer=%s", logging.TruncateIdentifier(sessionID), issuer)
}

// DeleteTokensByUser removes all downstream tokens for a given user across all sessions.
// This is used during "sign out everywhere" to clear all server-side token state.
func (m *Manager) DeleteTokensByUser(userID string) {
	if m == nil {
		return
	}

	m.client.tokenStore.DeleteByUser(userID)
	logging.Debug("OAuth", "Deleted all tokens for user=%s", logging.TruncateIdentifier(userID))
}

// DeleteTokensBySession removes all downstream tokens for a given session.
// This is used during per-session logout via token family revocation.
func (m *Manager) DeleteTokensBySession(sessionID string) {
	if m == nil {
		return
	}

	m.client.tokenStore.DeleteBySession(sessionID)
	logging.Debug("OAuth", "Deleted all tokens for session=%s", logging.TruncateIdentifier(sessionID))
}

// StoreToken persists a token for the given session and issuer.
// The userID is stored alongside for reverse-lookup by user; a token of a
// subject-scoped issuer is filed under the person as well, where
// SubjectGrantForRelease finds it (see Client.StoreToken).
func (m *Manager) StoreToken(sessionID, userID, issuer string, token *pkgoauth.Token) {
	if m == nil || token == nil {
		return
	}
	m.client.storeTokenUnder(sessionID, userID, issuer, token)
}

// CreateAuthChallenge creates an authentication challenge for a 401 response.
// Returns the auth URL the user should visit and the challenge response.
func (m *Manager) CreateAuthChallenge(ctx context.Context, params AuthChallengeParams) (*AuthRequiredResponse, error) {
	if m == nil {
		return nil, fmt.Errorf("OAuth proxy is disabled")
	}

	// Register server config if we got it from the 401
	m.RegisterServer(params.ServerName, params.Issuer, params.Scope)

	registrationReset := false
	if params.ResetClientRegistration {
		registrationReset = m.client.ResetClientRegistration(params.Issuer)
	}

	// Generate authorization URL (code verifier is stored with the state)
	authURL, resolved, err := m.client.GenerateAuthURL(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("failed to generate auth URL: %w", err)
	}

	message := fmt.Sprintf("Authentication required for %s. Please visit the link below to authenticate.", params.ServerName)
	switch resolved.Method {
	case ClientIDMethodCIMDFallback:
		message += " Note: this server's authorization server advertises neither Client ID Metadata Document support nor dynamic client registration; the sign-in may be rejected if it requires pre-registered clients."
	case ClientIDMethodDCRFailed:
		message += fmt.Sprintf(" Note: this server's authorization server rejected muster's dynamic client registration (%v); muster falls back to its client metadata URL as client_id, which the server may reject as an unregistered client.", resolved.RegistrationError)
	}
	if registrationReset {
		message += " Muster's previous client registration with the authorization server was discarded as requested; this sign-in uses a fresh registration."
	}

	challenge := &AuthRequiredResponse{
		Status:         "auth_required",
		AuthURL:        authURL,
		ServerName:     params.ServerName,
		Message:        message,
		ClientIDMethod: resolved.Method,
	}

	logging.Info("OAuth", "Created auth challenge for session=%s server=%s",
		logging.TruncateIdentifier(params.SessionID), params.ServerName)

	return challenge, nil
}

// SetAuthCompletionCallback sets the callback to be called after successful authentication.
// The aggregator uses this to establish session connections after browser OAuth completes.
func (m *Manager) SetAuthCompletionCallback(callback AuthCompletionCallback) {
	if m == nil {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.authCompletionCallback = callback
	logging.Debug("OAuth", "Auth completion callback registered")
}

// ExchangeTokenForRemoteCluster exchanges a local token for one valid on a remote cluster.
// This implements RFC 8693 Token Exchange for cross-cluster SSO scenarios.
//
// Args:
//   - ctx: Context for the operation
//   - localToken: The local ID token to exchange
//   - userID: The user's unique identifier (from validated JWT 'sub' claim)
//   - config: Token exchange configuration for the remote cluster
//
// Returns the exchanged access token, or an error if exchange fails.
func (m *Manager) ExchangeTokenForRemoteCluster(ctx context.Context, localToken, userID string, config *api.TokenExchangeConfig) (string, error) {
	result, err := m.exchangeToken(ctx, localToken, userID, config)
	if err != nil {
		return "", err
	}
	return result.AccessToken, nil
}

func (m *Manager) exchangeToken(ctx context.Context, localToken, userID string, config *api.TokenExchangeConfig) (*ExchangeResult, error) {
	if m == nil {
		return nil, fmt.Errorf("OAuth proxy is disabled")
	}
	if m.tokenExchanger == nil {
		return nil, fmt.Errorf("token exchanger not initialized")
	}
	if config == nil {
		return nil, fmt.Errorf("token exchange config is nil")
	}
	if config.IDJAG != nil {
		resolved, err := m.resolveIDJAGSource(ctx, config)
		if err != nil {
			return nil, err
		}
		config = resolved
	}

	result, err := m.tokenExchanger.Exchange(ctx, &ExchangeRequest{
		ForceRefresh:     api.TokenExchangeRefreshRequested(ctx),
		Config:           config,
		SubjectToken:     localToken,
		SubjectTokenType: "", // defaults to ID token
		UserID:           userID,
	})
	if err != nil {
		return nil, fmt.Errorf("exchange token for backend: %w", err)
	}

	return result, nil
}

// ProbeTokenEndpoint checks that the token endpoint of config answers as an
// authorization server (see TokenExchanger.Probe).
func (m *Manager) ProbeTokenEndpoint(ctx context.Context, config *api.TokenExchangeConfig) error {
	if m == nil {
		return fmt.Errorf("OAuth proxy is disabled")
	}
	if m.tokenExchanger == nil {
		return fmt.Errorf("token exchanger not initialized")
	}
	if config != nil && config.IDJAG != nil {
		resolved, err := m.resolveIDJAGSource(ctx, config)
		if err != nil {
			return err
		}
		return m.tokenExchanger.probeIDJAG(ctx, resolved)
	}
	return m.tokenExchanger.Probe(ctx, config)
}

// GetTokenExchanger returns the token exchanger for direct access.
// This is useful for cache management and monitoring.
func (m *Manager) GetTokenExchanger() *TokenExchanger {
	if m == nil {
		return nil
	}
	return m.tokenExchanger
}

// GetClientCredentialsForIssuer returns the client_id and client_secret the
// OAuth flows use against the given issuer (CIMD URL or DCR-issued
// credentials), without triggering a new registration. Used to configure
// mcp-go's transport-level token refresh.
func (m *Manager) GetClientCredentialsForIssuer(ctx context.Context, issuer string) (clientID, clientSecret string) {
	if m == nil {
		return "", ""
	}
	return m.client.GetClientCredentialsForIssuer(ctx, issuer)
}

// SignInFinished reports whether the callback of the sign-in a start URL
// names ran to its end for the session, see Client.SignInFinished.
func (m *Manager) SignInFinished(sessionID, startURL string) bool {
	if m == nil {
		return false
	}
	return m.client.SignInFinished(sessionID, startURL)
}

// Stop stops the OAuth manager and cleans up resources.
func (m *Manager) Stop() {
	if m == nil {
		return
	}

	m.client.Stop()
	logging.Info("OAuth", "OAuth manager stopped")
}

// tokenExchangerOptions selects the client for RFC 8693 cross-cluster SSO.
// An MCPServer chooses its token endpoint, so the SSRF guard stays on by
// default. tokenExchange.allowPrivateIPTokenEndpointHosts lets the listed
// token endpoint hosts resolve to RFC 1918 and RFC 4193 addresses and keeps
// the guard for every other host; with --extra-ca-file that client also
// trusts the extra CA. With --extra-ca-file and no listed hosts the client
// dials on the process-wide transport, which carries the extra CA, with no
// private-address guard, and a startup warning says to list the hosts.
func tokenExchangerOptions(cfg config.OAuthMCPClientConfig) TokenExchangerOptions {
	hosts := cfg.TokenExchange.AllowPrivateIPTokenEndpointHosts
	processTransport := processClient()
	switch {
	case cfg.TokenExchange.AllowPrivateIP: //nolint:staticcheck // SA1019: accepted until no installation sets it
		logging.Warn("OAuth", "DEPRECATED: oauth.mcpClient.tokenExchange.allowPrivateIP lifts the private-IP check for every token endpoint; list the hosts in oauth.mcpClient.tokenExchange.allowPrivateIPTokenEndpointHosts instead")
		if len(hosts) > 0 {
			logging.Warn("OAuth", "oauth.mcpClient.tokenExchange.allowPrivateIP overrides allowPrivateIPTokenEndpointHosts %v: every token endpoint may resolve to a private address", hosts)
		}
		return TokenExchangerOptions{AllowPrivateIP: true, HTTPClient: processTransport}
	case len(hosts) > 0:
		return TokenExchangerOptions{
			HTTPClient: tracedClient(oidc.NewHostScopedPrivateIPHTTPClient(hosts, oidc.DefaultHTTPTimeout, extraCAPool(cfg.ExtraCAFile))),
		}
	case cfg.ExtraCAFile != "":
		logging.Warn("OAuth", "--extra-ca-file without oauth.mcpClient.tokenExchange.allowPrivateIPTokenEndpointHosts lets every token endpoint resolve to any private, loopback or link-local address; list the token endpoint hosts that resolve privately: a later release keeps the SSRF guard on here")
		return TokenExchangerOptions{AllowPrivateIP: true, HTTPClient: processTransport}
	default:
		return TokenExchangerOptions{}
	}
}

// processTokenTimeout bounds a token request of an operator endpoint.
const processTokenTimeout = 30 * time.Second

// processClient is the client of the token requests to the operator's own
// endpoints (token exchange with --extra-ca-file or the deprecated
// allowPrivateIP, broker targets): the
// process transport, which carries --extra-ca-file, with the cross-origin
// redirect rule. net/http would otherwise resend the form, subject token and
// client credentials included, on a 307 or 308 to another origin.
func processClient() *http.Client {
	client := egress.NewClient(egress.Platform)
	client.Timeout = processTokenTimeout
	return client
}

// extraCAPool returns the system roots plus the PEM file at path, or nil
// (the system roots) when path is empty or cannot be read. Bootstrap has
// already loaded the same file into the process-wide transport and fails
// startup when it cannot.
func extraCAPool(path string) *x509.CertPool {
	if path == "" {
		return nil
	}
	pool, err := tlsutil.LoadCAPool(path)
	if err != nil {
		logging.Error("OAuth", err, "Token exchange: cannot load --extra-ca-file %s; the host-scoped client trusts the system roots only", path)
		return nil
	}
	return pool
}
