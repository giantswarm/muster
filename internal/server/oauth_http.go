package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"

	oauth "github.com/giantswarm/mcp-oauth"
	oauthhandler "github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/giantswarm/mcp-oauth/providers/dex"
	"github.com/giantswarm/mcp-oauth/providers/google"
	"github.com/giantswarm/mcp-oauth/security"
	oauthserver "github.com/giantswarm/mcp-oauth/server"
	"github.com/giantswarm/mcp-oauth/storage"
	"github.com/giantswarm/mcp-oauth/storage/memory"
	"github.com/giantswarm/mcp-oauth/storage/valkey"
	valkeygo "github.com/valkey-io/valkey-go"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/valkeyclient"
	"github.com/giantswarm/muster/v5/pkg/logging"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
	"github.com/giantswarm/muster/v5/pkg/tlsutil"
)

const (
	// OAuthProviderDex is the Dex OIDC provider type.
	OAuthProviderDex = "dex"
	// OAuthProviderGoogle is the Google OAuth provider type.
	OAuthProviderGoogle = "google"

	// DefaultAccessTokenTTL is the configured TTL for access tokens (30 minutes).
	// This is intentionally set to match the Dex idTokens expiry (30m) so that
	// capTokenExpiry in mcp-oauth doesn't need to cap it further. If Dex's
	// idTokens expiry is shorter than this value, capTokenExpiry will
	// automatically reduce the effective TTL to match the provider's token lifetime.
	DefaultAccessTokenTTL = 30 * time.Minute

	// DefaultRefreshTokenTTL is the server-side TTL for refresh tokens.
	// Derived from pkgoauth.DefaultSessionDuration to keep server and CLI in sync.
	// Aligned with Dex's absoluteLifetime (720h = 30 days). Note: muster uses a
	// rolling TTL (reset on each rotation), while Dex's absoluteLifetime is
	// measured from original issuance and does NOT reset.
	DefaultRefreshTokenTTL = pkgoauth.DefaultSessionDuration

	// DefaultIPRateLimit is the default rate limit for requests per IP (requests/second).
	// In Kubernetes deployments, traffic may arrive from multiple distinct IPs or be
	// NATed through an ingress, so per-IP limits should be generous enough to avoid
	// false positives while still protecting against abuse.
	DefaultIPRateLimit = 50
	// DefaultIPBurst is the default burst size for IP rate limiting.
	DefaultIPBurst = 100

	// DefaultUserRateLimit is the default rate limit for authenticated users (requests/second).
	DefaultUserRateLimit = 100
	// DefaultUserBurst is the default burst size for authenticated user rate limiting.
	DefaultUserBurst = 200

	// DefaultMaxClientsPerIP is the default maximum number of clients per IP address.
	DefaultMaxClientsPerIP = 10

	// DefaultSecurityEventRate bounds security-event log emission (events/second
	// per keyed event), keeping a malformed-token attack from flooding the audit
	// pipeline. Mirrors mcp-oauth's production-example default (1, 5).
	DefaultSecurityEventRate = 1
	// DefaultSecurityEventBurst is the burst size for security-event log emission.
	DefaultSecurityEventBurst = 5

	// DefaultMetadataFetchRate is the per-domain rate for CIMD outbound metadata
	// fetches (requests/second). Prevents a misbehaving or malicious client from
	// triggering unbounded outbound HTTP requests to arbitrary domains.
	DefaultMetadataFetchRate = 1
	// DefaultMetadataFetchBurst is the burst size for CIMD metadata fetch rate limiting.
	DefaultMetadataFetchBurst = 3

	// DefaultReadHeaderTimeout is the default timeout for reading request headers.
	DefaultReadHeaderTimeout = 10 * time.Second
	// DefaultWriteTimeout is the default timeout for writing responses.
	DefaultWriteTimeout = 120 * time.Second
	// DefaultIdleTimeout is the default idle timeout for keepalive connections.
	DefaultIdleTimeout = 120 * time.Second

	// logEmailPrefixLength is the number of characters to show when logging emails.
	// Only a prefix is logged for privacy reasons.
	logEmailPrefixLength = 8
)

var (
	// dexOAuthScopes are the OAuth scopes requested when using Dex OIDC provider.
	dexOAuthScopes = []string{"openid", "profile", "email", "groups", "offline_access"}

	// googleOAuthScopes are the OAuth scopes requested when using Google OAuth provider.
	googleOAuthScopes = []string{
		"https://www.googleapis.com/auth/cloud-platform",
		"https://www.googleapis.com/auth/userinfo.email",
		"https://www.googleapis.com/auth/userinfo.profile",
	}
)

// newDexProviderConfig builds the Dex provider configuration.
//
// AudienceResolver, not Scopes, carries the cross-client audiences of MCPServers
// with forwardToken: true. The provider calls it on every authorization request,
// so an MCPServer that registers after muster starts still reaches the next
// login. An ID token minted without its requiredAudiences carries only muster's
// own client, and the backend behind that MCPServer rejects it.
func newDexProviderConfig(cfg config.OAuthServerConfig, redirectURL string, caPool *x509.CertPool, resolveAudiences func() []string) *dex.Config {
	return &dex.Config{
		IssuerURL:        cfg.Dex.IssuerURL,
		ClientID:         cfg.Dex.ClientID,
		ClientSecret:     cfg.Dex.ClientSecret,
		RedirectURL:      redirectURL,
		ConnectorID:      cfg.Dex.ConnectorID,
		Scopes:           slices.Clone(dexOAuthScopes),
		AudienceResolver: resolveAudiences,
		RootCAs:          caPool,
		// One discovery attempt: LazyOAuthHTTPServer retries with backoff and
		// stops on shutdown, which NewProvider's own retry cannot.
		DiscoveryTimeout: time.Nanosecond,
	}
}

