package oauth

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

// DefaultExpiryMargin is the default margin when checking token expiry.
// This accounts for clock skew and network latency.
const DefaultExpiryMargin = 30 * time.Second

// DefaultTokenStorageDir is the default directory for storing OAuth tokens,
// relative to the user's home directory. This follows XDG conventions.
// This constant is shared across all OAuth implementations for consistency.
const DefaultTokenStorageDir = ".config/muster/tokens" //nolint:gosec

// DefaultTokenDir returns the absolute path to the default token storage
// directory (~/.config/muster/tokens). It does not create the directory;
// callers that need it to exist should call os.MkdirAll themselves.
func DefaultTokenDir() (string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get home directory: %w", err)
	}
	return filepath.Join(homeDir, DefaultTokenStorageDir), nil
}

// DefaultSessionDuration is the expected maximum session duration before
// re-authentication is required. This should match the server-side
// RefreshTokenTTL and is used by the CLI to estimate session expiry from
// the stored token's CreatedAt timestamp.
// Aligned with Dex's absoluteLifetime (720h = 30 days).
const DefaultSessionDuration = 30 * 24 * time.Hour

// Well-known URI suffixes for OAuth/OIDC metadata discovery.
const (
	// WellKnownAuthorizationServer is the RFC 8414 §3 path suffix for
	// OAuth 2.0 Authorization Server Metadata.
	WellKnownAuthorizationServer = "/.well-known/oauth-authorization-server"
	// WellKnownOpenIDConfiguration is the OpenID Connect Discovery 1.0 §4
	// path suffix for OpenID provider metadata.
	WellKnownOpenIDConfiguration = "/.well-known/openid-configuration"
	// WellKnownProtectedResource is the RFC 9728 path suffix for OAuth 2.0
	// Protected Resource Metadata.
	WellKnownProtectedResource = "/.well-known/oauth-protected-resource"
)

// NormalizeServerURL normalizes a server URL by stripping transport-specific
// path suffixes (/mcp, /sse) and trailing slashes to get the base server URL.
// This ensures consistent token storage and OAuth metadata discovery regardless
// of which endpoint path is used when connecting.
//
// This function is shared across all OAuth implementations for consistency.
func NormalizeServerURL(serverURL string) string {
	serverURL = strings.TrimSuffix(serverURL, "/")
	serverURL = strings.TrimSuffix(serverURL, "/mcp")
	serverURL = strings.TrimSuffix(serverURL, "/sse")
	return serverURL
}

// Token represents an OAuth access token with associated metadata.
type Token struct {
	// AccessToken is the bearer token used for authorization.
	AccessToken string `json:"access_token"`

	// TokenType is typically "Bearer".
	TokenType string `json:"token_type,omitempty"`

	// RefreshToken is used to obtain new access tokens (optional).
	RefreshToken string `json:"refresh_token,omitempty"`

	// ExpiresIn is the token lifetime in seconds (from token response).
	ExpiresIn int `json:"expires_in,omitempty"`

	// ExpiresAt is the calculated expiration timestamp.
	ExpiresAt time.Time `json:"expires_at,omitempty"`

	// Scope is the granted scope(s), space-separated.
	Scope string `json:"scope,omitempty"`

	// Issuer is the token issuer (Identity Provider URL).
	Issuer string `json:"issuer,omitempty"`

	// IDToken is the OIDC ID token (if available).
	IDToken string `json:"id_token,omitempty"`

	// Resource is the RFC 8707 resource the token was requested for: the
	// MCP server it is bound to. Empty when none was sent or for a token
	// stored before muster recorded it.
	Resource string `json:"resource,omitempty"`
}

// IsExpired checks if the token has expired.
// Returns true if the token is expired or will expire within the given margin.
func (t *Token) IsExpired() bool {
	return t.IsExpiredWithMargin(DefaultExpiryMargin)
}

// IsExpiredWithMargin checks if the token has expired or will expire within the margin.
func (t *Token) IsExpiredWithMargin(margin time.Duration) bool {
	if t.ExpiresAt.IsZero() {
		return false // Tokens without expiration don't expire
	}
	return time.Now().Add(margin).After(t.ExpiresAt)
}

// SetExpiresAtFromExpiresIn calculates and sets ExpiresAt from ExpiresIn.
func (t *Token) SetExpiresAtFromExpiresIn() {
	if t.ExpiresIn > 0 && t.ExpiresAt.IsZero() {
		t.ExpiresAt = time.Now().Add(time.Duration(t.ExpiresIn) * time.Second)
	}
}

