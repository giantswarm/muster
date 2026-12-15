package api

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// MCPServer represents a single MCP (Model Context Protocol) server definition and runtime state.
// It consolidates MCPServerDefinition, MCPServerInfo, and MCPServerConfig into a unified type
// that can be used for both configuration persistence (YAML) and API responses (JSON).
//
// MCP servers provide tools and capabilities to the muster system through the aggregator.
// They are configured as stdio processes or remote HTTP endpoints with their own
// specific configuration requirements and runtime characteristics.
type MCPServer struct {
	// Name is the unique identifier for this MCP server instance.
	// This name is used for registration, lookup, and management operations.
	// It is the server's key (MCPServerKey): the object's name in muster's
	// namespace, "<namespace>/<name>" outside it.
	Name string `yaml:"name" json:"name"`

	// Namespace is the Kubernetes namespace of the MCPServer resource this
	// definition was read from. It is the default namespace for every Secret
	// the definition references (clientCredentialsSecretRef) and the namespace
	// the server's Kubernetes events are filed under. Empty in filesystem mode.
	// Runtime information taken from the resource's metadata, not persisted.
	Namespace string `yaml:"-" json:"-"`

	// UID is the Kubernetes UID of the MCPServer resource. A server outside
	// muster's namespace is told apart from an earlier one of the same name
	// (a namespace deleted and created again) by it, so it never gets that
	// one's sign-ins. Empty in filesystem mode. Runtime information taken
	// from the resource's metadata, not persisted.
	UID string `yaml:"-" json:"-"`

	// CreatedAt is the creation time of the MCPServer resource. Of the servers
	// that describe one authorization server differently, the oldest one's
	// description is used. Zero in filesystem mode. Runtime information taken
	// from the resource's metadata, not persisted.
	CreatedAt time.Time `yaml:"-" json:"-"`

	// Type specifies how this MCP server should be executed.
	// Supported values: "stdio" for local processes, "streamable-http" for HTTP-based servers, "sse" for Server-Sent Events
	Type MCPServerType `yaml:"type" json:"type"`

	// ToolPrefix is an optional prefix that will be prepended to all tool names
	// provided by this MCP server. This helps avoid naming conflicts when multiple
	// servers provide tools with similar names.
	ToolPrefix string `yaml:"toolPrefix,omitempty" json:"toolPrefix,omitempty"`

	// Family declares that this MCP server is an instance of a family of
	// equivalent servers. When set, the aggregator exposes tools as
	// {musterPrefix}_{family.name}_{toolName} with a required parameter named
	// by family.instanceArg.
	Family *MCPServerFamily `yaml:"family,omitempty" json:"family,omitempty"`

	// AutoStart determines whether this MCP server should be automatically started
	// when the muster system initializes or when dependencies become available.
	AutoStart bool `yaml:"autoStart,omitempty" json:"autoStart,omitempty"`

	// Command specifies the executable path for stdio type servers.
	// This field is required when Type is "stdio".
	Command string `yaml:"command,omitempty" json:"command,omitempty"`

	// Args specifies the command line arguments for stdio type servers.
	// This field is only available when Type is "stdio".
	Args []string `yaml:"args,omitempty" json:"args,omitempty"`

	// URL is the endpoint where the remote MCP server can be reached
	// This field is required when Type is "streamable-http" or "sse".
	// Examples: http://mcp-server:8080/mcp, https://api.example.com/mcp
	URL string `yaml:"url,omitempty" json:"url,omitempty"`

	// Env contains environment variables to set for a stdio server's process
	// when it is started. Refused on a remote server (ValidateNoInlineCredential).
	Env map[string]string `yaml:"env,omitempty" json:"env,omitempty"`

	// Headers contains HTTP headers to send with requests to remote MCP servers.
	// This field is only relevant when Type is "streamable-http" or "sse".
	Headers map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`

	// HeadersFrom lists HTTP headers whose values muster reads from a Secret
	// in the server's own namespace when it connects. Only the references are
	// here: the values live in the connection's client alone.
	HeadersFrom []MCPServerHeaderFrom `yaml:"headersFrom,omitempty" json:"headersFrom,omitempty"`

	// RequestMeta contains entries added to the `params._meta` object of every
	// outbound JSON-RPC request that carries `params`. Remote types only; see
	// ValidateRequestMeta and the v1alpha1 CRD field of the same name.
	RequestMeta map[string]string `yaml:"requestMeta,omitempty" json:"requestMeta,omitempty"`

	// Auth configures authentication behavior for this MCP server.
	// This is only relevant for remote servers (streamable-http or sse).
	Auth *MCPServerAuth `yaml:"auth,omitempty" json:"auth,omitempty"`

	// Timeout bounds every operation on the server in seconds -- each
	// request, a tool call included, for every type; for a remote server also
	// the connect and the health probe (default 30).
	Timeout int `yaml:"timeout,omitempty" json:"timeout,omitempty"`

	// Progress configures how progress the server reports on a tool call
	// affects that call's budget (see ProgressMaxDuration).
	Progress *MCPServerProgress `yaml:"progress,omitempty" json:"progress,omitempty"`

	// Error contains any error message from the most recent server operation.
	// This is runtime information and not persisted to YAML files.
	Error string `json:"error,omitempty" yaml:"-"`

	// Description provides a human-readable description of this MCP server's purpose.
	// This is runtime information populated from server metadata and not persisted to YAML.
	Description string `json:"description,omitempty" yaml:"-"`
}

// MCPServerFamily groups equivalent MCP server instances under a shared
// exposed surface. Name and InstanceArg are both required when set.
type MCPServerFamily struct {
	// Name is the family identifier shared across instances.
	Name string `yaml:"name" json:"name"`

	// InstanceArg names the required parameter callers use to select which
	// family member handles the tool call.
	InstanceArg string `yaml:"instanceArg" json:"instanceArg"`
}

// MCPServerAuth configures authentication behavior for an MCP server.
//
// Muster supports two distinct authentication mechanisms:
//
//   - SSO Token Forwarding: Muster forwards its own ID token to downstream servers.
//     Enable with ForwardToken: true. Requires downstream to trust muster's client ID.
//
//   - SSO Token Exchange (RFC 8693): Muster exchanges its token for one valid on the
//     remote cluster's Dex. Enable with TokenExchange config. Requires the remote Dex
//     to have an OIDC connector configured for the local cluster's Dex.
//
// A server pinned to its own authorization server can additionally receive the
// session's ID token next to that grant: ForwardIdentity.
//
// A server for an organization's principal sets PrincipalAudience: muster
// reaches it as the organization principal of its namespace, with the
// principal's Dex token for that audience. With GrantApp next to it, the
// people who see the server reach it too, each with their own grant of that
// provider App.
//
// AWS SigV4 (Type: MCPServerAuthTypeSigV4) is not one of them: it signs as
// muster's own machine identity rather than relaying the caller's, so it uses
// the shared global client instead of the session-scoped machinery.
type MCPServerAuth struct {
	// Type specifies the authentication type.
	// Supported values:
	//   - "oauth": OAuth 2.0/OIDC authentication
	//   - "none": No authentication
	//   - "sigv4": AWS Signature Version 4 request signing, see SigV4
	Type string `yaml:"type,omitempty" json:"type,omitempty"`

	// GrantScope is "session" (default) or "subject": whom the grant of the
	// server's OAuth sign-in belongs to, for whichever authorization server
	// the server uses -- the one discovered through RFC 9728 or the one
	// pinned in AuthorizationServer. See SubjectScoped, ValidateGrantScope
	// and the v1alpha1 CRD field of the same name.
	GrantScope string `yaml:"grantScope,omitempty" json:"grantScope,omitempty"`

	// ForwardToken enables SSO via Token Forwarding.
	// When true, muster forwards its own ID token (obtained when user authenticated
	// TO muster) to this downstream server. The downstream server must be configured
	// to trust muster's OAuth client ID in its TrustedAudiences configuration.
	//
	// Use ForwardToken when:
	//   - Muster itself is OAuth-protected (oauth_server enabled)
	//   - The downstream server trusts muster as an identity relay
	//   - You want users to authenticate once to muster for all downstream access
	ForwardToken bool `yaml:"forwardToken,omitempty" json:"forwardToken,omitempty"`

	// ForwardIdentity sends the session's upstream ID token -- the token
	// ForwardToken would put in Authorization -- in the X-Muster-Id-Token
	// header (pkg/oauth.HeaderMusterIDToken) on every request, next to the
	// pinned grant Authorization keeps carrying. Only valid with Type "oauth"
	// and AuthorizationServer set (ValidateForwardIdentity). The forwarded
	// token is not audience-scoped to the server, as with ForwardToken. See
	// the v1alpha1 CRD field of the same name for full semantics.
	ForwardIdentity bool `yaml:"forwardIdentity,omitempty" json:"forwardIdentity,omitempty"`

	// ProviderApps names the provider Apps whose grants the server receives,
	// one X-Muster-Grant-<app> header per App the person granted. Needs
	// ForwardToken or ForwardIdentity (ValidateProviderApps). See the v1alpha1
	// CRD field of the same name.
	ProviderApps []string `yaml:"providerApps,omitempty" json:"providerApps,omitempty"`

	// RequiredAudiences specifies additional audience(s) that the SSO token should contain.
	// This is used with both Token Forwarding and Token Exchange SSO methods.
	//
	// When the downstream server requires tokens with specific audiences (e.g., Kubernetes
	// OIDC authentication), specify them here:
	//   requiredAudiences:
	//     - "dex-k8s-authenticator"
	//
	// For Token Forwarding (forwardToken: true) and Identity Forwarding
	// (forwardIdentity: true):
	//   - At session initialization, muster collects all requiredAudiences from MCPServers
	//   - These are requested from muster's IdP using cross-client scopes
	//   - The resulting multi-audience ID token is forwarded to downstream servers
	//
	// For Token Exchange (tokenExchange.enabled: true):
	//   - The audiences are appended as cross-client scopes to the token exchange request
	//   - The remote IdP issues a token containing the requested audiences
	RequiredAudiences []string `yaml:"requiredAudiences,omitempty" json:"requiredAudiences,omitempty"`

	// TokenExchange obtains backend credentials with RFC 8693. With IDJAG set,
	// muster exchanges an ID-JAG from the IdP for an access token at the backend's
	// authorization server.
	// When configured, muster exchanges its local token for a token valid on the
	// remote cluster's Identity Provider (e.g., Dex).
	//
	// Use TokenExchange when:
	//   - The remote cluster has its own Dex instance
	//   - The remote Dex is configured with an OIDC connector for muster's Dex
	//   - You need a token issued by the remote cluster's IdP (not just forwarded)
	//
	// Token exchange takes precedence over ForwardToken if both are configured.
	TokenExchange *TokenExchangeConfig `yaml:"tokenExchange,omitempty" json:"tokenExchange,omitempty"`

	// AuthorizationServer pins the OAuth issuer when the MCP server does not
	// publish RFC 9728 Protected Resource Metadata. See the v1alpha1 CRD field
	// of the same name for full semantics. When set, muster's per-server OAuth
	// login flow skips PRM probing and uses these values directly.
	AuthorizationServer *MCPServerAuthAuthorizationServer `yaml:"authorizationServer,omitempty" json:"authorizationServer,omitempty"`

	// SigV4 configures AWS Signature Version 4 request signing. Required when
	// Type is MCPServerAuthTypeSigV4, and rejected otherwise. See the v1alpha1
	// CRD field of the same name for full semantics.
	SigV4 *MCPServerSigV4 `yaml:"sigv4,omitempty" json:"sigv4,omitempty"`

	// PrincipalAudience is the server's Dex client ID: muster reaches the
	// server as the organization principal of its namespace, sending the
	// principal's Dex ID token for this audience. A person reaches it only
	// through GrantApp. See ServesOrganizationPrincipal,
	// ValidatePrincipalAudience and the v1alpha1 CRD field of the same name.
	PrincipalAudience string `yaml:"principalAudience,omitempty" json:"principalAudience,omitempty"`

	// GrantApp names a provider App (aggregator.providerApps[].name): a
	// person who sees the server reaches it with their own grant of that App,
	// its access token in Authorization, on a connection of their own. Only
	// next to PrincipalAudience, and only at a URL the App lists in its
	// serverURLs. See ReachesPeopleWithGrant, ValidatePrincipalAudience and the
	// v1alpha1 CRD field of the same name.
	GrantApp string `yaml:"grantApp,omitempty" json:"grantApp,omitempty"`
}

// MCPServerAuthTypeSigV4 is the MCPServerAuth.Type value that selects AWS
// Signature Version 4 request signing.
const MCPServerAuthTypeSigV4 = "sigv4"

// MCPServerAuthTypeOAuth is the MCPServerAuth.Type value that selects OAuth
// 2.0/OIDC authentication.
const MCPServerAuthTypeOAuth = "oauth"

// MCPServerSigV4 configures AWS Signature Version 4 signing for an MCP server.
// See the v1alpha1 CRD type of the same name for full semantics.
type MCPServerSigV4 struct {
	// Region is the SigV4 signing region.
	Region string `yaml:"region" json:"region"`

	// Service is the SigV4 signing service name.
	Service string `yaml:"service,omitempty" json:"service,omitempty"`

	// RoleARN is the role assumed before signing, if any.
	RoleARN string `yaml:"roleArn,omitempty" json:"roleArn,omitempty"`

	// SourceIdentity "caller" uses separate role sessions per caller, with the
	// caller's subject as the session's STS source identity.
	SourceIdentity string `yaml:"sourceIdentity,omitempty" json:"sourceIdentity,omitempty"`
}

// SigV4SourceIdentityCaller sets the caller's subject as the STS source
// identity of the session a SigV4 request signs with.
const SigV4SourceIdentityCaller = "caller"

// MCPServerAuthAuthorizationServer pins the OAuth authorization server for an
// MCP server when RFC 9728 PRM discovery is unavailable.
type MCPServerAuthAuthorizationServer struct {
	// Issuer is the OAuth 2.0 / OIDC issuer URL: the authorization server the
	// sign-in runs against and the key the session's grants are filed under,
	// taking precedence over the one the endpoint's RFC 9728 metadata names.
	// Normalized form: HTTPS, no trailing slash, no fragment, no query.
	Issuer string `yaml:"issuer" json:"issuer"`

	// Scopes is the OAuth scope parameter value (RFC 6749 §3.3 wire format:
	// space-separated scope tokens).
	Scopes string `yaml:"scopes,omitempty" json:"scopes,omitempty"`

	// AuthorizationEndpoint and TokenEndpoint describe an authorization server
	// without RFC 8414 / OIDC discovery (GitHub). Both or neither; when set,
	// muster performs no discovery for Issuer and assumes S256 PKCE. See the
	// v1alpha1 CRD field of the same name.
	AuthorizationEndpoint string `yaml:"authorizationEndpoint,omitempty" json:"authorizationEndpoint,omitempty"`
	TokenEndpoint         string `yaml:"tokenEndpoint,omitempty" json:"tokenEndpoint,omitempty"`

	// ExpectedIssuer is the issuer identifier the authorization server puts in
	// the RFC 9207 `iss` parameter when that differs from Issuer, which stays
	// the grant key. Only with pinned endpoints. See the v1alpha1 CRD field.
	ExpectedIssuer string `yaml:"expectedIssuer,omitempty" json:"expectedIssuer,omitempty"`

	// RevocationEndpoint is the RFC 7009 endpoint a disconnect revokes a
	// subject-scoped grant at, in place of the metadata's revocation_endpoint.
	// See the v1alpha1 CRD field.
	RevocationEndpoint string `yaml:"revocationEndpoint,omitempty" json:"revocationEndpoint,omitempty"`

	// ClientCredentialsSecretRef references the Secret holding a client
	// registered with this authorization server out of band; muster then uses
	// it instead of CIMD or dynamic registration. See the v1alpha1 CRD field.
	ClientCredentialsSecretRef *ClientCredentialsSecretRef `yaml:"clientCredentialsSecretRef,omitempty" json:"clientCredentialsSecretRef,omitempty"`

	// GrantScope is "session" (default) or "subject": whether a token from
	// this authorization server is bound to the login session that obtained
	// it or reused by every session of the same person. See the v1alpha1 CRD
	// field.
	GrantScope string `yaml:"grantScope,omitempty" json:"grantScope,omitempty"`
}

// GrantScopeSubject is the MCPServerAuthAuthorizationServer.GrantScope value
// that files tokens under the user's identity so later sessions reuse them.
const GrantScopeSubject = "subject"

// HasPinnedEndpoints reports whether the authorization server is described
// by explicit endpoints instead of discoverable metadata.
func (a *MCPServerAuthAuthorizationServer) HasPinnedEndpoints() bool {
	return a != nil && a.AuthorizationEndpoint != "" && a.TokenEndpoint != ""
}

// GrantScopeSession is the default grant scope: a token is bound to the login
// session that obtained it.
const GrantScopeSession = "session"

// SubjectScoped reports whether tokens from this authorization server belong
// to the person rather than to one login session.
func (a *MCPServerAuthAuthorizationServer) SubjectScoped() bool {
	return a != nil && a.GrantScope == GrantScopeSubject
}

// TokenExchangeConfig configures backend credentials through RFC 8693 and,
// optionally, an ID-JAG Access Token Request.
// This enables muster to exchange its local token for a token valid on a remote
// cluster's Identity Provider (typically Dex).
//
// The remote Dex must be configured with an OIDC connector that trusts the local
// cluster's Dex. For example:
//
//	# On remote cluster's Dex (cluster-b)
//	connectors:
//	- type: oidc
//	  id: cluster-a-dex
//	  name: "Cluster A"
//	  config:
//	    issuer: https://dex.cluster-a.example.com
//	    getUserInfo: true
//	    insecureEnableGroups: true
type TokenExchangeConfig struct {
	// IDJAG exchanges a Dex-issued ID-JAG for an access token at the backend's
	// authorization server.
	IDJAG *IDJAGConfig `yaml:"idJAG,omitempty" json:"idJAG,omitempty"`

	// ServerName is the namespaced server key used to isolate cached tokens.
	ServerName string `yaml:"-" json:"-"`

	// IDJAGSource is resolved from muster's own sign-in configuration.
	IDJAGSource *IDJAGSource `yaml:"-" json:"-"`

	// Enabled determines whether token exchange should be attempted.
	// Default: false
	Enabled bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`

	// DexTokenEndpoint is the URL used to connect to the remote cluster's Dex token endpoint.
	// This may differ from the issuer URL when access goes through a proxy.
	// Required when Enabled is true and IDJAG is unset.
	// Example: https://dex.cluster-b.example.com/token (direct)
	// Example: https://dex-cluster.proxy.example.com/token (via proxy)
	DexTokenEndpoint string `yaml:"dexTokenEndpoint,omitempty" json:"dexTokenEndpoint,omitempty"`

	// ExpectedIssuer is the expected issuer URL in the exchanged token's "iss" claim.
	// This should match the remote Dex's configured issuer URL.
	// When access goes through a proxy, this differs from DexTokenEndpoint.
	// If not specified, the issuer is derived from DexTokenEndpoint (backward compatible).
	// Example: https://dex.cluster-b.example.com
	ExpectedIssuer string `yaml:"expectedIssuer,omitempty" json:"expectedIssuer,omitempty"`

	// ConnectorID is the ID of the OIDC connector on the remote Dex that
	// trusts the local cluster's Dex, sent as connector_id. Required for a
	// person's exchange. A delegated caller's exchange sends none: it goes to
	// the Dex that issued the delegated token, which verifies it itself.
	// Example: "cluster-a-dex"
	ConnectorID string `yaml:"connectorId,omitempty" json:"connectorId,omitempty"`

	// Scopes are permissions at the target authorization server. With IDJAG,
	// these are backend permissions; empty leaves the IdP's default policy.
	// Legacy ID-token exchanges default to "openid profile email groups" at runtime.
	Scopes string `yaml:"scopes,omitempty" json:"scopes,omitempty"`

	// ClientCredentialsSecretRef references a Kubernetes Secret containing
	// client credentials for authenticating with the remote Dex's token endpoint.
	// This is required when the remote Dex requires client authentication for
	// token exchange (RFC 8693).
	ClientCredentialsSecretRef *ClientCredentialsSecretRef `yaml:"clientCredentialsSecretRef,omitempty" json:"clientCredentialsSecretRef,omitempty"`

	// ClientID is the resolved client ID from the secret (populated at runtime).
	// This field is not persisted and is populated when loading credentials.
	ClientID string `yaml:"-" json:"-"`

	// ClientSecret is the resolved client secret from the secret (populated at runtime).
	// This field is not persisted and is populated when loading credentials.
	ClientSecret string `yaml:"-" json:"-"`
	// Delegation, set at runtime for a delegated caller, makes the exchange
	// an RFC 8693 delegation with muster as the actor. Not persisted.
	Delegation *TokenExchangeDelegation `yaml:"-" json:"-"`
}