// OAuthHTTPServer wraps an MCP HTTP handler with OAuth 2.1 authentication.
// It provides both OAuth server functionality (authorization, token issuance)
// and resource server protection (token validation middleware).
type OAuthHTTPServer struct {
	config              config.OAuthServerConfig
	oauthServer         *oauth.Server
	oauthHandler        *oauthhandler.Handler
	tokenStore          storage.TokenStore
	httpServer          *http.Server
	mcpHandler          http.Handler
	debug               bool
	onAuthenticated     func(ctx context.Context, sessionID string)
	replayValkeyClient  valkeygo.Client      // shared by the Valkey-backed OAuth replay stores
	dexAudiences        *dexAudienceResolver // non-nil only under the Dex provider
	storageCleanupOnce  sync.Once
	stopOptionResources func()
}

// NewOAuthHTTPServer creates a new OAuth-enabled HTTP server that wraps
// the provided MCP handler with authentication protection. Caller-provided
// mcp-oauth options (e.g. token-family lifecycle handlers) are forwarded to
// the underlying OAuth server.
func NewOAuthHTTPServer(cfg config.OAuthServerConfig, mcpHandler http.Handler, debug bool, opts ...oauth.ServerOption) (*OAuthHTTPServer, error) {
	if !cfg.Enabled {
		return nil, fmt.Errorf("OAuth server is not enabled")
	}

	if err := validateIdentityCheckConnectors(cfg); err != nil {
		return nil, err
	}
	if err := validateHTTPSRequirement(cfg.BaseURL); err != nil {
		return nil, err
	}

	components, err := createOAuthServer(cfg, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to create OAuth server: %w", err)
	}

	oauthHandler := oauthhandler.New(components.server, components.server.Logger)

	server := &OAuthHTTPServer{
		config:              cfg,
		oauthServer:         components.server,
		oauthHandler:        oauthHandler,
		tokenStore:          components.tokenStore,
		mcpHandler:          mcpHandler,
		debug:               debug,
		replayValkeyClient:  components.replayValkey,
		dexAudiences:        components.dexAudiences,
		stopOptionResources: components.stopOptionResources,
	}

	return server, nil
}

// SetOnAuthenticated registers a callback that fires on every authenticated
// MCP request after the session ID has been extracted. The aggregator uses
// this to trigger on-demand SSO connections from the HTTP middleware rather
// than from individual MCP operations.
func (s *OAuthHTTPServer) SetOnAuthenticated(fn func(ctx context.Context, sessionID string)) {
	s.onAuthenticated = fn
}

// CreateMux creates an HTTP mux that routes to both OAuth and MCP handlers.
// The MCP endpoints are protected by the OAuth ValidateToken middleware.
func (s *OAuthHTTPServer) CreateMux() http.Handler {
	mux := http.NewServeMux()

	// Liveness (/health) and readiness (/readyz) probes, unauthenticated
	healthOK := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}
	mux.HandleFunc("/health", healthOK)
	mux.HandleFunc("/readyz", healthOK)

	// Setup OAuth 2.1 endpoints
	s.setupOAuthRoutes(mux)

	// Setup OAuth proxy endpoints (for downstream auth to remote MCP servers)
	s.setupOAuthProxyRoutes(mux)

	// Setup MCP endpoint with OAuth protection
	s.setupMCPRoutes(mux)

	return mux
}

// setupOAuthRoutes registers OAuth 2.1 endpoints on the mux.
//
// Delegates to mcp-oauth's bundle helper, which registers the flow endpoints
// (/oauth/authorize, /oauth/callback, /oauth/token, /oauth/revoke,
// /oauth/register, /oauth/introspect — gated on EnableIntrospectionEndpoint),
// the Protected Resource Metadata routes (RFC 9728) for both the root and
// the /mcp sub-path, and the Authorization Server Metadata routes (RFC 8414
// + OpenID Connect Discovery).
func (s *OAuthHTTPServer) setupOAuthRoutes(mux *http.ServeMux) {
	s.oauthHandler.RegisterOAuthRoutes(mux, oauthhandler.OAuthRoutesOptions{
		MCPPath:         "/mcp",
		IncludeMetadata: true,
	})

	logging.Info("OAuth", "Registered OAuth 2.1 endpoints")
}

