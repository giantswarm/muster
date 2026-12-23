package oauth

import (
	"cmp"
	"context"
	"crypto"
	"crypto/subtle"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/egress"
	"github.com/giantswarm/muster/v5/pkg/logging"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"

	"github.com/giantswarm/mcp-oauth/providers/oidc"
	"github.com/giantswarm/mcp-oauth/providers/tokencache"
)

// TokenExchanger performs RFC 8693 OAuth 2.0 Token Exchange for cross-cluster SSO.
// It enables users authenticated to muster (Cluster A) to access MCP servers on
// remote clusters (Cluster B) by exchanging their local token for a token valid
// on the remote cluster's Identity Provider.
//
// This is different from token forwarding (ForwardToken), which forwards muster's
// ID token directly. Token exchange is useful when:
//   - Remote clusters have separate Dex instances
//   - The remote Dex is configured with an OIDC connector pointing to muster's Dex
//   - You need a token issued by the remote cluster's IdP
//
// Thread-safe: Yes, the underlying TokenExchangeClient is thread-safe.
type TokenExchanger struct {
	client *oidc.TokenExchangeClient
	cache  *tokencache.Cache
	logger *slog.Logger

	// allowPrivateIP allows token endpoints on private IP addresses.
	// This is useful for internal/VPN deployments.
	allowPrivateIP bool
	// clientAssertionSigner signs the private_key_jwt client assertions of
	// ID-JAG access token requests; clientAssertionKeyID is its RFC 7638 kid.
	clientAssertionSigner crypto.Signer
	clientAssertionKeyID  string
	idJAGCIMDClientID     string
	idJAGHTTPClient       *http.Client
	idJAGMetadataClient   *pkgoauth.Client
}

// DefaultOIDCScopes is the default set of scopes requested for OIDC token exchange.
// These scopes provide identity (openid), user profile info (profile, email),
// and group membership (groups) for RBAC decisions.
const DefaultOIDCScopes = "openid profile email groups"

// TokenExchangerOptions configures the TokenExchanger.
type TokenExchangerOptions struct {
	// ClientAssertionSigner signs the ES256 client assertions of ID-JAG access
	// token requests.
	ClientAssertionSigner crypto.Signer
	// IDJAGCIMDClientID is the URL of muster's ID-JAG Client ID Metadata Document,
	// the client ID used at backends whose MCPServer names none.
	IDJAGCIMDClientID string
	// Logger for debug/info messages (nil uses default logger).
	Logger *slog.Logger

	// AllowPrivateIP allows token endpoints to resolve to private IP addresses.
	// WARNING: Reduces SSRF protection. Only enable for internal/VPN deployments.
	AllowPrivateIP bool

	// CacheMaxEntries is the maximum number of cached tokens (0 = default: 10000).
	CacheMaxEntries int

	// HTTPClient is the HTTP client to use for token exchange requests.
	// If nil, an appropriate client is created based on AllowPrivateIP setting.
	// Use this to configure custom TLS settings (e.g., for self-signed certs).
	HTTPClient *http.Client
}