// TokenExchangeDelegation is the runtime part of a token exchange for a
// delegated caller. The subject token is the caller's delegated access token,
// issued by the Dex the exchange goes to, so no connector_id is sent (RFC 8693
// §2.1 parameters only).
type TokenExchangeDelegation struct {
	// ActorToken is muster's own workload token, sent as actor_token.
	ActorToken string
	// Audience is the Dex client ID of the backend, sent as audience. Empty
	// sends none.
	Audience string
}

// ClientCredentialsSecretRef references a Kubernetes Secret containing
// OAuth client credentials for token exchange authentication.
type ClientCredentialsSecretRef struct {
	// Name is the name of the Kubernetes Secret.
	// Required.
	Name string `yaml:"name" json:"name"`

	// Namespace is the Kubernetes namespace where the secret is located.
	// If not specified, defaults to the MCPServer's namespace.
	Namespace string `yaml:"namespace,omitempty" json:"namespace,omitempty"`

	// ClientIDKey is the key in the secret data that contains the client ID.
	// Defaults to "client-id" if not specified.
	ClientIDKey string `yaml:"clientIdKey,omitempty" json:"clientIdKey,omitempty"`

	// ClientSecretKey is the key in the secret data that contains the client secret.
	// Defaults to "client-secret" if not specified.
	ClientSecretKey string `yaml:"clientSecretKey,omitempty" json:"clientSecretKey,omitempty"`
}