// setExpiryFromJWTAccessToken sets the lifetime of a token response without
// expires_in from its access token's exp claim, when the access token is a
// JWT (OpenAI's ChatGPT sign-in answers so). Without it the token would
// count as never expiring and never be refreshed.
func (t *Token) setExpiryFromJWTAccessToken() {
	if t.ExpiresIn > 0 || !t.ExpiresAt.IsZero() || t.AccessToken == "" {
		return
	}
	exp, err := Expiry(t.AccessToken)
	if err != nil {
		return
	}
	if lifetime := time.Until(exp); lifetime > 0 {
		t.ExpiresIn = int(lifetime / time.Second)
	}
	t.ExpiresAt = exp
}

// Scopes returns the scope as a slice of individual scopes.
func (t *Token) Scopes() []string {
	if t.Scope == "" {
		return nil
	}
	return strings.Fields(t.Scope)
}

// ToOAuth2Token converts the Token to an oauth2.Token for compatibility with golang.org/x/oauth2.
func (t *Token) ToOAuth2Token() *oauth2.Token {
	token := &oauth2.Token{
		AccessToken:  t.AccessToken,
		TokenType:    t.TokenType,
		RefreshToken: t.RefreshToken,
		Expiry:       t.ExpiresAt,
	}

	// Add ID token to extra data if available
	if t.IDToken != "" {
		token = token.WithExtra(map[string]interface{}{
			"id_token": t.IDToken,
		})
	}

	return token
}

// Metadata represents OAuth 2.0 Authorization Server Metadata as defined in RFC 8414.
type Metadata struct {
	// Issuer is the authorization server's issuer identifier.
	Issuer string `json:"issuer"`

	// AuthorizationEndpoint is the URL of the authorization endpoint.
	AuthorizationEndpoint string `json:"authorization_endpoint"`

	// TokenEndpoint is the URL of the token endpoint.
	TokenEndpoint string `json:"token_endpoint"`

	// UserinfoEndpoint is the URL of the userinfo endpoint (OIDC).
	UserinfoEndpoint string `json:"userinfo_endpoint,omitempty"`

	// JwksURI is the URL of the JSON Web Key Set.
	JwksURI string `json:"jwks_uri,omitempty"`

	// RegistrationEndpoint is the URL for dynamic client registration.
	RegistrationEndpoint string `json:"registration_endpoint,omitempty"`

	// RevocationEndpoint is the URL of the RFC 7009 token revocation endpoint.
	RevocationEndpoint string `json:"revocation_endpoint,omitempty"`

	// ScopesSupported lists the OAuth 2.0 scope values supported.
	ScopesSupported []string `json:"scopes_supported,omitempty"`

	// ResponseTypesSupported lists the response_type values supported.
	ResponseTypesSupported []string `json:"response_types_supported,omitempty"`

	// GrantTypesSupported lists the grant types supported.
	GrantTypesSupported []string `json:"grant_types_supported,omitempty"`

	// TokenEndpointAuthMethodsSupported lists the client authentication methods.
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported,omitempty"`

	// CodeChallengeMethodsSupported lists the PKCE code challenge methods.
	CodeChallengeMethodsSupported []string `json:"code_challenge_methods_supported,omitempty"`

	// AuthorizationResponseIssParameterSupported reports whether the
	// authorization server sends the RFC 9207 `iss` parameter on
	// authorization responses. When true, a response without `iss` must be
	// rejected.
	AuthorizationResponseIssParameterSupported bool `json:"authorization_response_iss_parameter_supported,omitempty"`
	// ClientIDMetadataDocumentSupported reports whether the authorization
	// server resolves Client ID Metadata Document URLs as client_id values
	// (MCP authorization / SEP-991). When absent or false, the AS may treat a
	// CIMD URL as an unknown literal client identifier and reject the flow.
	ClientIDMetadataDocumentSupported bool `json:"client_id_metadata_document_supported,omitempty"`
	// AuthorizationGrantProfilesSupported lists the authorization grant
	// profiles the server accepts (draft-ietf-oauth-identity-assertion-authz-grant
	// section 7.2).
	AuthorizationGrantProfilesSupported []string `json:"authorization_grant_profiles_supported,omitempty"`
}