// NewTokenExchangerWithOptions creates a new TokenExchanger with custom options.
func NewTokenExchangerWithOptions(opts TokenExchangerOptions) *TokenExchanger {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		if opts.AllowPrivateIP {
			httpClient = oidc.NewDefaultDialHTTPClient(oidc.DefaultHTTPTimeout, nil)
		} else {
			httpClient = oidc.NewSSRFSafeHTTPClient(oidc.DefaultHTTPTimeout, nil)
		}
	}
	if !opts.AllowPrivateIP {
		routed := *httpClient
		routed.Transport = &trustedOriginTransport{platform: egress.Platform, guarded: cmp.Or(httpClient.Transport, http.DefaultTransport)}
		httpClient = &routed
	}

	client := oidc.NewTokenExchangeClientWithOptions(oidc.TokenExchangeClientOptions{
		Logger:         logger,
		AllowPrivateIP: opts.AllowPrivateIP,
		HTTPClient:     httpClient,
	})

	maxEntries := opts.CacheMaxEntries
	if maxEntries <= 0 {
		maxEntries = tokencache.DefaultMaxEntries
	}
	cache := tokencache.NewWithMaxEntries(maxEntries)

	if opts.AllowPrivateIP {
		logging.Warn("TokenExchange", "Token exchanger created with AllowPrivateIP=true, SSRF protection is reduced")
	}

	return &TokenExchanger{
		client:                client,
		cache:                 cache,
		logger:                logger,
		allowPrivateIP:        opts.AllowPrivateIP,
		clientAssertionSigner: opts.ClientAssertionSigner,
		clientAssertionKeyID:  clientAssertionKeyID(opts.ClientAssertionSigner),
		idJAGCIMDClientID:     opts.IDJAGCIMDClientID,
		idJAGHTTPClient:       httpClient,
		idJAGMetadataClient:   pkgoauth.NewClient(pkgoauth.WithHTTPClient(httpClient)),
	}
}

// ExchangeRequest contains the parameters for a token exchange operation.
type ExchangeRequest struct {
	// ForceRefresh bypasses the ID-JAG access-token cache for renewal or a backend refusal.
	ForceRefresh bool
	// Config is the token exchange configuration for the target cluster.
	// Uses the API type directly to avoid duplication (DRY principle).
	Config *api.TokenExchangeConfig

	// SubjectToken is the local token to exchange (ID token or access token).
	SubjectToken string

	// SubjectTokenType specifies whether SubjectToken is an ID token or access token.
	// Use oidc.TokenTypeIDToken or oidc.TokenTypeAccessToken.
	// Defaults to TokenTypeIDToken if not specified.
	SubjectTokenType string

	// UserID is extracted from the validated subject token's "sub" claim.
	// CRITICAL: This must come from validated JWT claims, not user input.
	// Used for cache key generation.
	UserID string
}

// ExchangeResult contains the result of a successful token exchange.
type ExchangeResult struct {
	// AccessToken is the exchanged token valid on the remote cluster.
	AccessToken string

	// IssuedTokenType is the type of the issued token.
	IssuedTokenType string

	// Scope is the effective scope granted by the downstream issuer.
	Scope string

	// ExpiresAt is the exchanged token's expiry. Derived from the token
	// endpoint's expires_in (or, failing that, the token's exp claim).
	// Zero when neither is available.
	ExpiresAt time.Time

	// FromCache indicates whether the token was served from cache.
	FromCache bool
}

// validateExchangeRequest validates the exchange request and returns an error if invalid.
func validateExchangeRequest(req *ExchangeRequest) error {
	if req == nil {
		return fmt.Errorf("exchange request is nil")
	}
	if req.Config == nil {
		return fmt.Errorf("token exchange config is nil")
	}
	if !req.Config.Enabled {
		return fmt.Errorf("token exchange is not enabled")
	}
	if req.SubjectToken == "" {
		return fmt.Errorf("subject token is required")
	}
	if req.Config.IDJAG != nil {
		return validateIDJAGRequest(req)
	}
	if req.Config.DexTokenEndpoint == "" {
		return fmt.Errorf("dex token endpoint is required")
	}
	// Security: Enforce HTTPS for token endpoints
	// This prevents token leakage over insecure connections and MITM attacks.
	// Note: The underlying mcp-oauth library also enforces HTTPS, so this is
	// a defense-in-depth check that provides a clearer error message.
	if !strings.HasPrefix(req.Config.DexTokenEndpoint, "https://") {
		return fmt.Errorf("dex token endpoint must use HTTPS (got: %s)", req.Config.DexTokenEndpoint)
	}
	// Security: Enforce HTTPS for expectedIssuer when explicitly set.
	// This is defense-in-depth: the CRD has schema validation, but we also
	// validate in code to protect against bypasses (direct API, config files,
	// older CRD versions without validation).
	if req.Config.ExpectedIssuer != "" && !strings.HasPrefix(req.Config.ExpectedIssuer, "https://") {
		return fmt.Errorf("expected issuer must use HTTPS (got: %s)", req.Config.ExpectedIssuer)
	}
	if req.Config.Delegation == nil && req.Config.ConnectorID == "" {
		return fmt.Errorf("connector ID is required: only a delegated caller's exchange sends none")
	}
	if req.Config.Delegation != nil && req.Config.Delegation.ActorToken == "" {
		return fmt.Errorf("actor token is required for a delegated exchange")
	}
	if req.UserID == "" {
		return fmt.Errorf("user ID is required for cache key generation")
	}
	return nil
}