// MCPServerType defines the execution model for an MCP server.
// This determines how the server process is managed and what configuration
// options are available for server deployment.
type MCPServerType string

const (
	// MCPServerTypeStdio indicates that the MCP server should be run as a local process.
	// Stdio servers are started using the configured command and arguments,
	// with communication typically happening over stdin/stdout.
	MCPServerTypeStdio MCPServerType = "stdio"

	// MCPServerTypeStreamableHTTP indicates that the MCP server should be accessed via HTTP.
	// StreamableHTTP servers are accessed via HTTP/HTTPS endpoints with streaming support.
	MCPServerTypeStreamableHTTP MCPServerType = "streamable-http"

	// MCPServerTypeSSE indicates that the MCP server should be accessed via Server-Sent Events.
	// SSE servers are accessed via HTTP/HTTPS endpoints using Server-Sent Events for communication.
	MCPServerTypeSSE MCPServerType = "sse"
)

// IsRemote returns true if the server type is a remote (HTTP-based) server.
// Remote servers use connected/disconnected states rather than running/stopped.
func (t MCPServerType) IsRemote() bool {
	return t == MCPServerTypeStreamableHTTP || t == MCPServerTypeSSE
}

// ErrStdioNotAllowedInKubernetesMode reports a "stdio" MCPServer submitted to a
// muster running in Kubernetes mode. A stdio server is started as a subprocess
// of the muster process, so accepting one in a deployed aggregator would turn
// "may write MCPServer resources" into "may execute code in the muster pod as
// muster's ServiceAccount" (issue #1067). The capability is removed rather than
// narrowed to a command allowlist: the pod image ships muster, not a fleet of
// MCP server binaries, and in-cluster servers are reached over HTTP.
var ErrStdioNotAllowedInKubernetesMode = errors.New(
	`type "stdio" is not supported in Kubernetes mode: a stdio server is started as a subprocess of the muster pod. ` +
		`Run the MCP server as its own workload and register it with type "streamable-http" or "sse". ` +
		`stdio stays available when muster runs as a local CLI (filesystem mode)`)