// setupOAuthProxyRoutes registers endpoints for the OAuth proxy (for downstream auth).
// This includes:
//   - The OAuth proxy callback for authenticating with remote MCP servers (at /oauth/proxy/callback)
//   - The self-hosted CIMD for remote servers to fetch our client metadata
//
// Note: The proxy callback path (/oauth/proxy/callback) is different from the OAuth server
// callback (/oauth/callback) to avoid route conflicts. They handle different OAuth flows:
//   - /oauth/callback: Cursor authenticating TO muster (OAuth server flow)
//   - /oauth/proxy/callback: Muster authenticating WITH remote servers (OAuth proxy flow)
func (s *OAuthHTTPServer) setupOAuthProxyRoutes(mux *http.ServeMux) {
	oauthProxyHandler := api.GetOAuthHandler()
	if oauthProxyHandler == nil || !oauthProxyHandler.IsEnabled() {
		return
	}

	// Mount the OAuth proxy callback handler for remote server authentication
	callbackPath := oauthProxyHandler.GetCallbackPath()
	if callbackPath != "" {
		mux.Handle(callbackPath, oauthProxyHandler.GetHTTPHandler())
		logging.Info("OAuth", "Mounted OAuth proxy callback at %s", callbackPath)
		// The callback of the servers outside muster's namespace, one
		// redirect URI per namespace.
		mux.Handle(config.OAuthProxyNamespaceCallbackPattern, oauthProxyHandler.GetHTTPHandler())
		logging.Info("OAuth", "Mounted OAuth proxy namespace callback at %s", config.OAuthProxyNamespaceCallbackPattern)
	}

	// Mount the OAuth proxy start endpoint (browser entry point of the flow)
	startPath := oauthProxyHandler.GetStartPath()
	if startPath != "" {
		mux.HandleFunc(startPath, oauthProxyHandler.GetStartHandler())
		logging.Info("OAuth", "Mounted OAuth proxy start at %s", startPath)
	}

	// Mount the self-hosted CIMD if enabled
	// This allows remote MCP servers to fetch muster's client metadata
	if oauthProxyHandler.ShouldServeCIMD() {
		cimdPath := oauthProxyHandler.GetCIMDPath()
		cimdHandler := oauthProxyHandler.GetCIMDHandler()
		if cimdPath != "" && cimdHandler != nil {
			mux.HandleFunc(cimdPath, cimdHandler)
			logging.Info("OAuth", "Mounted self-hosted CIMD at %s", cimdPath)
		}
	}
}

// setupMCPRoutes registers MCP endpoints with OAuth protection.
func (s *OAuthHTTPServer) setupMCPRoutes(mux *http.ServeMux) {
	// Create middleware to inject access token into context for downstream use
	accessTokenInjector := s.createAccessTokenInjectorMiddleware(s.mcpHandler)

	protected := s.withOrganizationPrincipals(s.oauthHandler.ValidateToken(accessTokenInjector))
	mux.Handle("/mcp", protected)
	mux.Handle("/sse", protected)
	mux.Handle("/message", protected)

	logging.Info("OAuth", "Protected MCP endpoints with OAuth middleware")
}

// createAccessTokenInjectorMiddleware creates middleware that injects the user's
// OAuth access token into the request context. This token can then be used
// for downstream authentication (e.g., to remote MCP servers).
//
// After extracting credentials, the middleware fires the onAuthenticated callback
// (if set) to trigger on-demand SSO connections for any uncached SSO servers.
func (s *OAuthHTTPServer) createAccessTokenInjectorMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := ContextWithCallerTokens(r.Context(), CallerTokens{})
		r = r.WithContext(ctx)

		// Get user info from context (set by ValidateToken middleware)
		userInfo, ok := oauthhandler.UserInfoFromContext(ctx)
		if ok && s.isClientOwnToken(userInfo) {
			// An organization principal's token was served ahead of
			// mcp-oauth (withOrganizationPrincipals); any other client's
			// own token never passes as a person.
			s.refuseClientOwnToken(w, r, userInfo)
			return
		}
		if ok && s.isDelegated(userInfo) {
			s.serveDelegated(w, r, userInfo, next)
			return
		}

		if !ok || userInfo == nil {
			if s.debug {
				logging.Debug("OAuth", "No user info in context, proceeding without token injection")
			}
			next.ServeHTTP(w, r)
			return
		}
		ctx = ContextWithBearerToken(ctx, extractBearerToken(r))

		// Always propagate session ID early so onAuthenticated callbacks can
		// detect sessions with broken refresh chains even when the ID token
		// is missing.
		if sessionID, ok := oauthhandler.SessionIDFromContext(ctx); ok {
			ctx = api.WithSessionID(ctx, sessionID)
		}
		ctx = api.WithSignInIdentity(ctx, s.signInIdentity(userInfo))
		r = r.WithContext(ctx)
		if userInfo.TokenSource == providers.TokenSourceTrustedIssuer {
			s.serveTrustedIssuer(w, r, userInfo, next)
			return
		}

		if userInfo.Email == "" {
			// An emailless identity can still be a valid forwarded ID token
			// (a Dex identity whose connector supplies no email). The
			// forwarded-token path authenticates on `sub`, not email, so try
			// it before giving up. Falls through unchanged when the bearer is
			// not an acceptable forwarded ID token.
			if s.injectExternalIDToken(w, r, ctx, next) {
				return
			}
			if s.debug {
				logging.Debug("OAuth", "User info has no email, proceeding without token injection")
			}
			// The session is authenticated even without an email: fire the
			// callback so its session-scoped backends are established with the
			// validated bearer.
			s.fireOnAuthenticated(ctx)
			next.ServeHTTP(w, r)
			return
		}

		// Look up the upstream provider token by the muster access token.
		// After a token refresh, only the access-token-keyed entry in the
		// token store has the fresh upstream token (with a valid ID token);
		// the email-keyed entry that was used before is never updated by
		// mcp-oauth's RefreshAccessToken and becomes stale.
		token, err := s.getProviderToken(ctx, r)
		if err != nil {
			// The store did not answer: nothing is known about the person's
			// credentials. Firing onAuthenticated without the subject token
			// would revoke the session, so the client retries.
			writeUnavailable(w)
			return
		}
		if token == nil {
			// The bearer token was accepted by ValidateToken but muster's token
			// store has no entry for it. This happens when a client presents a
			// JWT issued directly by the upstream IdP (e.g. a Dex ID token) and
			// mcp-oauth accepted it via the TrustedAudiences path. Treat the
			// bearer token itself as the ID token and synthesize a stable
			// session so downstream SSO flows can run.
			if s.injectExternalIDToken(w, r, ctx, next) {
				return
			}

			logging.Warn("OAuth", "SSO: No token stored for email=%s (SSO forwarding will not work)",
				truncateEmail(userInfo.Email))
			r = r.WithContext(ctx)
			s.fireOnAuthenticated(ctx)
			next.ServeHTTP(w, r)
			return
		}

		// Extract the ID token for downstream OIDC authentication.
		idToken := GetIDToken(token)
		if idToken == "" {
			logging.Warn("OAuth", "SSO: No ID token in stored token for email=%s (has access_token=%v, has refresh_token=%v). SSO forwarding will not work. Check if upstream IdP returns id_token.",
				truncateEmail(userInfo.Email), token.AccessToken != "", token.RefreshToken != "")
			r = r.WithContext(ctx)
			s.fireOnAuthenticated(ctx)
			next.ServeHTTP(w, r)
			return
		}

		// Inject the ID token into context for downstream SSO use
		ctx = ContextWithIDToken(ctx, idToken)

		// Extract and inject the authenticated user's subject (sub claim) for user identity.
		if subject := extractSubjectFromIDToken(idToken); subject != "" {
			ctx = api.WithSubject(ctx, subject)
		}

		r = r.WithContext(ctx)
		s.fireOnAuthenticated(ctx)

		if s.debug {
			logging.Debug("OAuth", "SSO: ID token available for forwarding (email=%s)", truncateEmail(userInfo.Email))
		}

		next.ServeHTTP(w, r)
	})
}