// Exchange obtains and caches a downstream token for the validated request.
func (e *TokenExchanger) Exchange(ctx context.Context, req *ExchangeRequest) (*ExchangeResult, error) {
	if err := validateExchangeRequest(req); err != nil {
		return nil, err
	}
	if req.Config.IDJAG != nil {
		return e.exchangeIDJAG(ctx, req)
	}

	tokenType, scopes := getExchangeDefaults(req)
	if req.Config.Delegation != nil {
		scopes = withoutCrossClientScopes(scopes)
	}

	// Check cache first
	cacheKey := tokenExchangeCacheKey(req)
	if cached := e.cache.Get(cacheKey); cached != nil {
		logging.Debug("TokenExchange", "Cache hit for user=%s endpoint=%s",
			logging.TruncateIdentifier(req.UserID), req.Config.DexTokenEndpoint)
		return &ExchangeResult{
			AccessToken:     cached.AccessToken,
			IssuedTokenType: cached.IssuedTokenType,
			Scope:           scopes,
			ExpiresAt:       cached.ExpiresAt,
			FromCache:       true,
		}, nil
	}

	// Perform the exchange
	logging.Debug("TokenExchange", "Exchanging token for user=%s endpoint=%s connector=%s",
		logging.TruncateIdentifier(req.UserID), req.Config.DexTokenEndpoint, req.Config.ConnectorID)

	// Build the token exchange request with client credentials if available.
	//
	// Request an ID token (not an access token). The exchanged token is forwarded
	// as the bearer to the downstream MCP server, where it must serve as the
	// user's OIDC identity:
	//   - mcp-kubernetes (strict --downstream-oauth) uses it as the Kubernetes
	//     OIDC ID token to mint a per-user client against the remote apiserver.
	//   - mcp-oauth only treats a forwarded bearer as an SSO identity when it is
	//     a JWT whose aud is in the server's TrustedAudiences (the audience scopes
	//     appended from RequiredAudiences land in the id_token's aud claim).
	// Dex's default access token is opaque, so requesting access_token yields a
	// token that downstream servers can validate via /userinfo but cannot use for
	// OIDC — mcp-kubernetes then denies with "authentication required". Requesting
	// an id_token mirrors the token-forwarding path, which forwards the user's
	// ID token directly.
	exchangeReq := oidc.TokenExchangeRequest{
		TokenEndpoint:      req.Config.DexTokenEndpoint,
		SubjectToken:       req.SubjectToken,
		SubjectTokenType:   tokenType,
		ConnectorID:        req.Config.ConnectorID,
		Scope:              scopes,
		RequestedTokenType: oidc.TokenTypeIDToken,
		ClientID:           req.Config.ClientID,
		ClientSecret:       req.Config.ClientSecret,
	}
	if d := req.Config.Delegation; d != nil {
		exchangeReq.SubjectTokenType = oidc.TokenTypeAccessToken
		exchangeReq.ConnectorID = ""
		exchangeReq.ActorToken = d.ActorToken
		exchangeReq.ActorTokenType = oidc.TokenTypeJWT
		exchangeReq.Audience = d.Audience
	}

	// Log whether client credentials are being used (without revealing them)
	if req.Config.ClientID != "" {
		logging.Debug("TokenExchange", "Using client credentials for token exchange (client_id=%s)",
			req.Config.ClientID)
	}

	resp, err := e.client.Exchange(ctx, exchangeReq)
	if err != nil {
		logging.Warn("TokenExchange", "Token exchange failed for user=%s endpoint=%s: %v",
			logging.TruncateIdentifier(req.UserID), req.Config.DexTokenEndpoint, err)
		return nil, fmt.Errorf("token endpoint %s: %w", req.Config.DexTokenEndpoint, err)
	}

	// Validate the issuer claim of the exchanged token (defense-in-depth for proxied access)
	expectedIssuer := GetExpectedIssuer(req.Config)
	if expectedIssuer != "" {
		if err := validateTokenIssuer(resp.AccessToken, expectedIssuer); err != nil {
			logging.Warn("TokenExchange", "Issuer validation failed for user=%s endpoint=%s: %v",
				logging.TruncateIdentifier(req.UserID), req.Config.DexTokenEndpoint, err)
			return nil, fmt.Errorf("issuer validation failed: %w", err)
		}
		logging.Debug("TokenExchange", "Issuer validation passed for user=%s (expected=%s)",
			logging.TruncateIdentifier(req.UserID), expectedIssuer)
	}

	grantedScope := resp.Scope
	if grantedScope == "" {
		grantedScope = exchangeReq.Scope
	}
	// Cache hits infer scope from the request, so only unchanged grants are cached.
	if resp.ExpiresIn > 0 && grantedScope == exchangeReq.Scope {
		e.cache.Set(cacheKey, resp.AccessToken, resp.IssuedTokenType, resp.ExpiresIn)
		logging.Debug("TokenExchange", "Cached exchanged token for user=%s (expires in %ds)",
			logging.TruncateIdentifier(req.UserID), resp.ExpiresIn)
	}

	logging.Info("TokenExchange", "Successfully exchanged token for user=%s endpoint=%s",
		logging.TruncateIdentifier(req.UserID), req.Config.DexTokenEndpoint)

	var expiresAt time.Time
	if resp.ExpiresIn > 0 {
		expiresAt = time.Now().Add(time.Duration(resp.ExpiresIn) * time.Second)
	} else if exp, err := pkgoauth.Expiry(resp.AccessToken); err == nil {
		expiresAt = exp
	}

	return &ExchangeResult{
		AccessToken:     resp.AccessToken,
		IssuedTokenType: resp.IssuedTokenType,
		Scope:           grantedScope,
		ExpiresAt:       expiresAt,
		FromCache:       false,
	}, nil
}

