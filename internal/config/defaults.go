package config

import "time"

const (
	// DefaultOAuthCallbackPath is the default path for OAuth server callbacks (Cursor -> Muster auth)
	DefaultOAuthCallbackPath = "/oauth/callback"

	// DefaultOAuthProxyCallbackPath is the default path for OAuth proxy callbacks (Muster -> Remote server auth)
	// This MUST be different from DefaultOAuthCallbackPath to avoid route conflicts
	DefaultOAuthProxyCallbackPath = "/oauth/proxy/callback"

	// DefaultOAuthProxyStartPath is the path for the OAuth proxy start endpoint.
	// Auth challenges point the browser here; it redirects to the upstream
	// authorization server, optionally recording a post-login redirect target.
	DefaultOAuthProxyStartPath = "/oauth/proxy/start"

	// DefaultOAuthCIMDPath is the default path for serving the Client ID Metadata Document (CIMD)
	DefaultOAuthCIMDPath = "/.well-known/oauth-client.json"

	// DefaultOAuthIDJAGCIMDPath serves the Client ID Metadata Document of the
	// private_key_jwt client that exchanges ID-JAGs for access tokens at
	// backends. It stays outside /.well-known/, which RFC 8615 reserves for
	// IANA-registered names; CIMD draft-03 section 3 only needs an https URL
	// with a path.
	DefaultOAuthIDJAGCIMDPath = "/oauth/id-jag-client.json"

	// DefaultOAuthCIMDScopes contains the default OAuth scopes for the CIMD.
	// Operators can customize this via Helm values (muster.oauth.cimdScopes) to add
	// additional scopes needed by downstream MCP servers (e.g., Google API scopes).
	// The "groups" scope is included because group claims are required for RBAC
	// decisions in downstream services like mcp-kubernetes. Provider-level scope
	// filtering in mcp-oauth handles provider differences (e.g., Google's
	// filterGoogleScopes strips unsupported scopes like "groups" automatically).
	DefaultOAuthCIMDScopes = "openid profile email groups offline_access"

	// DefaultOAuthServerProvider is the default OAuth provider for server protection.
	DefaultOAuthServerProvider = "dex"

	// DefaultOAuthStorageType is the default storage type for OAuth tokens.
	DefaultOAuthStorageType = "memory"
)

// DefaultServerReadyWait is how long a request waits for the session's MCP
// servers to be ready when aggregator.serverReadyWait is unset.
const DefaultServerReadyWait = 3 * time.Second

// GetDefaultConfigWithRoles returns default configuration
func GetDefaultConfigWithRoles() MusterConfig {
	return MusterConfig{
		Aggregator: AggregatorConfig{
			Port:      8090,
			Host:      "localhost",
			Transport: MCPTransportStreamableHTTP,
			OAuth: OAuthConfig{
				MCPClient: OAuthMCPClientConfig{
					Enabled:      false, // Disabled by default, requires explicit enablement
					CallbackPath: DefaultOAuthProxyCallbackPath,
					CIMD: OAuthCIMDConfig{
						Path: DefaultOAuthCIMDPath,
						// Scopes intentionally empty - defaults to DefaultOAuthCIMDScopes via GetCIMDScopes()
					},
					// ClientID is intentionally NOT set here - when empty, GetEffectiveClientID()
					// auto-derives from PublicURL. Setting a default would prevent self-hosted CIMD.
				},
				Server: OAuthServerConfig{
					Enabled:    false, // Disabled by default, requires explicit enablement
					Provider:   DefaultOAuthServerProvider,
					EnableCIMD: true, // Enable CIMD by default for MCP 2025-11-25 compliance
					Storage: OAuthStorageConfig{
						Type: DefaultOAuthStorageType,
					},
				},
			},
		},
	}
}