// ValidateStdioAllowed reports whether a server type may run in the current
// mode, returning ErrStdioNotAllowedInKubernetesMode for stdio in Kubernetes
// mode and nil otherwise.
//
// Callers pass the mode they already hold — client.IsKubernetesMode() for the
// tool handlers and reconciler, the flag plumbed down from it for the
// orchestrator and the service — so admission, reconciliation, and process
// start share one definition of the policy instead of three.
func ValidateStdioAllowed(serverType string, kubernetesMode bool) error {
	if kubernetesMode && serverType == string(MCPServerTypeStdio) {
		return ErrStdioNotAllowedInKubernetesMode
	}
	return nil
}

// ServerKey returns the key muster registers the server's service under:
// Key, or Name when the manager set no key (a server of muster's namespace).
func (i MCPServerInfo) ServerKey() string {
	if i.Key != "" {
		return i.Key
	}
	return i.Name
}

// ToMCPServer converts the API/reconciler view of a server into the
// service-layer configuration struct.
//
// One definition on purpose. The orchestrator's registration path and the
// reconciler's update path both need this conversion, they cannot import each
// other, and while each kept its own copy a new spec field reached the service
// through one path and was silently dropped by the other.
func (i MCPServerInfo) ToMCPServer() *MCPServer {
	return &MCPServer{
		Name:        i.ServerKey(),
		Namespace:   i.Namespace,
		UID:         i.UID,
		CreatedAt:   i.CreatedAt,
		Type:        MCPServerType(i.Type),
		Description: i.Description,
		ToolPrefix:  i.ToolPrefix,
		Family:      i.Family,
		AutoStart:   i.AutoStart,
		Command:     i.Command,
		Args:        i.Args,
		URL:         i.URL,
		Env:         i.Env,
		Headers:     i.Headers,
		HeadersFrom: i.HeadersFrom,
		RequestMeta: i.RequestMeta,
		Timeout:     i.Timeout,
		Progress:    i.Progress,
		Auth:        i.Auth,
	}
}