// GetExpectedIssuer returns the expected issuer URL for token validation.
// If ExpectedIssuer is explicitly set in the config, it is used directly.
// Otherwise, the issuer is derived from DexTokenEndpoint (backward compatible).
//
// This separation is important for proxied access scenarios:
//   - DexTokenEndpoint may go through a proxy (e.g., https://dex-cluster.proxy.example.com/token)
//   - ExpectedIssuer is the actual Dex issuer (e.g., https://dex.cluster-b.example.com)
func GetExpectedIssuer(config *api.TokenExchangeConfig) string {
	if config == nil {
		return ""
	}
	// Use explicit ExpectedIssuer if set
	if config.ExpectedIssuer != "" {
		return config.ExpectedIssuer
	}
	// Fall back to deriving from DexTokenEndpoint (backward compatible)
	return deriveIssuerFromTokenEndpoint(config.DexTokenEndpoint)
}

// deriveIssuerFromTokenEndpoint derives an issuer URL from a token endpoint URL.
// This is used for backward compatibility when ExpectedIssuer is not set.
// It strips the /token suffix and any trailing slashes.
//
// Examples:
//   - https://dex.example.com/token -> https://dex.example.com
//   - https://dex.example.com/dex/token -> https://dex.example.com/dex
func deriveIssuerFromTokenEndpoint(tokenEndpoint string) string {
	if tokenEndpoint == "" {
		return ""
	}
	// Parse the URL to handle it correctly
	u, err := url.Parse(tokenEndpoint)
	if err != nil {
		// If parsing fails, fall back to simple string manipulation
		issuer := strings.TrimSuffix(tokenEndpoint, "/token")
		issuer = strings.TrimSuffix(issuer, "/")
		return issuer
	}
	// Remove /token suffix from path
	u.Path = strings.TrimSuffix(u.Path, "/token")
	u.Path = strings.TrimSuffix(u.Path, "/")
	return u.String()
}