// GrantProfileIDJAG is the authorization grant profile of an authorization
// server that redeems Identity Assertion JWT Authorization Grants.
const GrantProfileIDJAG = "urn:ietf:params:oauth:grant-profile:id-jag"

// SupportsIDJAG reports whether the authorization server advertises the ID-JAG
// authorization grant profile.
func (m *Metadata) SupportsIDJAG() bool {
	return slices.Contains(m.AuthorizationGrantProfilesSupported, GrantProfileIDJAG)
}

// SupportsS256PKCE reports whether the AS metadata advertises S256 PKCE.
//
// MCP 2025-11-25 §"Authorization Code Protection" mandates clients refuse to
// proceed if `code_challenge_methods_supported` is absent — overriding the
// OAuth 2.1 default-true convention. An empty / missing list returns false.
func (m *Metadata) SupportsS256PKCE() bool {
	return slices.Contains(m.CodeChallengeMethodsSupported, "S256")
}

// AuthChallenge represents parsed information from a WWW-Authenticate header.
// This contains the OAuth server metadata needed to initiate the auth flow.
type AuthChallenge struct {
	// Scheme is the authentication scheme (typically "Bearer" for OAuth 2.0).
	Scheme string

	// Realm is the protection realm (often the authorization server name or URL).
	Realm string

	// Issuer is the OAuth/OIDC issuer URL.
	// This may be derived from the Realm if it's a URL.
	Issuer string

	// ResourceMetadataURL is the URL to the protected resource metadata.
	// This follows RFC 9728 for OAuth 2.0 Protected Resource Metadata.
	ResourceMetadataURL string

	// Scope is the space-separated list of required OAuth scopes.
	Scope string

	// Error is the error code from the WWW-Authenticate header (if any).
	Error string

	// ErrorDescription is a human-readable error description (if any).
	ErrorDescription string
}

// IsOAuthChallenge returns true if this represents an OAuth authentication challenge.
func (c *AuthChallenge) IsOAuthChallenge() bool {
	if c == nil {
		return false
	}
	// Must be Bearer scheme
	if !strings.EqualFold(c.Scheme, "Bearer") {
		return false
	}
	// Should have a realm (issuer) or resource_metadata URL
	return c.Realm != "" || c.ResourceMetadataURL != "" || c.Issuer != ""
}

// GetIssuer returns the OAuth issuer URL.
// It prefers the explicit Issuer field, falls back to Realm if it's a URL.
func (c *AuthChallenge) GetIssuer() string {
	if c == nil {
		return ""
	}
	if c.Issuer != "" {
		return c.Issuer
	}
	// The realm is often the issuer URL
	if strings.HasPrefix(c.Realm, "http://") || strings.HasPrefix(c.Realm, "https://") {
		return c.Realm
	}
	return ""
}

// PKCEChallenge represents a PKCE (Proof Key for Code Exchange) challenge.
// PKCE is required for OAuth 2.1 public clients to prevent authorization code interception.
type PKCEChallenge struct {
	// CodeVerifier is the cryptographically random string (32-96 bytes, base64url-encoded).
	// This is kept secret and never transmitted to the authorization server.
	CodeVerifier string

	// CodeChallenge is the SHA256 hash of the verifier (base64url-encoded).
	// This is sent in the authorization request.
	CodeChallenge string

	// CodeChallengeMethod is always "S256" for security (plain is not allowed in OAuth 2.1).
	CodeChallengeMethod string
}

// ClientMetadata represents OAuth 2.0 Client Metadata as defined in RFC 7591.
// Used for Client ID Metadata Documents (CIMD) in MCP OAuth and as the request
// body for Dynamic Client Registration. ClientID is omitted on DCR requests
// (RFC 7591 forbids it there); the AS assigns it in the response.
type ClientMetadata struct {
	ClientID                string   `json:"client_id,omitempty"`
	ClientName              string   `json:"client_name,omitempty"`
	ClientURI               string   `json:"client_uri,omitempty"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types,omitempty"`
	ResponseTypes           []string `json:"response_types,omitempty"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method,omitempty"`
	Scope                   string   `json:"scope,omitempty"`
	LogoURI                 string   `json:"logo_uri,omitempty"`
	PolicyURI               string   `json:"policy_uri,omitempty"`
	TermsOfServiceURI       string   `json:"tos_uri,omitempty"`
	SoftwareID              string   `json:"software_id,omitempty"`
	SoftwareVersion         string   `json:"software_version,omitempty"`

	// ApplicationType is the OIDC DCR client type hint ("web" or "native").
	// MCP (SEP-837) requires clients to send it on DCR requests to OIDC-aware
	// servers; muster's server-side proxy is a remote browser-based client,
	// so it sends "web". Non-OIDC servers ignore the field.
	ApplicationType string `json:"application_type,omitempty"`
}