// CanAuthenticateInteractively reports whether a 401 from a server with this
// auth configuration can be resolved by a user completing a login flow.
//
// It is false for a machine identity: the credential is muster's own, so there
// is no user to send to an authorization server and no pending-auth state to
// reach. A 401 from such a server is an ordinary connect failure — the region,
// the assumed role or its policy is wrong — and every consumer of the
// auth-required signal has to agree on that, or the CR reports "Auth Required"
// while the aggregator refuses to register it.
//
// A nil receiver means no auth is configured, which is the OAuth-capable
// default: a 401 from an unconfigured server is what triggers discovery.
func (a *MCPServerAuth) CanAuthenticateInteractively() bool {
	if a == nil {
		return true
	}
	return a.Type != MCPServerAuthTypeSigV4
}

// UsesSessionAuth reports whether the server is reached with the caller's own
// identity — SSO token forwarding, RFC 8693 token exchange or the organization
// principal's token (PrincipalAudience) — so every session opens its own
// connection and no shared, global client may exist for it.
//
// This is a property of the configuration alone. It must not be inferred from
// how the backend answered a connection probe: a backend that still accepts an
// anonymous initialize (for example the old pod during a rollover to an
// OAuth-protected release) would otherwise be handed a token-less global client
// that fails with 401 as soon as the protected pod takes over (issue #1135).
func (a *MCPServerAuth) UsesSessionAuth() bool {
	if a == nil {
		return false
	}
	if a.ForwardToken || a.PrincipalAudience != "" {
		return true
	}
	return a.TokenExchange != nil && a.TokenExchange.Enabled
}

// ForwardsIdentity reports whether the server receives the session's upstream
// ID token in the X-Muster-Id-Token header next to its pinned grant: the field
// is set on the one configuration it is valid for (ValidateForwardIdentity).
// A configuration that fails the validation never sends the token, whichever
// path let it through.
func (a *MCPServerAuth) ForwardsIdentity() bool {
	return a != nil && a.ForwardIdentity && ValidateForwardIdentity(a) == nil
}

// ValidateForwardIdentity reports whether spec.auth.forwardIdentity is usable
// with the rest of the auth configuration: it adds the session's ID token to
// the grant of a pinned authorization server, so it needs type "oauth" and an
// authorizationServer pin.
//
// The CRD states the same rule in CEL, which only runs in Kubernetes mode.
// This is the definition filesystem mode and core_mcpserver_validate run;
// keep the two in step, as ValidateSigV4 does.
func ValidateForwardIdentity(auth *MCPServerAuth) error {
	if auth == nil || !auth.ForwardIdentity {
		return nil
	}
	if auth.Type != MCPServerAuthTypeOAuth || auth.AuthorizationServer == nil {
		return fmt.Errorf("auth.forwardIdentity sends the session's ID token next to a pinned grant, so it needs auth.type %q and auth.authorizationServer", MCPServerAuthTypeOAuth)
	}
	return nil
}

// ValidateProviderApps reports whether spec.auth.providerApps is usable with
// the rest of the auth configuration: the App tokens ride on a connection made
// as the person, so it needs forwardToken or forwardIdentity.
//
// The CRD states the same rule in CEL; keep the two in step.
func ValidateProviderApps(auth *MCPServerAuth) error {
	if auth == nil || len(auth.ProviderApps) == 0 {
		return nil
	}
	if !auth.ForwardToken && !auth.ForwardIdentity {
		return fmt.Errorf("auth.providerApps attaches the person's App tokens to a connection made as the person, so it needs auth.forwardToken or auth.forwardIdentity")
	}
	return nil
}

// ReceivesProviderApps reports whether the server receives the person's App
// tokens: it names Apps and passes ValidateProviderApps.
func (a *MCPServerAuth) ReceivesProviderApps() bool {
	return a != nil && len(a.ProviderApps) > 0 && ValidateProviderApps(a) == nil
}

// DefaultProgressMaxDurationSeconds is spec.progress.maxDuration when a
// definition sets none, and its largest value. A call that runs longer
// belongs in an MCP task, not a request held open on progress.
const DefaultProgressMaxDurationSeconds = 3600

// defaultTimeoutSeconds is spec.timeout when a definition sets none, the
// CRD's default.
const defaultTimeoutSeconds = 30

// MaxTimeoutSeconds is the largest spec.timeout muster applies, the CRD's
// Maximum. A definition that never went through the CRD's validation (a
// filesystem-mode file, an older CRD) can hold a larger value.
const MaxTimeoutSeconds = 300