// musterIssuer returns the OAuth issuer URL used as the key when storing
// tokens in the OAuth proxy token store. This MUST match the issuer the
// aggregator uses for lookups (see aggregator.getMusterIssuer): for Dex,
// that's the upstream Dex issuer URL; for other providers, it's muster's
// own base URL.
//
// Returns empty string when no issuer can be determined.
func (s *OAuthHTTPServer) musterIssuer() string {
	if s.config.Provider == OAuthProviderDex && s.config.Dex.IssuerURL != "" {
		return s.config.Dex.IssuerURL
	}
	return s.config.BaseURL
}

// acceptForwardedIDToken is a test seam around (*oauth.Server).AcceptForwardedIDToken.
// Tests stub this to avoid needing a real JWKS/provider setup; production code
// leaves it at its default.
var acceptForwardedIDToken = func(s *oauth.Server, ctx context.Context, bearerToken string) (*oauthserver.ForwardedIDTokenAcceptance, error) {
	return s.AcceptForwardedIDToken(ctx, bearerToken)
}

// acceptTrustedIssuerToken is a test seam around (*oauth.Server).AcceptTrustedIssuerToken.
// Used as a fallback when acceptForwardedIDToken returns ErrTrustedAudienceMismatch.
var acceptTrustedIssuerToken = func(s *oauth.Server, ctx context.Context, bearerToken string) (*oauthserver.ForwardedIDTokenAcceptance, error) {
	return s.AcceptTrustedIssuerToken(ctx, bearerToken)
}

// injectExternalIDToken handles the case where the bearer token was validated
// by mcp-oauth but muster's token store has no entry for it. Two paths are tried:
//
//  1. TrustedAudiences (AcceptForwardedIDToken): a Dex ID token forwarded
//     cross-client whose aud is listed in TrustedAudiences.
//  2. TrustedIssuers (AcceptTrustedIssuerToken): a Dex ID token from a trusted
//     issuer whose aud is one of that issuer's allowedAudiences rather than a
//     TrustedAudiences entry. AcceptForwardedIDToken returns
//     ErrTrustedAudienceMismatch for these; the TrustedIssuers path is tried
//     before giving up.
//
// On success the bearer is injected as the ID token, the verified subject and a
// deterministic session ID land in context, and the token is mirrored into the
// OAuth proxy store so downstream SSO forwarding can resolve it later.
//
// Returns true when the request was handled (next.ServeHTTP already called);
// returns false when both paths reject the token and the caller should fall
// through to the existing "no token stored" path.
func (s *OAuthHTTPServer) injectExternalIDToken(
	w http.ResponseWriter,
	r *http.Request,
	ctx context.Context,
	next http.Handler,
) bool {
	bearerToken := extractBearerToken(r)
	if bearerToken == "" {
		return false
	}

	acceptance, err := acceptForwardedIDToken(s.oauthServer, ctx, bearerToken)
	if err != nil {
		if errors.Is(err, oauth.ErrTrustedAudienceMismatch) {
			// The bearer is not a TrustedAudiences token. Try the TrustedIssuers
			// path: a Dex ID token whose aud is one of the issuer's
			// allowedAudiences.
			if s.debug {
				logging.Debug("OAuth", "SSO: forwarded ID token audience mismatch, trying TrustedIssuers path")
			}
			acceptance, err = acceptTrustedIssuerToken(s.oauthServer, ctx, bearerToken)
		}
		if isUnavailable(err) {
			// Neither accepted nor rejected: falling back would fire
			// onAuthenticated without the subject token and revoke the session.
			writeUnavailable(w)
			return true
		}
		if err != nil {
			if s.debug {
				logging.Debug("OAuth", "SSO: external token rejected, falling back: %v", err)
			}
			return false
		}
	}

	ctx = api.WithSessionID(ctx, acceptance.SessionID)
	ctx = api.WithSubject(ctx, acceptance.Subject)
	if acceptance.UserInfo != nil {
		ctx = api.WithSignInIdentity(ctx, api.SignInIdentity{Issuer: acceptance.Issuer, Subject: acceptance.UserInfo.ID})
	}
	ctx = ContextWithIDToken(ctx, bearerToken)

	// Mirror the ID token into the OAuth proxy store keyed by (sessionID,
	// musterIssuer). getIDTokenForForwarding (in the aggregator) looks here
	// for background header-func closures that run without the request
	// context. The key MUST match the issuer the aggregator computes —
	// mirror its resolution logic here. mcp-oauth's AcceptForwardedIDToken
	// intentionally does NOT mirror into TokenStore, so this keying is
	// muster's own responsibility. The mirror has its own slot under the
	// issuer (api.LoginTokenMirror): this runs on every request, and a grant
	// the proxy obtained from the same issuer for one of the session's MCP
	// servers must survive it (giantswarm/muster#1174).
	if issuer := s.musterIssuer(); issuer != "" {
		if oh := api.GetOAuthHandler(); oh != nil && oh.IsEnabled() {
			exp, err := pkgoauth.Expiry(bearerToken)
			if err != nil {
				logging.Warn("OAuth",
					"SSO: refusing to mirror forwarded ID token without parseable JWT exp (session=%s, issuer=%s): %v; re-auth required",
					logging.TruncateIdentifier(acceptance.SessionID), issuer, err)
			} else {
				api.StoreLoginIDToken(oh, acceptance.SessionID, acceptance.Subject, issuer, bearerToken, exp)
			}
		}
	}

	if s.debug {
		var email string
		if acceptance.UserInfo != nil {
			email = acceptance.UserInfo.Email
		}
		logging.Debug("OAuth", "SSO: accepted externally-issued ID token (email=%s, session=%s)",
			truncateEmail(email), logging.TruncateIdentifier(acceptance.SessionID))
	}

	r = r.WithContext(ctx)
	s.fireOnAuthenticated(ctx)
	next.ServeHTTP(w, r)
	return true
}