// ClientRegistrationResponse is the RFC 7591 §3.2.1 client information
// response returned by an authorization server's registration endpoint.
type ClientRegistrationResponse struct {
	ClientID              string `json:"client_id"`
	ClientSecret          string `json:"client_secret,omitempty"`
	ClientIDIssuedAt      int64  `json:"client_id_issued_at,omitempty"`
	ClientSecretExpiresAt int64  `json:"client_secret_expires_at,omitempty"`

	// RegistrationAccessToken and RegistrationClientURI enable RFC 7592
	// management of the registration. Stored for completeness; muster does
	// not manage registrations after creation.
	RegistrationAccessToken string `json:"registration_access_token,omitempty"`
	RegistrationClientURI   string `json:"registration_client_uri,omitempty"`
}

// ClientCredentials are issuer-bound OAuth client credentials obtained via
// Dynamic Client Registration. Per SEP-2352 ("Authorization Server Binding"),
// DCR-issued credentials MUST be keyed by the issuer they were registered
// with and MUST NOT be reused against a different authorization server.
type ClientCredentials struct {
	// Issuer is the authorization server these credentials were issued by.
	Issuer string `json:"issuer"`

	// ClientID is the registered client identifier.
	ClientID string `json:"client_id"`

	// ClientSecret is set only when the AS issued one; muster requests
	// token_endpoint_auth_method "none" but must honor what it gets.
	ClientSecret string `json:"client_secret,omitempty"`

	// ClientSecretExpiresAt is when the secret expires (RFC 7591); zero
	// means no expiry.
	ClientSecretExpiresAt time.Time `json:"client_secret_expires_at,omitempty"`

	// RegistrationAccessToken and RegistrationClientURI enable RFC 7592
	// management of the registration (unused today, kept for completeness).
	RegistrationAccessToken string `json:"registration_access_token,omitempty"`
	RegistrationClientURI   string `json:"registration_client_uri,omitempty"`

	// CreatedAt is when muster performed the registration.
	CreatedAt time.Time `json:"created_at,omitempty"`
}

// IsExpired reports whether the credentials carry an expired client secret.
// Credentials without a secret (public clients) never expire.
func (c *ClientCredentials) IsExpired() bool {
	if c.ClientSecret == "" || c.ClientSecretExpiresAt.IsZero() {
		return false
	}
	return time.Now().After(c.ClientSecretExpiresAt)
}

// SessionServerStatus represents the per-user session authentication status
// of an MCP server. This is distinct from api.ServiceState which tracks
// global server lifecycle state.
type SessionServerStatus string