// OperationTimeout is spec.timeout as muster applies it to every operation
// on the server: defaultTimeoutSeconds when unset, MaxTimeoutSeconds when
// larger. clamped reports that spec.timeout was cut down to
// MaxTimeoutSeconds.
func (s *MCPServer) OperationTimeout() (timeout time.Duration, clamped bool) {
	seconds := s.Timeout
	if seconds <= 0 {
		seconds = defaultTimeoutSeconds
	}
	if seconds > MaxTimeoutSeconds {
		seconds = MaxTimeoutSeconds
		clamped = true
	}
	return time.Duration(seconds) * time.Second, clamped
}

// MCPServerProgress configures how progress the server reports on a tool
// call affects that call's budget.
type MCPServerProgress struct {
	// MaxDuration bounds, in seconds, a tool call kept going by progress:
	// up to it, each progress notification of a call whose caller asked for
	// progress restarts Timeout. Zero means
	// DefaultProgressMaxDurationSeconds.
	MaxDuration int `yaml:"maxDuration,omitempty" json:"maxDuration,omitempty"`
}

// ProgressMaxDuration is how long progress may keep a tool call on the
// server going: spec.progress.maxDuration, DefaultProgressMaxDurationSeconds
// when unset.
func (s *MCPServer) ProgressMaxDuration() time.Duration {
	seconds := DefaultProgressMaxDurationSeconds
	if s.Progress != nil && s.Progress.MaxDuration > 0 {
		seconds = s.Progress.MaxDuration
	}
	return time.Duration(seconds) * time.Second
}

// ValidateProgress reports whether spec.progress is usable with
// spec.timeout: progress.maxDuration unset, or between the timeout and
// DefaultProgressMaxDurationSeconds.
//
// The CRD states the same rule in CEL, which only runs in Kubernetes mode.
func ValidateProgress(timeout int, progress *MCPServerProgress) error {
	if progress == nil || progress.MaxDuration == 0 {
		return nil
	}
	if timeout == 0 {
		timeout = defaultTimeoutSeconds
	}
	if progress.MaxDuration < timeout || progress.MaxDuration > DefaultProgressMaxDurationSeconds {
		return fmt.Errorf("progress.maxDuration must be between timeout (%d) and %d seconds, got %d", timeout, DefaultProgressMaxDurationSeconds, progress.MaxDuration)
	}
	return nil
}

// ValidateSigV4 reports whether an auth configuration that selects SigV4 is
// usable with the given server type, and returns nil for every other auth type.
//
// The CRD states the same rules in CEL, but CEL only runs in Kubernetes mode.
// This function is the definition that also holds in filesystem mode, so
// admission and client construction share it instead of restating it — the same
// arrangement ValidateStdioAllowed uses. Keep the two in step: a rule that
// lives only in CEL is a rule a filesystem-mode muster does not enforce.
func ValidateSigV4(serverType string, auth *MCPServerAuth) error {
	if auth == nil {
		return nil
	}
	if auth.Type != MCPServerAuthTypeSigV4 {
		if auth.SigV4 != nil {
			return fmt.Errorf("auth.sigv4 is only allowed when auth.type is %q", MCPServerAuthTypeSigV4)
		}
		return nil
	}
	// Signing needs a body and a single request-response exchange, which is what
	// streamable-http gives. SSE would leave the credential unused rather than
	// fail, so refuse it here instead of connecting unsigned.
	if serverType != string(MCPServerTypeStreamableHTTP) {
		return fmt.Errorf("auth.type %q is only allowed when type is %q, not %q",
			MCPServerAuthTypeSigV4, MCPServerTypeStreamableHTTP, serverType)
	}
	// A missing region cannot be defaulted: the endpoint checks the signature's
	// credential scope, so a guess would surface as a signature error rather
	// than a configuration error.
	if auth.SigV4 == nil || auth.SigV4.Region == "" {
		return fmt.Errorf("auth.sigv4.region is required when auth.type is %q", MCPServerAuthTypeSigV4)
	}
	// Rejected rather than ignored. Both relay the caller's identity, which a
	// machine identity does not have, so accepting them would leave a spec that
	// says the caller's token is forwarded and a wire that signs as muster.
	if auth.ForwardToken {
		return fmt.Errorf("auth.forwardToken does not apply when auth.type is %q: the request signs as muster's own machine identity, not the caller's", MCPServerAuthTypeSigV4)
	}
	if auth.TokenExchange != nil {
		return fmt.Errorf("auth.tokenExchange does not apply when auth.type is %q: the request signs as muster's own machine identity, not the caller's", MCPServerAuthTypeSigV4)
	}
	// The CRD reaches the same conclusion by a different route — its
	// authorizationServer rule requires type "oauth", which the sigv4 pairing
	// rule excludes — but that reasoning lives only in CEL. State it here so
	// filesystem mode rejects it too instead of silently ignoring the block.
	if auth.AuthorizationServer != nil {
		return fmt.Errorf("auth.authorizationServer does not apply when auth.type is %q: there is no authorization server in a machine identity flow", MCPServerAuthTypeSigV4)
	}
	switch auth.SigV4.SourceIdentity {
	case "":
	case SigV4SourceIdentityCaller:
		if auth.SigV4.RoleARN == "" {
			return fmt.Errorf("auth.sigv4.sourceIdentity needs auth.sigv4.roleArn: STS sets a source identity only when a role is assumed")
		}
	default:
		return fmt.Errorf("auth.sigv4.sourceIdentity must be %q, not %q", SigV4SourceIdentityCaller, auth.SigV4.SourceIdentity)
	}
	return nil
}

// RegisteredByAnnotation records the authenticated subject that registered an
// MCPServer. Stamped server-side on create so attribution cannot be spoofed or
// omitted by clients (issue #1021). The key is shared with the developer portal.
const RegisteredByAnnotation = "ui.giantswarm.io/registered-by"

// RegisteredByEmailAnnotation records the email claim of the authenticated
// identity that registered an MCPServer, when the token carried one. Display
// metadata only — RegisteredByAnnotation holds the stable identifier
// (issue #1048). The key is shared with the developer portal.
const RegisteredByEmailAnnotation = "ui.giantswarm.io/registered-by-email"