// fireOnAuthenticated calls the onAuthenticated callback if set and a session
// ID is available in the context. Extracted to avoid duplication across the
// multiple early-return paths in createAccessTokenInjectorMiddleware.
func (s *OAuthHTTPServer) fireOnAuthenticated(ctx context.Context) {
	if s.onAuthenticated != nil {
		if sessionID := api.GetSessionIDFromContext(ctx); sessionID != "" {
			s.onAuthenticated(ctx, sessionID)
		}
	}
}

// GetOAuthServer returns the underlying OAuth server for testing or direct access.
func (s *OAuthHTTPServer) GetOAuthServer() *oauth.Server {
	return s.oauthServer
}

// RefreshSessionProvider forces an in-process, provider-only upstream token
// refresh for the given token family. Delegates to the underlying mcp-oauth
// Server.RefreshSessionProvider, which refreshes the upstream (dex) provider
// token and fires TokenRefreshHandler — repopulating the SSO proxy store with a
// fresh ID token — without rotating the client-facing mcp refresh token. See
// the aggregator's oauthServer.RefreshSessionProvider contract for the
// rotation/deauth background (giantswarm#37164).
func (s *OAuthHTTPServer) RefreshSessionProvider(ctx context.Context, familyID string) error {
	_, err := s.oauthServer.RefreshSessionProvider(ctx, familyID)
	return err
}

// GetOAuthHandler returns the OAuth handler for testing or direct access.
func (s *OAuthHTTPServer) GetOAuthHandler() *oauthhandler.Handler {
	return s.oauthHandler
}

// ValidateTokenWithSubject guards an endpoint that acts as the person: it
// accepts the same bearers as the MCP endpoints (mcp-oauth's ValidateToken),
// refuses a token naming an acting party with 403 insufficient_scope, and puts
// the person's subject into the context. It skips the SSO and token-injection
// logic of the MCP middleware chain.
func (s *OAuthHTTPServer) ValidateTokenWithSubject(next http.Handler) http.Handler {
	return s.oauthHandler.ValidateToken(s.withValidatedSubject(next))
}