// Session server status constants for use in ServerAuthStatus.Status field.
// These are the primary status values visible to users and AI assistants.
const (
	// SessionServerStatusConnected indicates the server is connected and operational.
	// Tools from this server are available for use.
	SessionServerStatusConnected SessionServerStatus = "connected"

	// SessionServerStatusAuthRequired indicates the server requires OAuth authentication.
	// This is an important status that requires user action: run 'muster auth login --server <name>'.
	// The server is reachable but needs authentication before tools become available.
	//
	// This status is more informative than a generic "Disconnected" because it tells
	// users exactly what action is needed to restore connectivity.
	SessionServerStatusAuthRequired SessionServerStatus = "auth_required"

	// SessionServerStatusDisconnected indicates the server is disconnected.
	// The connection was previously established but is no longer active.
	SessionServerStatusDisconnected SessionServerStatus = "disconnected"

	// SessionServerStatusError indicates the server encountered an error.
	// Check the error field for details about what went wrong.
	SessionServerStatusError SessionServerStatus = "error"

	// SessionServerStatusUnreachable indicates the server endpoint cannot be reached.
	// This is distinct from auth_required - unreachable means network/connectivity failure,
	// not an authentication issue. Users should not be prompted to authenticate
	// for unreachable servers.
	SessionServerStatusUnreachable SessionServerStatus = "unreachable"

	// SessionServerStatusFailed indicates a session-level failure (e.g., connection dropped,
	// unexpected error during communication). This is distinct from infrastructure
	// failures (tracked in MCPServer Phase) and auth failures (tracked in AuthStatus).
	SessionServerStatusFailed SessionServerStatus = "failed"

	// SessionServerStatusSSOPending indicates that SSO authentication is in progress for this
	// server. The server is SSO-enabled and muster is currently establishing the
	// connection via token forwarding or token exchange. This is a transient state
	// that will resolve to "connected" (on success) or "auth_required" with
	// sso_attempt_failed=true (on failure).
	//
	// Clients should NOT call core_auth_login for servers in this state -- they
	// should wait for the SSO process to complete.
	SessionServerStatusSSOPending SessionServerStatus = "sso_pending"

	// SessionServerStatusReauthRequired indicates the user's session has a broken
	// upstream token refresh chain (e.g., Dex -> GitHub returned 401). The ID token
	// has expired or is no longer available, so SSO connections cannot be maintained.
	// The user must re-authenticate via 'muster auth login' to restore SSO access.
	// This is distinct from auth_required (initial auth needed) -- reauth_required
	// means a previously working session has degraded.
	SessionServerStatusReauthRequired SessionServerStatus = "reauth_required"

	// SessionServerStatusPending indicates that a provider App's device-code
	// sign-in is outstanding: the person was given a code to enter at the
	// provider and muster waits for it. It resolves to "connected" once the
	// code is entered, or to "auth_required" with the failure when the code
	// expires or the provider refuses the sign-in.
	SessionServerStatusPending SessionServerStatus = "pending"
)

// Display constants for user-facing output.
// These are formatted strings suitable for CLI prompts and status displays.
const (
	// DisplayAuthRequired is the formatted string shown in CLI prompts when servers require authentication.
	// This is displayed prominently in uppercase because it requires user action (running 'auth login').
	// Example prompt: "muster staging [AUTH REQUIRED] > "
	DisplayAuthRequired = "[AUTH REQUIRED]"
)

// ServerAuthKind says how a person comes to use an MCP server.
type ServerAuthKind string

// Server auth kinds for ServerAuthStatus.Kind.
const (
	// ServerAuthKindGrant is a server reached with a grant of the person's
	// own, obtained through core_auth_login.
	ServerAuthKindGrant ServerAuthKind = "grant"
	// ServerAuthKindSSO is a server reached with the person's muster sign-in
	// (token forwarding or RFC 8693 token exchange); it needs no grant.
	ServerAuthKindSSO ServerAuthKind = "sso"
	// ServerAuthKindNone is a server reached without the person's credential.
	ServerAuthKindNone ServerAuthKind = "none"
)

// AuthStatusResponse is the structured response from the auth://status MCP resource.
// It provides the AI with complete information about which servers need authentication.
// This type is shared between the aggregator (producer) and agent (consumer).
type AuthStatusResponse struct {
	Servers []ServerAuthStatus `json:"servers"`

	// Notice says why the session sees no MCP server at all and that the
	// person must sign in again, when muster lists servers as the caller and
	// the Kubernetes API does not accept the session's token.
	Notice string `json:"notice,omitempty"`

	// ProviderApps is the person's grant of each provider App muster keeps
	// apart from MCPServers (core_auth_login app=<name>).
	ProviderApps []ProviderAppAuthStatus `json:"providerApps,omitempty"`
}

// ProviderAppAuthStatus is whether the person granted one provider App.
type ProviderAppAuthStatus struct {
	// Name is the provider instance the App belongs to.
	Name string `json:"name"`
	// Status is SessionServerStatusConnected when the person holds the grant,
	// SessionServerStatusPending while a device-code sign-in waits for its
	// code, SessionServerStatusAuthRequired otherwise.
	Status SessionServerStatus `json:"status"`
	// AuthTool is the tool that starts the grant, for an App awaiting it.
	AuthTool string `json:"auth_tool,omitempty"`
	// AuthURL is the sign-in link, issued only on request (auth_urls).
	AuthURL string `json:"auth_url,omitempty"`
	// Error says why no sign-in link could be issued.
	Error string `json:"error,omitempty"`
	// UserCode is the code a pending device-code sign-in waits for, to be
	// entered at VerificationURL before CodeExpiresAt. Show it to the person
	// only.
	UserCode        string     `json:"user_code,omitempty"`
	VerificationURL string     `json:"verification_url,omitempty"`
	CodeExpiresAt   *time.Time `json:"code_expires_at,omitempty"`
	// LastFailure says why the person's last device-code sign-in ended
	// without a grant (the code expired, the provider refused it); cleared by
	// the next sign-in.
	LastFailure string `json:"last_failure,omitempty"`
}