// DisplayNameAnnotation holds an MCPServer's human-friendly name, shown by UIs
// in place of metadata.name. The key is shared with the developer portal and
// the other Agent Platform resources.
const DisplayNameAnnotation = "ui.giantswarm.io/display-name"

// MCPServerInfo contains consolidated MCP server information for API responses.
// This type is used when returning server information through the API, providing
// a flattened view of server configuration and runtime state that is convenient
// for clients and user interfaces.
type MCPServerInfo struct {
	// Name is the unique identifier for this MCP server instance.
	Name string `json:"name"`

	// Namespace is the Kubernetes namespace of the MCPServer resource.
	// Empty in filesystem mode.
	Namespace string `json:"namespace,omitempty"`

	// Key is what muster registers, exposes and stores a server outside
	// muster's namespace under (MCPServerKey): "<namespace>/<name>". It is
	// empty for a server of muster's namespace and in filesystem mode, whose
	// key is its name. The MCPServer manager sets it; use ServerKey. The
	// core_service_*, core_mcpserver_get and core_auth_* tools take the key.
	Key string `json:"key,omitempty"`

	// UID is the Kubernetes UID of the MCPServer resource (see
	// MCPServer.UID). Empty in filesystem mode.
	UID string `json:"-"`

	// Generation is the MCPServer resource's metadata.generation: an approval
	// binds it, so a connector changed since asks again, and
	// core_mcpserver_set_approval takes it as expectedGeneration to refuse a
	// write over a change made since the caller read it. Zero in filesystem
	// mode.
	Generation int64 `json:"generation,omitempty"`

	// CreatedAt is the creation time of the MCPServer resource (see
	// MCPServer.CreatedAt). Zero in filesystem mode.
	CreatedAt time.Time `json:"-"`

	// Labels mirrors the MCPServer resource's metadata.labels in both storage
	// modes. Toolset presets select servers by label (label: rules, #1168) —
	// notably agent-platform.giantswarm.io/tool-group — and read this live.
	Labels map[string]string `json:"labels,omitempty"`

	// Type indicates the execution model for this server (stdio, streamable-http, or sse).
	Type string `json:"type"`

	// DisplayName is the server's human-friendly name, read from the
	// DisplayNameAnnotation. Empty when the annotation is not set.
	DisplayName string `json:"displayName,omitempty"`

	// Tags are the server's free-form tags, read from the TagsAnnotation with
	// ParseTags (malformed entries dropped). Empty when none are set.
	Tags []string `json:"tags,omitempty"`

	// Description provides a human-readable description of the server's purpose and capabilities.
	Description string `json:"description,omitempty"`

	// AutoStart determines whether this MCP server should be automatically started
	AutoStart bool `json:"autoStart,omitempty"`

	// Suspended declares the desired lifecycle state of this server's service.
	// When true, the reconciler stops the service and refuses to start it
	// until the field is set back to false (issue #1055).
	Suspended bool `json:"suspended,omitempty"`

	// RestartRequestedAt requests a one-shot restart of this server's service.
	// The reconciler acts only when it differs from LastRestartedAt.
	RestartRequestedAt *time.Time `json:"restartRequestedAt,omitempty"`

	// LastRestartedAt mirrors the RestartRequestedAt value most recently
	// processed by the reconciler (from the CR status).
	LastRestartedAt *time.Time `json:"lastRestartedAt,omitempty"`

	// Command specifies the executable path for stdio type servers.
	Command string `json:"command,omitempty"`

	// Args specifies the command line arguments for stdio type servers.
	Args []string `json:"args,omitempty"`

	// URL is the endpoint where the remote MCP server can be reached
	URL string `json:"url,omitempty"`

	// Env contains environment variables to set for the MCP server.
	Env map[string]string `json:"env,omitempty"`

	// Headers contains HTTP headers to send with requests to remote MCP servers.
	Headers map[string]string `json:"headers,omitempty"`

	// HeadersFrom lists headers whose values muster reads from a Secret when
	// it connects; references only.
	HeadersFrom []MCPServerHeaderFrom `json:"headersFrom,omitempty"`

	// RequestMeta contains entries added to the `params._meta` object of every
	// outbound JSON-RPC request that carries `params`.
	RequestMeta map[string]string `json:"requestMeta,omitempty"`

	// Auth configures authentication behavior for this MCP server.
	Auth *MCPServerAuth `json:"auth,omitempty"`

	// Timeout bounds every operation on the server in seconds -- each
	// request, a tool call included, for every type; for a remote server also
	// the connect and the health probe (default 30).
	Timeout int `json:"timeout,omitempty"`

	// Progress configures how progress the server reports on a tool call
	// affects that call's budget.
	Progress *MCPServerProgress `json:"progress,omitempty"`

	// Approval is the server's spec.approval: per tool, whether a call runs,
	// asks first or is refused. Nil when the server has none (every tool
	// Allow, not reviewed).
	Approval *MCPServerApproval `json:"approval,omitempty"`

	// ToolPrefix is an optional prefix for tool names.
	ToolPrefix string `json:"toolPrefix,omitempty"`

	// Family declares that this MCP server is an instance of a family of
	// equivalent servers, sharing exposed tool names with siblings.
	Family *MCPServerFamily `json:"family,omitempty"`

	// Error contains any error message from recent server operations.
	// This field is populated if the server is in an error state.
	Error string `json:"error,omitempty"`

	// State represents the high-level infrastructure state of the MCP server.
	// This is the primary status indicator.
	// Possible values for stdio servers: Running, Starting, Stopped, Failed
	// Possible values for remote servers: Connected, Connecting, Disconnected, Failed
	// Note: State reflects infrastructure availability only. Per-user session state
	// (auth status, connection status) is tracked in the Session Registry.
	State string `json:"state,omitempty"`

	// ProtocolVersion is the MCP revision this backend answered with during the
	// handshake. It can be older than ClientProtocolVersion: a backend that
	// supports only an earlier revision answers with that one. Empty when the
	// server has no connected client.
	ProtocolVersion string `json:"protocolVersion,omitempty"`

	// StatusMessage provides a user-friendly, actionable message about the server's status.
	// This field is populated based on the server's state and error information.
	// Examples:
	//   - "Server is running normally"
	//   - "Authentication required - run: muster auth login --server <name>"
	//   - "Cannot reach server - check network connectivity"
	//   - "Certificate error - verify TLS configuration"
	StatusMessage string `json:"statusMessage,omitempty"`

	// ConsecutiveFailures tracks the number of consecutive connection failures.
	// Used for exponential backoff and to identify unreachable servers.
	ConsecutiveFailures int `json:"consecutiveFailures,omitempty"`

	// LastAttempt indicates when the last connection attempt was made.
	LastAttempt *time.Time `json:"lastAttempt,omitempty"`

	// NextRetryAfter indicates the earliest time when the next retry should be attempted.
	NextRetryAfter *time.Time `json:"nextRetryAfter,omitempty"`

	// LastFailureHTTPStatus is the HTTP status the endpoint answered the most
	// recent failed connection attempt with (e.g. 504 from a gateway in front
	// of the server). 0 when the failure carried no HTTP response or the last
	// attempt succeeded.
	LastFailureHTTPStatus int `json:"lastFailureHTTPStatus,omitempty"`

	// SessionStatus represents the per-user session connection status.
	// This is only populated when the request includes a session context.
	// Possible values: connected, disconnected, pending_auth, failed
	// Empty if no session context is available.
	SessionStatus string `json:"sessionStatus,omitempty"`

	// SessionAuth represents the per-user authentication status for this server.
	// This is only populated when the request includes a session context.
	// Possible values: authenticated, auth_required, token_expired, unknown
	// Empty if no session context is available or auth is not required.
	SessionAuth string `json:"sessionAuth,omitempty"`

	// ToolsCount is the number of tools available from this server for the current session.
	// This is session-specific as OAuth-protected servers may expose different tools
	// based on user permissions.
	ToolsCount int `json:"toolsCount,omitempty"`

	// ResourcesCount is the number of resources available from this server for
	// the current session, session-specific for the same reason as ToolsCount.
	ResourcesCount int `json:"resourcesCount,omitempty"`

	// PromptsCount is the number of prompts available from this server for the
	// current session, session-specific for the same reason as ToolsCount.
	PromptsCount int `json:"promptsCount,omitempty"`

	// ConnectedAt indicates when the current session connected to this server.
	// Only populated if there is an active session connection.
	ConnectedAt *time.Time `json:"connectedAt,omitempty"`

	// RegisteredBy is the authenticated subject that registered this server,
	// read from the RegisteredByAnnotation. Empty when the server was created
	// without an authenticated context (e.g. GitOps-applied CRs).
	RegisteredBy string `json:"registeredBy,omitempty"`

	// RegisteredByEmail is the email claim of the identity that registered
	// this server, read from the RegisteredByEmailAnnotation. Display metadata
	// only — RegisteredBy is the stable identifier. Empty when the token
	// carried no email claim.
	RegisteredByEmail string `json:"registeredByEmail,omitempty"`
}