// withValidatedSubject puts the person a validated bearer was issued to into
// the context: the subject, the sign-in identity (who a sign-in link minted
// for this request must be completed by) and the session ID.
func (s *OAuthHTTPServer) withValidatedSubject(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()

		userInfo, ok := oauthhandler.UserInfoFromContext(ctx)
		if !ok || userInfo == nil || userInfo.ID == "" {
			w.Header().Set("WWW-Authenticate", s.invalidTokenChallenge())
			http.Error(w, "Unauthorized: missing user identity", http.StatusUnauthorized)
			return
		}
		// These endpoints act as the person: they bind a sandbox to them or
		// drop their tokens. A client's own token names no person, and an
		// organization principal is no person either.
		if s.isClientOwnToken(userInfo) {
			s.refuseClientOwnToken(w, r, userInfo)
			return
		}
		// A token naming an acting party (RFC 8693 §4.1 act) lets that party
		// act for the person, whatever the issuer's delegation policy, so it
		// may not.
		if namesActor(userInfo) {
			const reason = "a token naming an acting party cannot act as the person on this endpoint"
			logging.Audit(logging.AuditEvent{
				Action:  "subject_endpoint_bearer",
				Outcome: "failure",
				Subject: logging.TruncateIdentifier(userInfo.ID),
				Target:  r.Method + " " + r.URL.Path,
				Details: fmt.Sprintf("actor_iss=%s actors=[%s]", userInfo.ActorIssuer, strings.Join(actorSubjects(userInfo), ",")),
				Error:   reason,
			})
			w.Header().Set("WWW-Authenticate", s.insufficientScopeChallenge(reason))
			http.Error(w, http.StatusText(http.StatusForbidden)+": "+reason, http.StatusForbidden)
			return
		}

		ctx = api.WithSubject(ctx, userInfo.ID)
		ctx = api.WithSignInIdentity(ctx, s.signInIdentity(userInfo))

		// Propagate the session ID from mcp-oauth's ValidateToken middleware.
		if sessionID, ok := oauthhandler.SessionIDFromContext(ctx); ok {
			ctx = api.WithSessionID(ctx, sessionID)
		}

		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// GetTokenStore returns the token store for downstream OAuth passthrough.
func (s *OAuthHTTPServer) GetTokenStore() storage.TokenStore {
	return s.tokenStore
}

// Shutdown gracefully shuts down the server.
func (s *OAuthHTTPServer) Shutdown(ctx context.Context) error {
	defer s.storageCleanupOnce.Do(func() {
		if s.stopOptionResources != nil {
			s.stopOptionResources()
		}
		if store, ok := s.tokenStore.(interface{ Close() }); ok {
			store.Close()
		}
		if s.replayValkeyClient != nil {
			s.replayValkeyClient.Close()
		}
	})
	// Stop the audience refresher before the OAuth server, so no refresh runs
	// against a torn-down server.
	if s.dexAudiences != nil {
		s.dexAudiences.stop()
	}

	// Shutdown OAuth server (handles rate limiters, storage cleanup, etc.)
	var shutdownError error
	if s.oauthServer != nil {
		if err := s.oauthServer.Shutdown(ctx); err != nil {
			shutdownError = fmt.Errorf("failed to shutdown OAuth server: %w", err)
		}
	}

	// Shutdown HTTP server if we started one
	if s.httpServer != nil {
		shutdownError = errors.Join(shutdownError, s.httpServer.Shutdown(ctx))
	}
	return shutdownError
}

// oauthServerComponents holds what createOAuthServer builds and the caller owns.
// replayValkey is non-nil only when Valkey-backed OAuth replay stores are created,
// and dexAudiences only under the Dex provider. The caller closes the first and
// stops the second.
type oauthServerComponents struct {
	server              *oauth.Server
	tokenStore          storage.TokenStore
	replayValkey        valkeygo.Client
	dexAudiences        *dexAudienceResolver
	stopOptionResources func()
}

// createOAuthServer creates an OAuth server using mcp-oauth library.
func createOAuthServer(cfg config.OAuthServerConfig, opts []oauth.ServerOption) (*oauthServerComponents, error) {
	logger := slog.Default()
	logDeprecatedPrivateIPSettings(cfg, logger)

	// mcp-oauth v1+ no longer reads a CA installed on http.DefaultTransport for
	// its permissive JWKS / OIDC-discovery clients (private-IP trusted issuers,
	// forwarded-token validation, internal-CA Dex), so build the operator's CA
	// pool once and hand it to each of those clients explicitly. nil (no
	// --extra-ca-file) keeps system-pool verification.
	var caPool *x509.CertPool
	if cfg.ExtraCAFile != "" {
		var poolErr error
		caPool, poolErr = tlsutil.LoadCAPool(cfg.ExtraCAFile)
		if poolErr != nil {
			return nil, fmt.Errorf("load extra CA file for OAuth server: %w", poolErr)
		}
	}

	redirectURL := cfg.BaseURL + "/oauth/callback"
	var provider providers.Provider
	var dexAudiences *dexAudienceResolver
	var err error

	switch cfg.Provider {
	case OAuthProviderDex:
		// Prime before the provider exists, so the first login reads a set that
		// was read at least once rather than an empty one.
		dexAudiences = newDexAudienceResolver(api.CollectRequiredAudiences, logger)
		dexAudiences.prime()

		provider, err = dex.NewProvider(newDexProviderConfig(cfg, redirectURL, caPool, dexAudiences.Resolve))
		if err != nil {
			return nil, fmt.Errorf("failed to create Dex provider: %w", err)
		}
		logger.Info("Using Dex OIDC provider", "issuer", cfg.Dex.IssuerURL)

	case OAuthProviderGoogle:
		provider, err = google.NewProvider(&google.Config{
			ClientID:     cfg.Google.ClientID,
			ClientSecret: cfg.Google.ClientSecret,
			RedirectURL:  redirectURL,
			Scopes:       googleOAuthScopes,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create Google provider: %w", err)
		}
		logger.Info("Using Google OAuth provider")

	default:
		return nil, fmt.Errorf("unsupported OAuth provider: %s (supported: %s, %s)", cfg.Provider, OAuthProviderDex, OAuthProviderGoogle)
	}

	// One instrumentation pipeline for the OAuth server and its store: the
	// store's storage.operation.total{operation,result} and
	// storage.operation.duration series are what make a store outage visible
	// beyond the token endpoint's temporarily_unavailable failures.
	inst, err := newOAuthInstrumentation()
	if err != nil {
		return nil, err
	}

	// Create storage backend based on configuration. Both memory.Store and
	// valkey.Store satisfy storage.Combined (TokenStore + ClientStore + FlowStore),
	// so a single handle is enough.
	var combinedStore storage.Combined
	var replayClient valkeygo.Client
	var stopOptionResources func()
	constructed := false
	defer func() {
		if constructed {
			return
		}
		if stopOptionResources != nil {
			stopOptionResources()
		}
		if store, ok := combinedStore.(interface{ Stop() }); ok {
			store.Stop()
		}
		if store, ok := combinedStore.(interface{ Close() }); ok {
			store.Close()
		}
		if replayClient != nil {
			replayClient.Close()
		}
		if err := inst.Shutdown(context.Background()); err != nil {
			logger.Warn("Failed to shut down OAuth instrumentation", "error", err)
		}
	}()

	switch cfg.Storage.Type {
	case storage.BackendValkey:
		if cfg.Storage.Valkey.URL == "" {
			return nil, fmt.Errorf("valkey URL is required when using valkey storage")
		}

		valkeyConfig := valkey.Config{
			Address:   cfg.Storage.Valkey.URL,
			Password:  cfg.Storage.Valkey.Password,
			DB:        cfg.Storage.Valkey.DB,
			KeyPrefix: cfg.Storage.Valkey.KeyPrefix,
			Logger:    logger,
			// The same bound as muster's own Valkey clients: a token
			// validation during a Valkey restart answers 503 with
			// Retry-After within it instead of mcp-oauth's 3 s default.
			OperationTimeout: valkeyclient.OperationTimeout,
			// Every muster release since v5.65.0 writes the family
			// revocation marker first, so an unindexed namespace can be
			// indexed while serving; an indexed one ignores the setting.
			MigrateFamilyRevocationIndex: true,
		}

		if cfg.Storage.Valkey.TLSEnabled {
			valkeyConfig.TLS = &tls.Config{
				MinVersion: tls.VersionTLS12,
			}
		}

		if valkeyConfig.KeyPrefix == "" {
			valkeyConfig.KeyPrefix = "muster:"
		}

		valkeyOpts := []valkey.Option{valkey.WithInstrumentation(inst)}
		if cfg.EncryptionKey != "" {
			keyBytes, err := security.DecodeKey(cfg.EncryptionKey)
			if err != nil {
				return nil, fmt.Errorf("failed to decode encryption key: %w", err)
			}
			encryptor, err := security.NewEncryptor(keyBytes)
			if err != nil {
				return nil, fmt.Errorf("failed to create encryptor: %w", err)
			}
			valkeyOpts = append(valkeyOpts, valkey.WithEncryptor(encryptor))
			logger.Info("Token encryption at rest enabled for Valkey storage (AES-256-GCM)")
		}

		valkeyStore, err := valkey.New(valkeyConfig, valkeyOpts...)
		if err != nil {
			return nil, fmt.Errorf("failed to create Valkey storage: %w", err)
		}

		combinedStore = valkeyStore
		logger.Info("Using Valkey storage backend", "address", cfg.Storage.Valkey.URL)

	case storage.BackendMemory, "":
		memOpts := []memory.Option{memory.WithInstrumentation(inst)}
		if cfg.EncryptionKey != "" {
			keyBytes, err := security.DecodeKey(cfg.EncryptionKey)
			if err != nil {
				return nil, fmt.Errorf("failed to decode encryption key: %w", err)
			}
			encryptor, err := security.NewEncryptor(keyBytes)
			if err != nil {
				return nil, fmt.Errorf("failed to create encryptor: %w", err)
			}
			memOpts = append(memOpts, memory.WithEncryptor(encryptor))
			logger.Info("Token encryption at rest enabled for in-memory storage (AES-256-GCM)")
		}
		combinedStore = memory.New(memOpts...)
		logger.Info("Using in-memory storage backend")

	default:
		return nil, fmt.Errorf("unsupported OAuth storage type: %s (supported: %s, %s)", cfg.Storage.Type, storage.BackendMemory, storage.BackendValkey)
	}

	lifetimes, err := parseOAuthTokenLifetimes(cfg)
	if err != nil {
		return nil, err
	}
	if cfg.SessionDuration != "" {
		logger.Info("Using custom session duration", "duration", lifetimes.refreshTokenTTL.String())
	}
	if lifetimes.providerTokenRefreshThreshold > 0 {
		logger.Info("Using custom provider token refresh threshold", "threshold", lifetimes.providerTokenRefreshThreshold.String())
	}

	serverConfig := newOAuthServerConfig(cfg, lifetimes)
	// Verify the forwarded-ID-token (TrustedAudiences) JWKS endpoint against the
	// operator's extra CA when the issuer is private-IP. nil keeps system-pool.
	serverConfig.JWKSRootCAs = caPool
	// The same pool verifies a CIMD client_id URL served under the operator's
	// CA. It replaces the system roots for that fetch, which is why
	// tlsutil.LoadCAPool starts from them: public CIMD clients keep working.
	serverConfig.ClientMetadataRootCAs = caPool

	builtOpts, stopOptionResources, err := buildOAuthServerOptions(cfg, logger, caPool, inst)
	if err != nil {
		return nil, err
	}

	// Both replay stores share one Valkey client owned by the HTTP server.
	var dpopCache oauthserver.DPoPReplayCache
	dpopCache, replayClient, err = newDPoPReplayCache(cfg.Storage)
	if err != nil {
		return nil, fmt.Errorf("failed to create DPoP replay cache: %w", err)
	}
	builtOpts = append(builtOpts, oauthserver.WithDPoPReplayCache(dpopCache))
	if replayClient != nil {
		prefix := cfg.Storage.Valkey.KeyPrefix
		if prefix == "" {
			prefix = config.DefaultValkeyKeyPrefix
		}
		builtOpts = append(builtOpts, oauthserver.WithClientAssertionReplayStore(valkey.NewClientAssertionReplayStore(replayClient, prefix+"client-assertion:")))
	}

	builtOpts = append(builtOpts, opts...)

	oauthSrv, err := oauth.NewServerWithCombined(provider, combinedStore, serverConfig, logger, builtOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create OAuth server: %w", err)
	}

	logEnabledOAuthOptions(logger)

	// Declaratively (re)seed confidential broker clients from mounted secrets so
	// that a wiped client store self-heals. Best-effort; never fails startup.
	seedBrokerClients(context.Background(), oauthSrv, cfg.TokenExchangeBroker, logger)

	// The auditor lives on the server, which needs the provider, which needs the
	// resolver, so the refresher starts last.
	if dexAudiences != nil {
		dexAudiences.start(oauthSrv.Auditor)
	}

	constructed = true
	return &oauthServerComponents{
		server:              oauthSrv,
		tokenStore:          combinedStore,
		replayValkey:        replayClient,
		dexAudiences:        dexAudiences,
		stopOptionResources: stopOptionResources,
	}, nil
}

// validateHTTPSRequirement ensures OAuth 2.1 HTTPS compliance.
// Allows HTTP only for loopback addresses (localhost, 127.0.0.1, ::1).
func validateHTTPSRequirement(baseURL string) error {
	if baseURL == "" {
		return fmt.Errorf("base URL cannot be empty")
	}

	u, err := url.Parse(baseURL)
	if err != nil {
		return fmt.Errorf("invalid base URL: %w", err)
	}

	if u.Scheme == "http" {
		host := u.Hostname()
		if host != "localhost" && host != "127.0.0.1" && host != "::1" {
			return fmt.Errorf("OAuth 2.1 requires HTTPS for production (got: %s). Use HTTPS or localhost for development", baseURL)
		}
	} else if u.Scheme != "https" {
		return fmt.Errorf("invalid URL scheme: %s. Must be http (localhost only) or https", u.Scheme)
	}

	return nil
}

// truncateEmail returns a truncated prefix of the email for logging purposes.
// Only the first logEmailPrefixLength characters are shown for privacy.
func truncateEmail(email string) string {
	if len(email) > logEmailPrefixLength {
		return email[:logEmailPrefixLength]
	}
	return email
}

// getProviderToken retrieves the upstream provider token for SSO forwarding.
//
// It looks up the token by the muster access token (bearer token from the
// Authorization header). The mcp-oauth token store maps muster access tokens
// to upstream provider tokens. This is the only lookup that returns fresh
// tokens after a refresh -- mcp-oauth's RefreshAccessToken stores the new
// upstream provider token under the new access token key but does NOT update
// the email-keyed entry that was used previously.
//
// Only muster's own (opaque) access tokens have an entry. A decodable JWT
// bearer was issued by a trusted issuer and never has one, so its miss is
// expected -- the caller goes on to injectExternalIDToken -- and is logged at
// DEBUG; a miss for muster's own token at WARN. Only a store that did not
// answer (storage.IsTransientError) for muster's own token returns an error,
// wrapping oauthserver.ErrStorageUnavailable; any other failure, and any
// failure for a JWT, returns no token and no error.
func (s *OAuthHTTPServer) getProviderToken(ctx context.Context, r *http.Request) (*oauth2.Token, error) {
	bearerToken := extractBearerToken(r)
	if bearerToken == "" {
		return nil, nil
	}
	token, err := s.tokenStore.GetToken(ctx, bearerToken)
	if err != nil {
		// Store errors can embed the key that was looked up, which here is the
		// caller's live bearer. Strip it before the message reaches the logs.
		log := logging.Warn
		if errors.Is(err, storage.ErrTokenNotFound) && isJWT(bearerToken) {
			log = logging.Debug
		}
		redacted := logging.RedactSecret(err.Error(), bearerToken)
		log("OAuth", "SSO: Failed to get provider token from store: %s", redacted)
		if !storage.IsTransientError(err) || isJWT(bearerToken) {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: %s", oauthserver.ErrStorageUnavailable, redacted)
	}
	return token, nil
}

// isJWT reports whether token is a decodable JWT, which muster never issues:
// its access tokens are opaque.
func isJWT(token string) bool {
	_, err := pkgoauth.Subject(token)
	return err == nil
}

// extractBearerToken extracts the bearer token from the Authorization header.
func extractBearerToken(r *http.Request) string {
	return stripBearerScheme(r.Header.Get("Authorization"))
}

// stripBearerScheme returns the token portion of a "Bearer <token>" header
// value, or "" when the value is empty or carries no Bearer scheme.
func stripBearerScheme(value string) string {
	if value == "" {
		return ""
	}
	const prefix = "Bearer "
	if len(value) >= len(prefix) && strings.EqualFold(value[:len(prefix)], prefix) {
		return value[len(prefix):]
	}
	return ""
}

// extractSubjectFromIDToken extracts the subject (sub) claim from a JWT ID token.
// This is used for session identity binding. Returns empty string if extraction fails.
//
// SECURITY: This function does NOT verify the JWT signature. It MUST only be called
// after the ValidateToken middleware has cryptographically verified the token.
// The middleware chain in createOAuthProtectedMux guarantees this ordering.
func extractSubjectFromIDToken(idToken string) string {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return ""
	}

	// Decode the payload (second part)
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}

	var claims struct {
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}

	return claims.Sub
}