// ServerAuthStatus represents the authentication status of a single MCP server.
// The Issuer field enables SSO detection - servers with the same issuer can share auth.
//
// SSO in muster has two mechanisms:
//   - Token Forwarding: When TokenForwardingEnabled is true, muster forwards its own
//     ID token to the downstream server (requires forwardToken: true in MCPServer config).
//   - Token Exchange: When TokenExchangeEnabled is true, muster exchanges its token
//     for one valid on the remote cluster's IdP (for cross-cluster SSO).
type ServerAuthStatus struct {
	Name   string              `json:"name"`
	Status SessionServerStatus `json:"status"` // "connected", "auth_required", "reauth_required", "sso_pending", "disconnected", "error"

	// AuthURL is the sign-in link that starts the person's grant, set only by
	// core_auth_status with auth_urls for a server in auth_required or
	// reauth_required. It is a bearer link for this person and session,
	// valid once and for a few minutes: show it to the person only.
	AuthURL string `json:"auth_url,omitempty"`

	Issuer   string `json:"issuer,omitempty"`
	Scope    string `json:"scope,omitempty"`
	AuthTool string `json:"auth_tool,omitempty"` // "core_auth_login" for non-SSO servers; empty for SSO servers (per ADR-008)

	// Kind says how the person comes to use the server: "grant" (a grant of
	// their own, started with core_auth_login), "sso" (their muster sign-in,
	// forwarded or exchanged) or "none" (no credential).
	Kind ServerAuthKind `json:"kind,omitempty"`

	// GrantScope is whom a grant for a "grant" server belongs to: "subject"
	// (the person, every session of theirs reuses it) or "session" (the
	// session that completed it). Empty for other kinds.
	GrantScope string `json:"grant_scope,omitempty"`

	// Error says why the server is not connected for this session, when muster
	// knows. For an SSO server whose attempt failed (SSOAttemptFailed) it is
	// the failed attempt's own account: the connect error and, when the
	// backend refused the token (Status reauth_required), the forwarded
	// token's issuer and audiences and the 401's WWW-Authenticate
	// error_description if it carried one. Clients show it verbatim; it never
	// contains a token.
	Error string `json:"error,omitempty"`

	// Suspended reports that the server's MCPServer spec holds its service
	// down (spec.suspended=true, written by core_service_stop — the portal's
	// Deactivate). Status is then "disconnected" for every session and
	// core_auth_login refuses the server; core_service_start activates it
	// again. Absent while the server is up.
	Suspended bool `json:"suspended,omitempty"`

	// TokenForwardingEnabled indicates this server uses SSO via ID token forwarding.
	// When true, muster forwards its own ID token (from muster's OAuth server protection)
	// to this downstream server, rather than requiring a separate OAuth flow.
	TokenForwardingEnabled bool `json:"token_forwarding_enabled,omitempty"`

	// TokenExchangeEnabled indicates this server uses SSO via RFC 8693 Token Exchange.
	// When true, muster exchanges its local token for one valid on the remote cluster's
	// Identity Provider (e.g., Dex). This enables cross-cluster SSO when clusters have
	// separate Dex instances. Token exchange takes precedence over token forwarding.
	TokenExchangeEnabled bool `json:"token_exchange_enabled,omitempty"`

	// SSOAttemptFailed indicates that SSO authentication was attempted but failed.
	// This occurs when token forwarding is enabled but the downstream server
	// rejected the forwarded token (e.g., audience mismatch, token expired).
	// When true, the status will be "auth_required" and users should check
	// server trust configuration.
	SSOAttemptFailed bool `json:"sso_attempt_failed,omitempty"`
}

// AuthRequiredInfo contains information about a server requiring authentication.
// This is a simplified view used by the agent to build human-readable notifications.
//
// Per ADR-008, AuthTool is always "core_auth_login" - callers can use this tool
// with the Server field as the argument to authenticate.
type AuthRequiredInfo struct {
	Server   string `json:"server"`
	Issuer   string `json:"issuer"`
	Scope    string `json:"scope,omitempty"`
	AuthTool string `json:"auth_tool"` // Always "core_auth_login" per ADR-008
}