// validateTokenIssuer validates that the exchanged token has the expected issuer claim.
// This is important for security when access goes through a proxy, to ensure the token
// was actually issued by the expected Dex instance.
//
// Args:
//   - token: The JWT token to validate
//   - expectedIssuer: The expected issuer URL
//
// Returns nil if validation passes, or an error describing the mismatch.
// If the token is not a JWT (e.g., opaque token), validation is skipped.
func validateTokenIssuer(token, expectedIssuer string) error {
	if token == "" {
		return fmt.Errorf("token is empty")
	}
	if expectedIssuer == "" {
		// No expected issuer configured, skip validation
		return nil
	}

	// Check if the token looks like a JWT (has 3 dot-separated parts)
	// If not, skip issuer validation as it's an opaque token
	if !isJWTToken(token) {
		logging.Debug("TokenExchange", "Token is not a JWT, skipping issuer validation")
		return nil
	}

	actualIssuer, err := pkgoauth.Issuer(token)
	if err != nil || actualIssuer == "" {
		logging.Debug("TokenExchange", "Could not extract issuer from token (err=%v), skipping validation", err)
		return nil
	}

	// Normalize both URLs for comparison (remove trailing slashes)
	normalizedExpected := strings.TrimSuffix(expectedIssuer, "/")
	normalizedActual := strings.TrimSuffix(actualIssuer, "/")

	// Use constant-time comparison to prevent timing attacks.
	// While timing attacks on issuer validation are unlikely to be practical,
	// this provides consistency with other security-sensitive comparisons
	// in the codebase (e.g., audience matching in mcp-oauth).
	if subtle.ConstantTimeCompare([]byte(normalizedActual), []byte(normalizedExpected)) != 1 {
		// Provide actionable guidance in the error message
		return fmt.Errorf("token issuer mismatch: expected %q, got %q. "+
			"Hint: If accessing Dex via a proxy, set 'expectedIssuer' to the actual Dex issuer URL (%q)",
			normalizedExpected, normalizedActual, normalizedActual)
	}

	return nil
}

// isJWTToken checks if a token appears to be a JWT (has 3 dot-separated parts).
// This is a quick heuristic check, not a full JWT validation.
func isJWTToken(token string) bool {
	parts := strings.Split(token, ".")
	return len(parts) == 3
}

// clientAssertionKeyID is the kid of signer's client assertions, or empty
// without a usable signer.
func clientAssertionKeyID(signer crypto.Signer) string {
	if signer == nil {
		return ""
	}
	public, err := oidc.ClientAssertionPublicJWK(signer)
	if err != nil {
		return ""
	}
	return public.KeyID
}

// clientAssertionKey returns the signer and kid of muster's client assertions.
func (e *TokenExchanger) clientAssertionKey() (crypto.Signer, string, error) {
	if e.clientAssertionSigner == nil || e.clientAssertionKeyID == "" {
		return nil, "", fmt.Errorf("ID-JAG requires oauth.server.encryptionKey, from which muster derives its client assertion signing key")
	}
	return e.clientAssertionSigner, e.clientAssertionKeyID, nil
}