// MCPServerManagerHandler defines the interface for MCP server management operations.
// This interface provides the core functionality for managing MCP server lifecycle,
// configuration, and tool availability. It also implements the ToolProvider interface
// to expose MCP server management capabilities as tools that can be called through
// the aggregator.
type MCPServerManagerHandler interface {
	// ListMCPServers returns information about all registered MCP servers.
	// This includes both configuration and runtime state information for each server.
	//
	// An error means the set could not be read. That is not the same as an
	// empty set, and a caller must not treat it as one.
	//
	// Returns:
	//   - []MCPServerInfo: Slice of server information (empty if no servers exist)
	//   - error: nil on success, or an error if the servers could not be listed
	ListMCPServers(ctx context.Context) ([]MCPServerInfo, error)

	// GetMCPServer retrieves detailed information about a specific MCP server.
	// This includes both configuration and runtime state for the requested server.
	//
	// The read reaches the definition source, so the caller's context bounds it.
	//
	// Args:
	//   - name: The unique name of the MCP server to retrieve
	//
	// Returns:
	//   - *MCPServerInfo: Server information, or nil if server not found
	//   - error: nil on success, or an error if the server could not be retrieved
	GetMCPServer(ctx context.Context, name string) (*MCPServerInfo, error)

	// ToolProvider interface for exposing MCP server management tools.
	// This allows MCP server operations to be performed through the aggregator
	// tool system, enabling programmatic and user-driven server management.
	ToolProvider
}

// MCPServerLifecycleAsCaller is the optional capability the registered
// MCPServer manager gains when writes-as-caller is enabled (issue #1057):
// lifecycle actions on MCPServer-backed services become CR spec writes
// performed with the caller's own identity — authorized by k8s RBAC and
// audited by the apiserver — instead of orchestrator mutations with muster's
// privilege. handled=false means the caller must fall back to the imperative
// path (flag off, or the name is a non-MCPServer service such as muster's own
// aggregator); it is always accompanied by a nil result and a nil error.
//
// The implementing adapter pins this interface at compile time so a signature
// drift cannot silently fail the type assertion and reopen the privileged
// imperative path.
type MCPServerLifecycleAsCaller interface {
	StartMCPServerAsCaller(ctx context.Context, name string) (result *CallToolResult, handled bool, err error)
	StopMCPServerAsCaller(ctx context.Context, name string) (result *CallToolResult, handled bool, err error)
	RestartMCPServerAsCaller(ctx context.Context, name string) (result *CallToolResult, handled bool, err error)
}

// ServiceDataUID is the service data key of an MCPServer service's
// Kubernetes UID (MCPServer.UID), absent in filesystem mode.
const ServiceDataUID = "uid"

// ServiceDataCreatedAt is the service data key of an MCPServer service's
// creation time (MCPServer.CreatedAt), absent in filesystem mode.
const ServiceDataCreatedAt = "createdAt"

// MCPServerClientCredentials is an OAuth client a caller hands
// core_mcpserver_create or core_mcpserver_update for
// spec.auth.authorizationServer. muster writes it to a Secret and never
// returns, logs or formats it: String and GoString redact it.
type MCPServerClientCredentials struct {
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret"`
}

// String redacts the credentials.
func (MCPServerClientCredentials) String() string { return "[redacted]" }

// GoString redacts the credentials.
func (MCPServerClientCredentials) GoString() string { return "[redacted]" }
