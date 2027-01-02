package config

import (
	"slices"
	"strings"

	"github.com/giantswarm/muster/v5/internal/toolset"
)

// MusterConfig is the top-level configuration structure for muster.
type MusterConfig struct {
	Aggregator     AggregatorConfig     `yaml:"aggregator"`
	Namespace      string               `yaml:"namespace,omitempty"`      // Namespace for MCPServer and Workflow discovery
	Kubernetes     bool                 `yaml:"kubernetes,omitempty"`     // Enable Kubernetes CRD mode (uses CRDs instead of filesystem)
	WritesAsCaller WritesAsCallerConfig `yaml:"writesAsCaller,omitempty"` // Caller-identity writes: kubernetesAudience override
	// CoreTools changes muster's own core_* tools by category
	// (CoreToolsConfig.Validate).
	CoreTools CoreToolsConfig `yaml:"coreTools,omitempty"`
	// MCPServerNamespaceSelector selects, in Kubernetes mode, the namespaces
	// besides Namespace whose MCPServer objects muster serves: unset, none
	// (the organization principals' namespaces are served whatever it says,
	// config.OrganizationNamespaces);
	// empty ({}), every namespace; otherwise the namespaces whose labels
	// match. Workflow objects, events and the broker's default Secret
	// namespace stay in Namespace. A server outside Namespace is keyed and
	// exposed with its namespace and gets no person's Dex identity and no
	// identity of muster (api.ValidateServerNamespace).
	MCPServerNamespaceSelector *LabelSelector `yaml:"mcpServerNamespaceSelector,omitempty"`
	// MCPServerNamespaceSelectors selects the same namespaces with a list of
	// label selectors, ORed: a namespace is served when at least one entry
	// selects it. Empty, none. An entry with no matchLabels and no
	// matchExpressions is refused, and so is setting both this list and
	// MCPServerNamespaceSelector (MCPServerNamespaces). The entries are
	// pointers so that a null entry stays in the list to be refused: yaml.v3
	// drops a null element of a slice of structs.
	MCPServerNamespaceSelectors []*LabelSelector `yaml:"mcpServerNamespaceSelectors,omitempty"`
	// PlatformNamespaces names, in Kubernetes mode, the namespaces whose
	// servers muster exposes without the namespace: the server slack in
	// public-agents exposes slack_send_message as x_slack_send_message, as a
	// server of Namespace would, though its key stays "public-agents/slack".
	// It changes the names only: a namespace selector or an organization
	// principal still decides whether muster serves the namespace's
	// MCPServers, and such a server still gets no person's Dex identity. A
	// server here that would share an exposed name with a server of
	// Namespace, or that takes an organization namespace's prefix, is refused
	// (Failed) while that one exists (api.ShadowingServer). Names, not a label selector: a label change must
	// not rename tools. Startup fails on Namespace itself and on the
	// namespace of an organization principal (ValidatePlatformNamespaces).
	PlatformNamespaces []string `yaml:"platformNamespaces,omitempty"`
	// MCPServerSelector selects, by their labels, the MCPServer objects
	// muster serves in Namespace and in the selected namespaces: unset, every
	// one.
	MCPServerSelector *LabelSelector `yaml:"mcpServerSelector,omitempty"`
	// ToolsetPresets are the installation's toolset presets (chart value
	// muster.toolsetPresets): named selections of the catalogue an agent's
	// X-Muster-Toolset header can reference as preset:<name>. read-only, none
	// and full are built in and cannot be redefined here; startup fails on a
	// preset that tries, on a malformed rule, or on a composition that names
	// an unknown preset.
	ToolsetPresets toolset.PresetsConfig `yaml:"toolsetPresets,omitempty"`
	// SecretBinding names the Secrets muster never reads for an MCPServer
	// (spec.headersFrom and the clientCredentialsSecretRef of its auth).
	SecretBinding SecretBindingConfig `yaml:"secretBinding,omitempty"`

	// Approval configures the round trip of calls whose effective approval
	// is Ask. It lives outside the aggregator section, so
	// core_config_update_aggregator cannot change it.
	Approval ApprovalConfig `yaml:"approval,omitempty"`

	// Governance is the governance configuration: the mode and the servers
	// whose tools the floors and governed entries name. muster reads it once
	// at start; without it the governed entries apply. It lives outside the
	// aggregator section, so core_config_update_aggregator cannot change it.
	Governance *GovernanceConfig `yaml:"governance,omitempty"`

	// Postgres is muster's database: it keeps every Workflow run, so runs
	// outlive a restart and move between replicas. Without it, runs are
	// kept in memory by the one replica that runs them.
	Postgres DatabaseConfig `yaml:"postgres,omitempty"`
	// WorkflowRuns configures how muster keeps Workflow runs.
	WorkflowRuns WorkflowRunsConfig `yaml:"workflowRuns,omitempty"`

	// Outbound configures the calls muster makes for MCPServers outside
	// its namespace (organizations' connectors). It lives outside the
	// aggregator section, so core_config_update_aggregator cannot change it.
	Outbound OutboundConfig `yaml:"outbound,omitempty"`
}

// OutboundConfig configures the guarded transport of the destinations
// organizations choose: their MCPServers' endpoints and everything that
// follows from them (protected resource and authorization server metadata,
// registration, token and revocation endpoints). Those calls refuse internal
// addresses after name resolution, use the proxy of HTTPS_PROXY, HTTP_PROXY
// and NO_PROXY, and send only https. Read once at start.
type OutboundConfig struct {
	// PrivateHosts are the installation's exceptions: hostnames of
	// organization destinations that may resolve to RFC 1918 and RFC 4193
	// addresses and may be reached over plain http. Loopback, link-local and
	// unspecified addresses stay refused. Exact hostnames, no port, no
	// wildcard. A plain hostname holds for every guarded namespace; an entry
	// {host, namespaces} for the servers of those namespaces only
	// (PrivateHost). An MCPServer's writer cannot add to it.
	PrivateHosts []PrivateHost `yaml:"privateHosts,omitempty"`

	// InterceptingProxyCAFile is the path of the PEM-encoded CA of a
	// TLS-intercepting proxy. It is an explicit opt-in: such a proxy
	// decrypts the traffic and sees every credential muster sends through
	// it. Without it, an intercepting proxy fails certificate verification.
	InterceptingProxyCAFile string `yaml:"interceptingProxyCAFile,omitempty"`
}

// ApprovalConfig configures the approval round trip.
type ApprovalConfig struct {
	// TTL is how long a pending approval can be decided and used, a Go
	// duration (default "5m", at most "30m").
	TTL string `yaml:"ttl,omitempty"`
	// LastObservedMaxAge is the oldest a server's last observed definition
	// may be and still decide a call while the API server cannot be reached,
	// a Go duration (default "30m", at most "1h"). Older, the call is
	// refused as "approval settings unavailable".
	LastObservedMaxAge string `yaml:"lastObservedMaxAge,omitempty"`
	// Installation names the installation on the approval page.
	Installation string `yaml:"installation,omitempty"`
	// TrustedClients are the OAuth client ids (a token's azp, else its single
	// audience) muster trusts to act on a person's approvals with the
	// person's own bearer: ask for sign-in handoff tickets (POST
	// /handoff-tickets) and show and decide the person's pending approvals
	// inline (GET /approvals/{id} with a bearer, POST
	// /approvals/{id}/decision). The portal's own client only. Empty (the
	// default): muster trusts none, and approvals are decided on its page
	// only. Never list a client an agent or a CLI signs in through: holding
	// the person's bearer would then be enough to approve.
	TrustedClients []string `yaml:"trustedClients,omitempty"`
	// HandoffClients is the earlier name of TrustedClients, still read:
	// its ids are trusted too.
	//
	// Deprecated: use TrustedClients.
	HandoffClients []string `yaml:"handoffClients,omitempty"`
}

// TrustedClientIDs returns the trusted clients: trustedClients and the
// deprecated handoffClients, each id once.
func (c ApprovalConfig) TrustedClientIDs() []string {
	var ids []string
	for _, id := range append(append([]string{}, c.TrustedClients...), c.HandoffClients...) {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// GovernanceConfig is muster's governance configuration, rendered by the
// platform chart from its governance value.
type GovernanceConfig struct {
	// Mode is "trusted" or "governed". Governed asks agent callers before
	// every tool of a governed server that is not on its safe list, and
	// before every core tool that is not one of muster's reads. Any other
	// value counts as governed.
	Mode string `yaml:"mode"`
	// GovernedServers names the governed servers: each by its server key,
	// with an optional role (which floors hold on it, in both modes) and a
	// safe list (the tools agents call on it unasked on Governed).
	GovernedServers []GovernedServerConfig `yaml:"governedServers,omitempty"`
	// RoleFloors adds floors: role name -> tool names that ask agents in
	// both modes on a governed server of that role (and, on Governed, on
	// every governed server). Added to muster's built-in roles and floors,
	// never in place of them; a role named here that is not built in is a
	// role a governed server may have.
	RoleFloors map[string][]string `yaml:"roleFloors,omitempty"`
	// Servers is a removed shape (server keys per role). muster refuses to
	// start when it is set, so a configuration written for it is not
	// silently ungoverned.
	Servers any `yaml:"servers,omitempty"`
}

// GovernedServerConfig is one governed server.
type GovernedServerConfig struct {
	// Server is the server key (name, or namespace/name outside muster's
	// namespace).
	Server string `yaml:"server"`
	// Role is a built-in role (agentManager, connectorManager,
	// sessionManager, modelManager, clusterManager, vmManager,
	// workspaceManager, toolchainManager, skillManager, infrastructure) or
	// one declared in RoleFloors; empty for a server without floors.
	Role string `yaml:"role,omitempty"`
	// Safe lists the server's own tool names agents call unasked on
	// Governed: reads only.
	Safe []string `yaml:"safe,omitempty"`
}

// SecretBindingConfig names the Secrets an MCPServer may never have muster
// read and send. Which Secrets an MCPServer's writer may name at all is the
// chart's admission policy: those the writer may get. A change takes effect
// at muster's restart.
type SecretBindingConfig struct {
	// ProtectedSecrets are Secrets of muster's namespace no MCPServer may
	// read: muster's own (the chart lists those it mounts). The organization
	// principals' client Secrets are protected too, listed here or not. Other
	// Secrets muster's configuration names (provider Apps, broker targets and
	// clients) are not protected: an MCPServer may share one.
	ProtectedSecrets []string `yaml:"protectedSecrets,omitempty"`
	// AdmissionPolicyBinding names the ValidatingAdmissionPolicyBinding of
	// the chart's policy on Secret references. In Kubernetes mode muster
	// reads no Secret for an MCPServer unless that binding denies for every
	// MCPServer and its policy exists and fails closed; when empty, it reads
	// none.
	AdmissionPolicyBinding string `yaml:"admissionPolicyBinding,omitempty"`
}

// WritesAsCallerConfig configures caller-identity writes. In Kubernetes mode,
// session-initiated MCPServer spec mutations (create/update/delete and
// CR-driven lifecycle) are always written against the Kubernetes API with the
// caller's own dex id_token as the bearer, so the apiserver authenticates the
// real user, k8s RBAC authorizes the write, and the audit log records the
// true subject. Muster's own controllers (status reconciliation, service
// registration, startup sync) keep using the ServiceAccount client. In
// filesystem mode there is no apiserver and mutations write through the local
// client.
type WritesAsCallerConfig struct {
	// KubernetesAudience is the audience the session's dex id_token must carry
	// to be accepted by the local kube-apiserver (requested via the login scope
	// set's cross-client audience mechanism). Defaults to
	// "dex-k8s-authenticator". A session token without this audience gets an
	// actionable re-login error instead of a generic apiserver 401.
	KubernetesAudience string `yaml:"kubernetesAudience,omitempty"`
}

// MCPServerType defines the type of MCP server.
type MCPServerType string

const (
	MCPServerTypeStdio          MCPServerType = "stdio"
	MCPServerTypeStreamableHTTP MCPServerType = "streamable-http"
	MCPServerTypeSSE            MCPServerType = "sse"
)

const (
	// MCPTransportStreamableHTTP is the streamable HTTP transport.
	MCPTransportStreamableHTTP = "streamable-http"
	// MCPTransportSSE is the Server-Sent Events transport.
	MCPTransportSSE = "sse"
	// MCPTransportStdio is the standard I/O transport.
	MCPTransportStdio = "stdio"
)

// Use MCPServerDefinition from mcpserver package to avoid duplication

// AggregatorConfig defines the configuration for the MCP aggregator service.
type AggregatorConfig struct {
	Port         int    `yaml:"port,omitempty"`         // Port for the aggregator SSE endpoint (default: 8080)
	Host         string `yaml:"host,omitempty"`         // Host to bind to (default: localhost)
	Transport    string `yaml:"transport,omitempty"`    // Transport to use (default: streamable-http)
	MusterPrefix string `yaml:"musterPrefix,omitempty"` // Pre-prefix for all tools (default: "x")

	// ServerReadyWait bounds how long a request waits for the session's MCP
	// servers to be ready before it answers with what is ready, as a Go
	// duration. Empty is DefaultServerReadyWait; "0" waits without a bound.
	ServerReadyWait string `yaml:"serverReadyWait,omitempty"`

	// OAuth contains all OAuth-related configuration with explicit mcpClient/server roles.
	// - oauth.mcpClient: muster as OAuth client/proxy for authenticating TO remote MCP servers
	// - oauth.server: muster as OAuth resource server for protecting ITSELF
	OAuth OAuthConfig `yaml:"oauth,omitempty"`

	// Admin exposes a web UI for listing and managing sessions on a separate
	// HTTP listener. Disabled by default. Every request to it carries the
	// admin token read from Admin.TokenFile.
	Admin AdminConfig `yaml:"admin,omitempty"`

	// CredentialProvider serves Substrate's CredentialProvider.FetchSecret to
	// the egress gateway: a workspace Session's git and gh requests get the
	// access token of the person the Session is bound to. Disabled by default.
	CredentialProvider CredentialProviderConfig `yaml:"credentialProvider,omitempty"`

	// ProviderApps are the OAuth Apps of the provider instances a person
	// grants once in muster, apart from any MCPServer: a GitHub App, a GitLab
	// OAuth application, one per instance. core_auth_login app=<name> starts a
	// grant, core_auth_logout app=<name> drops and revokes it. An MCPServer
	// names the Apps whose grants it receives (spec.auth.providerApps), and the
	// credential provider releases them to the egress gateway (each App is
	// releasable under its name, with its git user).
	ProviderApps []ProviderAppConfig `yaml:"providerApps,omitempty"`
}

// ProviderAppConfig is one provider instance's OAuth App. Its grants belong to
// the person (grantScope subject) and are filed under Issuer, as the grants of
// an MCPServer pinned to the same issuer: an App that takes over such a pin
// finds the grants people already hold.
type ProviderAppConfig struct {
	// Name is the provider instance, the name core_auth_login, an MCPServer's
	// spec.auth.providerApps and the credential URI use: lower-case letters,
	// digits and dashes. Required.
	Name string `yaml:"name"`

	// Issuer is the authorization server's issuer URL, the key the grants are
	// filed under. Without endpoints muster discovers the server from it.
	// Required.
	Issuer string `yaml:"issuer"`

	// AuthorizationEndpoint and TokenEndpoint pin the endpoints of an
	// authorization server that publishes no discovery document (GitHub).
	// Set together or not at all.
	AuthorizationEndpoint string `yaml:"authorizationEndpoint,omitempty"`
	TokenEndpoint         string `yaml:"tokenEndpoint,omitempty"`

	// ExpectedIssuer is the RFC 9207 iss the callback must carry when it
	// differs from Issuer. Needs the endpoints.
	ExpectedIssuer string `yaml:"expectedIssuer,omitempty"`

	// RevocationEndpoint is the RFC 7009 endpoint a disconnect revokes the
	// grant at. Default: the discovered metadata's.
	RevocationEndpoint string `yaml:"revocationEndpoint,omitempty"`

	// ClientCredentialsSecretRef is the Secret holding the App's client,
	// registered out of band. Its namespace defaults to muster's.
	ClientCredentialsSecretRef *BrokerSecretRefConfig `yaml:"clientCredentialsSecretRef,omitempty"`

	// ClientID is a public client (one without a secret) the App signs in
	// and refreshes as, instead of ClientCredentialsSecretRef. Default for
	// flow chatgptDeviceCode: the Codex CLI's client.
	ClientID string `yaml:"clientID,omitempty"`

	// Flow is how a person signs in: empty for the browser authorization
	// code flow, ProviderAppFlowChatGPTDeviceCode for OpenAI's device-code
	// sign-in to ChatGPT, whose code the person enters at OpenAI.
	Flow string `yaml:"flow,omitempty"`

	// Scopes is the space-separated scope requested at sign-in.
	Scopes string `yaml:"scopes,omitempty"`

	// GitUser is the user name sent with the App's token for git (default
	// "x-access-token", GitHub's; "oauth2" for GitLab).
	GitUser string `yaml:"gitUser,omitempty"`

	// ServerURLs are the MCP server URLs (spec.url) a person's grant of the
	// App may be sent to, as the access token in Authorization, by an
	// MCPServer that names the App in spec.auth.grantApp. Each is listed and
	// compared as principalAudiences[].urls are (normalizeServerURL). The
	// platform sets it in muster's configuration, which no one who writes
	// MCPServers in an organization's namespace can change: without it, such
	// a writer could have muster send people's grants to a URL of their
	// choice. Empty: no MCPServer receives the App's grant in Authorization.
	ServerURLs []string `yaml:"serverURLs,omitempty"`
}

// CredentialProviderConfig configures muster as a credential provider of
// Substrate's egress gateway and the Session bindings it answers from.
//
// The gateway calls FetchSecret over mutual TLS on a listener of its own with
// a credential URI ate-secret://<Authority>/<provider>/<git|api> and the
// SPIFFE id of the sandbox actor it verified. muster answers the current
// access token of the person the actor is bound to (PUT /session-bindings on
// the authenticated port, called as the person), for a provider on the
// Releasable list only. The refresh token never leaves muster.
type CredentialProviderConfig struct {
	// Enabled starts the FetchSecret listener and the /session-bindings
	// endpoints. Default: false.
	Enabled bool `yaml:"enabled,omitempty"`

	// ListenAddress is the gRPC listen address (default ":50051").
	ListenAddress string `yaml:"listenAddress,omitempty"`

	// ServerCredBundle is a PEM file holding the serving key and certificate
	// chain (Substrate's servicedns.podcert.ate.dev credential bundle). It is
	// re-read when it changes, so a rotated pod certificate is picked up.
	ServerCredBundle string `yaml:"serverCredBundle,omitempty"`

	// ClientCAFile is the CA bundle the gateway's client certificate must
	// chain to (Substrate's podidentity.podcert.ate.dev trust bundle).
	ClientCAFile string `yaml:"clientCAFile,omitempty"`

	// GatewayIdentity is the egress gateway's SPIFFE id, the only caller
	// answered: spiffe://cluster.local/ns/<ns>/sa/<release>-atenet-egress.
	GatewayIdentity string `yaml:"gatewayIdentity,omitempty"`

	// Authority is the credential URI authority muster answers
	// (default "muster.giantswarm.io").
	Authority string `yaml:"authority,omitempty"`

	// BindingTTL is how long a Session binding lives without use: the
	// platform's Session idle TTL. Every answered fetch and every bind
	// restarts it. Default: 336h (14 days). Format: Go duration.
	BindingTTL string `yaml:"bindingTTL,omitempty"`

	// Releasable maps a provider instance, the first path segment of the
	// credential URI, to the issuer its grant is filed under (the MCPServer's
	// authorizationServer.issuer, pinned with grantScope: subject). Only these
	// grants are ever answered: the workspace App, never the login App.
	// Example: {github: https://github.com/apps/giantswarm-workspaces}
	Releasable map[string]string `yaml:"releasable,omitempty"`

	// GitUsers maps a Releasable provider instance to the user name sent
	// with its token for git (default "x-access-token", GitHub's). A GitLab
	// instance takes "oauth2", the only login GitLab accepts an OAuth access
	// token with. Example: {gitlab: oauth2}
	GitUsers map[string]string `yaml:"gitUsers,omitempty"`

	// ActorBearer lets a bound Session's sandbox call muster itself as its
	// person, with no credential in the sandbox. Disabled by default.
	ActorBearer ActorBearerConfig `yaml:"actorBearer,omitempty"`

	// SessionBindings places the session bindings API (PUT and DELETE
	// /session-bindings, PATCH /session-bindings/grants): everything only
	// agent-manager calls, on a listener of its own so a network policy can
	// admit agent-manager alone.
	SessionBindings SessionBindingsConfig `yaml:"sessionBindings,omitempty"`

	// LocalRunners lets a person's own runner on their machine, which runs a
	// Session's sandbox there and adds the person's token to its git and gh
	// requests as the egress gateway does in the cluster, fetch that token on
	// the aggregator's port (POST /local-runner/credentials). Off unless it
	// names a client.
	LocalRunners LocalRunnersConfig `yaml:"localRunners,omitempty"`
}

// LocalRunnersConfig names the sign-ins of people's local runners.
type LocalRunnersConfig struct {
	// Clients are the OAuth clients of the identity provider muster signs
	// people in with (Dex) that local runners sign in through. A request whose
	// bearer is such a client's ID token, issued for muster's audience
	// (azp the client, aud listing a trusted audience), fetches the grants of
	// the person it names. Example: [beekeeper-runner]
	Clients []string `yaml:"clients,omitempty"`
}

// DefaultSessionBindingsAddress is where the session bindings API listens
// unless configured.
const DefaultSessionBindingsAddress = ":8091"

// SessionBindingsConfig places the session bindings API.
type SessionBindingsConfig struct {
	// ListenAddress is the HTTP listen address of the session bindings API
	// (default ":8091"); "-" serves it on no listener of its own.
	ListenAddress string `yaml:"listenAddress,omitempty"`

	// OnMainPort also serves it on the aggregator's port, where it was
	// before it had its own listener. Deprecated: a network policy cannot
	// tell it from /mcp there. Default: true, so an upgrade keeps working
	// until the caller moves to the new port.
	OnMainPort *bool `yaml:"onMainPort,omitempty"`
}

// Address returns the listen address, "" for none.
func (c SessionBindingsConfig) Address() string {
	switch c.ListenAddress {
	case "":
		return DefaultSessionBindingsAddress
	case "-":
		return ""
	}
	return c.ListenAddress
}

// MainPort reports whether the API is also served on the aggregator's port.
func (c SessionBindingsConfig) MainPort() bool {
	return c.OnMainPort == nil || *c.OnMainPort
}

// ActorBearerConfig accepts Substrate's actor JWT, which the egress gateway
// injects on the muster host, as the bearer of an MCP request. muster verifies
// it against Substrate's actor-JWT issuer and serves the request as the person
// the actor is bound to. Only a binding that lists the reserved provider
// "muster" is accepted; FetchSecret never releases it.
type ActorBearerConfig struct {
	// Enabled accepts actor JWTs on /mcp, /sse and /message and lets a
	// binding list the provider "muster". Default: false.
	Enabled bool `yaml:"enabled,omitempty"`

	// Issuer is the iss of Substrate's actor JWTs (ate-api's
	// --actor-jwt-issuer, https://idp.<namespace>.svc by default). Required.
	Issuer string `yaml:"issuer,omitempty"`

	// JwksURL is the key set the JWTs are verified with
	// (default <issuer>/openid/v1/jwks, where Substrate serves it).
	JwksURL string `yaml:"jwksUrl,omitempty"`

	// Audience is the aud the gateway's rule binds the actor JWT to for the
	// muster host. Required: a JWT minted for another host is refused.
	Audience string `yaml:"audience,omitempty"`

	// CAFile is a PEM bundle the key set endpoint's certificate must chain
	// to, added to the system roots (Substrate's in-cluster CA).
	CAFile string `yaml:"caFile,omitempty"`

	// AllowPrivateIPJWKSHosts lists the key set hosts that may resolve to a
	// private address, as an in-cluster Service does.
	AllowPrivateIPJWKSHosts []string `yaml:"allowPrivateIPJWKSHosts,omitempty"`
}

// AdminConfig defines the configuration for the admin web UI.
//
// The admin surface exposes session management (list, inspect, delete) on a
// dedicated HTTP listener. Every request carries a shared admin token, read
// from TokenFile, and names an allowed host in its Host header.
type AdminConfig struct {
	// Enabled controls whether the admin listener is started. Default: false.
	Enabled bool `yaml:"enabled,omitempty"`

	// Port is the TCP port for the admin listener (default: 9999).
	Port int `yaml:"port,omitempty"`

	// BindAddress is the interface to bind to (default: "127.0.0.1").
	BindAddress string `yaml:"bindAddress,omitempty"`

	// TokenFile is the path of a file holding the shared admin token, such as
	// a key of a mounted Kubernetes Secret. Required when Enabled: muster
	// refuses to start without it. Surrounding whitespace is ignored.
	TokenFile string `yaml:"tokenFile,omitempty"`

	// AllowedHosts lists the host names, besides localhost, 127.0.0.1 and
	// ::1, that a request may name in its Host header (any port). Needed only
	// when the listener is reached under another name, such as a Service.
	AllowedHosts []string `yaml:"allowedHosts,omitempty"`
}

// OAuthConfig consolidates all OAuth-related configuration with explicit mcpClient/server roles.
// This structure clearly separates the two distinct OAuth roles that muster can play:
//   - MCPClient: when muster authenticates TO remote MCP servers on behalf of users
//   - Server: when muster protects ITSELF and requires clients to authenticate
type OAuthConfig struct {
	// MCPClient configuration for remote MCP server authentication (muster as OAuth proxy).
	// When enabled, muster acts as an OAuth client proxy, handling authentication
	// flows on behalf of users without exposing tokens to the Muster Agent.
	MCPClient OAuthMCPClientConfig `yaml:"mcpClient,omitempty"`

	// Server configuration for protecting the Muster Server itself.
	// When enabled, muster acts as an OAuth Resource Server, requiring valid
	// access tokens from clients (e.g., Muster Agent) to access protected endpoints.
	Server OAuthServerConfig `yaml:"server,omitempty"`
}

// OAuthMCPClientConfig defines the OAuth client/proxy configuration for remote MCP server authentication.
// When enabled, the Muster Server acts as an OAuth client proxy, handling authentication
// flows on behalf of users without exposing tokens to the Muster Agent.
type OAuthMCPClientConfig struct {
	// Enabled controls whether OAuth MCP client/proxy functionality is active.
	// When false, remote MCP servers requiring auth will return errors.
	Enabled bool `yaml:"enabled,omitempty"`

	// PublicURL is the publicly accessible URL of the Muster Server.
	// This is used to construct OAuth callback URLs (e.g., https://muster.example.com).
	// Required when OAuth MCP client is enabled.
	PublicURL string `yaml:"publicUrl,omitempty"`

	// ClientID is the OAuth client identifier.
	// This should be the URL of the Client ID Metadata Document (CIMD).
	// If not set and PublicURL is set, the ClientID will be auto-derived as
	// {PublicURL}/.well-known/oauth-client.json and muster will serve the CIMD itself.
	ClientID string `yaml:"clientId,omitempty"`

	// CallbackPath is the path for the OAuth proxy callback endpoint (default: "/oauth/proxy/callback").
	// This is used when muster authenticates with remote MCP servers.
	// NOTE: This MUST be different from the OAuth server callback (/oauth/callback) to avoid conflicts.
	CallbackPath string `yaml:"callbackPath,omitempty"`

	// CIMD contains Client ID Metadata Document configuration.
	// Muster can serve its own CIMD when acting as an OAuth client for MCP servers.
	CIMD OAuthCIMDConfig `yaml:"cimd,omitempty"`

	// PostLoginRedirectAllowlist enables the optional "redirect" query
	// parameter on the OAuth proxy start endpoint. Each entry is an absolute
	// http(s) URL prefix; a caller-supplied redirect target is accepted only
	// when its scheme and host match an entry exactly and its path extends
	// the entry's path at a segment boundary; targets containing dot
	// segments are rejected (the target's query is unconstrained). Host
	// matching is port-exact: an entry without a port matches only targets
	// without a port. After a successful callback the browser is redirected
	// to the accepted target with the connected server's name appended as a
	// "server" query parameter (overwriting any "server" the caller set),
	// instead of the static success page. This lets a front-end
	// (e.g. a chat gateway) observe login completion for the flows it
	// initiated without affecting other clients of the same muster. Empty
	// (default) rejects all redirect requests; invalid entries are ignored
	// with a warning. Failed callbacks always render the error page.
	PostLoginRedirectAllowlist []string `yaml:"postLoginRedirectAllowlist,omitempty"`

	// TokenExchange configures the RFC 8693 token-exchange client muster uses
	// for MCPServers with spec.auth.tokenExchange (a remote cluster's Dex).
	TokenExchange OAuthTokenExchangeClientConfig `yaml:"tokenExchange,omitempty"`

	// ClientAssertionKeyVersion selects the client assertion signing key muster
	// derives from oauth.server.encryptionKey; 0 means 1. Muster signs with this
	// version and also publishes the next one, so raising it rotates the key
	// without refusals.
	ClientAssertionKeyVersion uint `yaml:"clientAssertionKeyVersion,omitempty"`

	// ExtraCAFile mirrors the process-level --extra-ca-file flag for the
	// OAuth/token-exchange layer's internal-deployment heuristic. When set,
	// the token-exchange HTTP client allows resolution to private IP ranges
	// (e.g. in-cluster Dex via .svc.cluster.local).
	// Not part of any user-facing config; populated by the serve command.
	ExtraCAFile string `yaml:"-"`

	// ServesOtherNamespaces is set when muster serves MCPServer objects of
	// other namespaces (mcpServerNamespaceSelector,
	// mcpServerNamespaceSelectors or organizationPrincipals in Kubernetes
	// mode): their servers sign in through the namespace callbacks. Populated at wiring
	// time, never from YAML.
	ServesOtherNamespaces bool `yaml:"-"`
}

// OAuthTokenExchangeClientConfig configures the outbound RFC 8693
// token-exchange client (MCPServer spec.auth.tokenExchange).
type OAuthTokenExchangeClientConfig struct {
	// AllowPrivateIP lets every token endpoint (dexTokenEndpoint) resolve to
	// any private, loopback or link-local address. Implied by --extra-ca-file
	// (in-cluster TLS endpoints). It overrides
	// AllowPrivateIPTokenEndpointHosts.
	//
	// Deprecated: list the hosts in AllowPrivateIPTokenEndpointHosts. Setting
	// it logs a startup warning.
	AllowPrivateIP bool `yaml:"allowPrivateIP,omitempty"`

	// AllowPrivateIPTokenEndpointHosts lists the token endpoint hostnames
	// that may resolve to RFC 1918 and RFC 4193 addresses: a Dex behind an
	// internal-only load balancer, as on a private management cluster. ID-JAG
	// needs no entry for muster's own Dex or the MCP server.
	// Loopback, link-local and unspecified addresses stay refused, and every
	// other host keeps the SSRF guard. Hosts match exactly (no port, no
	// wildcard), case-insensitively. With --extra-ca-file the listed hosts
	// also trust that CA; with --extra-ca-file and no host listed every token
	// endpoint may resolve to any private address.
	AllowPrivateIPTokenEndpointHosts []string `yaml:"allowPrivateIPTokenEndpointHosts,omitempty"`
}

// OAuthCIMDConfig contains Client ID Metadata Document configuration.
type OAuthCIMDConfig struct {
	// Path is the path for serving the Client ID Metadata Document (default: "/.well-known/oauth-client.json").
	// Muster will serve the CIMD at this path when OAuth MCP client is enabled and PublicURL is set.
	Path string `yaml:"path,omitempty"`

	// Scopes is the OAuth scopes to advertise in the self-hosted CIMD.
	// This determines what API scopes downstream MCP servers can use when muster
	// forwards tokens via SSO. Default: "openid profile email offline_access".
	// Operators can add additional scopes (e.g., Google API scopes) as needed.
	// Format: space-separated list of scope strings.
	Scopes string `yaml:"scopes,omitempty"`
}

// GetEffectiveClientID returns the effective OAuth client ID.
// If ClientID is explicitly set, it is returned as-is.
// If ClientID is empty but PublicURL is set, returns the self-hosted CIMD URL.
// Otherwise, returns empty string (OAuth proxy requires publicUrl to function).
func (c *OAuthMCPClientConfig) GetEffectiveClientID() string {
	if c.ClientID != "" {
		return c.ClientID
	}

	// Auto-derive from PublicURL if set
	if c.PublicURL != "" {
		cimdPath := c.CIMD.Path
		if cimdPath == "" {
			cimdPath = DefaultOAuthCIMDPath
		}
		return strings.TrimSuffix(c.PublicURL, "/") + cimdPath
	}

	// No publicUrl means OAuth proxy won't work - return empty
	return ""
}

// ShouldServeCIMD returns true if muster should serve its own CIMD.
// This is the case when OAuth MCP client is enabled, PublicURL is set, and ClientID
// is either empty or matches the auto-derived CIMD URL.
func (c *OAuthMCPClientConfig) ShouldServeCIMD() bool {
	if !c.Enabled || c.PublicURL == "" {
		return false
	}

	// If ClientID is not set, we should serve our own CIMD
	if c.ClientID == "" {
		return true
	}

	// If ClientID matches what we would auto-generate, serve our own CIMD
	cimdPath := c.CIMD.Path
	if cimdPath == "" {
		cimdPath = DefaultOAuthCIMDPath
	}
	autoClientID := strings.TrimSuffix(c.PublicURL, "/") + cimdPath
	return c.ClientID == autoClientID
}

// GetClientAssertionKeyVersion returns the version of the derived client
// assertion signing key, at least 1.
func (c *OAuthMCPClientConfig) GetClientAssertionKeyVersion() uint {
	return max(c.ClientAssertionKeyVersion, 1)
}

// GetIDJAGCIMDClientID returns the URL of muster's ID-JAG Client ID Metadata
// Document, its default client ID at Resource Authorization Servers. It is empty
// without a public URL.
func (c *OAuthMCPClientConfig) GetIDJAGCIMDClientID() string {
	if !c.Enabled || c.PublicURL == "" {
		return ""
	}
	return strings.TrimSuffix(c.PublicURL, "/") + DefaultOAuthIDJAGCIMDPath
}

// GetCIMDPath returns the path for serving the CIMD.
func (c *OAuthMCPClientConfig) GetCIMDPath() string {
	if c.CIMD.Path != "" {
		return c.CIMD.Path
	}
	return DefaultOAuthCIMDPath
}

// GetCIMDScopes returns the OAuth scopes to advertise in the CIMD.
// If not set, returns the default scopes: "openid profile email offline_access".
func (c *OAuthMCPClientConfig) GetCIMDScopes() string {
	if c.CIMD.Scopes != "" {
		return c.CIMD.Scopes
	}
	return DefaultOAuthCIMDScopes
}

// GetRedirectURI returns the full redirect URI for OAuth proxy callbacks.
// This is where remote MCP server IdPs will redirect after authentication.
func (c *OAuthMCPClientConfig) GetRedirectURI() string {
	callbackPath := c.CallbackPath
	if callbackPath == "" {
		callbackPath = DefaultOAuthProxyCallbackPath
	}
	return strings.TrimSuffix(c.PublicURL, "/") + callbackPath
}

// OAuthServerConfig defines the OAuth server configuration for protecting the Muster Server.
// When enabled, the Muster Server acts as an OAuth Resource Server, requiring valid
// access tokens from clients (e.g., Muster Agent) to access protected endpoints.
// This implements ADR 005 (OAuth Protection for Muster Server).
type OAuthServerConfig struct {
	// Enabled controls whether OAuth server protection is active.
	// When true, all MCP endpoints require valid OAuth tokens.
	Enabled bool `yaml:"enabled,omitempty"`

	// BaseURL is the publicly accessible base URL of the Muster Server.
	// This is used as the OAuth issuer URL (e.g., https://muster.example.com).
	// Required when OAuth server is enabled.
	BaseURL string `yaml:"baseUrl,omitempty"`

	// Provider specifies the OAuth provider to use: "dex" or "google".
	// Default: "dex"
	Provider string `yaml:"provider,omitempty"`

	// Dex configuration (used when Provider is "dex")
	Dex DexConfig `yaml:"dex,omitempty"`

	// Google configuration (used when Provider is "google")
	Google GoogleConfig `yaml:"google,omitempty"`

	// Storage configuration for OAuth tokens and client registrations.
	Storage OAuthStorageConfig `yaml:"storage,omitempty"`

	// InitialAccessToken authorizes dynamic client registration (RFC 7591).
	InitialAccessToken string `yaml:"initialAccessToken,omitempty"`

	// InitialAccessTokenFile contains the initial access token.
	InitialAccessTokenFile string `yaml:"initialAccessTokenFile,omitempty"`

	// RegistrationToken accepts the deprecated registrationToken key.
	// Use InitialAccessToken instead.
	RegistrationToken string `yaml:"registrationToken,omitempty"`

	// RegistrationTokenFile accepts the deprecated registrationTokenFile key.
	// Use InitialAccessTokenFile instead.
	RegistrationTokenFile string `yaml:"registrationTokenFile,omitempty"`

	// AllowPublicClientRegistration allows unauthenticated dynamic client registration.
	// WARNING: This can lead to DoS attacks. Default: false.
	AllowPublicClientRegistration bool `yaml:"allowPublicClientRegistration,omitempty"`

	// EnableClientManagementEndpoint enables authenticated RFC 7592 client management.
	EnableClientManagementEndpoint bool `yaml:"enableClientManagementEndpoint,omitempty"`

	// EncryptionKey is the AES-256 key for encrypting tokens at rest (32 bytes, base64-encoded).
	// muster also derives the key that seals its requestState from it, so
	// every replica needs the same one. Required for production deployments.
	// For production, use EncryptionKeyFile instead to avoid secrets in config files.
	EncryptionKey string `yaml:"encryptionKey,omitempty"`

	// EncryptionKeyFile is the path to a file containing the encryption key.
	// This is the recommended way to provide secrets in production deployments.
	EncryptionKeyFile string `yaml:"encryptionKeyFile,omitempty"`

	// TrustedPublicRegistrationSchemes lists URI schemes allowed for unauthenticated
	// client registration. Enables Cursor/VSCode without registration tokens.
	// Example: ["cursor", "vscode"]
	TrustedPublicRegistrationSchemes []string `yaml:"trustedPublicRegistrationSchemes,omitempty"`

	// TrustedPublicRegistrationRedirectURIs lists fully-qualified HTTPS redirect URIs
	// allowed to register without an InitialAccessToken. Matching is exact after
	// RFC 3986 normalization. Enables SaaS MCP clients that cannot send a DCR token.
	// Example: ["https://claude.ai/api/mcp/auth_callback"]
	TrustedPublicRegistrationRedirectURIs []string `yaml:"trustedPublicRegistrationRedirectURIs,omitempty"`

	// EnableCIMD enables Client ID Metadata Documents per MCP 2025-11-25 spec.
	// Default: true
	EnableCIMD bool `yaml:"enableCIMD,omitempty"`

	// AllowPrivateIPClientMetadata lets a CIMD client_id URL (the Client ID
	// Metadata Document a client self-hosts) resolve to a private, loopback or
	// link-local address. Needed where the platform's own hostnames resolve to
	// an internal load balancer (a management cluster reachable only over VPN):
	// without it the SSRF guard rejects such a client with
	// "client_id metadata URL resolves to private/internal IP address".
	// Reduces SSRF protection for CIMD fetches; mcp-oauth logs a startup
	// warning when set. PKCE and redirect-URI checks are unchanged.
	// Default: false
	//
	// Deprecated: pin the clients in PreRegisteredClientMetadata. Setting it
	// logs a startup warning.
	AllowPrivateIPClientMetadata bool `yaml:"allowPrivateIPClientMetadata,omitempty"`

	// AllowPrivateIPClientMetadataHosts is the host-scoped alternative to
	// AllowPrivateIPClientMetadata: a CIMD client_id URL may resolve to an
	// RFC 1918 or RFC 4193 address only when its hostname is listed (exact
	// match, no port, no wildcard); loopback and link-local stay refused, and
	// every other host keeps the SSRF guard, at validation and at connection
	// time. Default: empty
	//
	// Deprecated: pin the clients in PreRegisteredClientMetadata; a pinned
	// client needs no fetch. Setting it logs a startup warning.
	AllowPrivateIPClientMetadataHosts []string `yaml:"allowPrivateIPClientMetadataHosts,omitempty"`

	// PreRegisteredClientMetadata pins Client ID Metadata Documents: a client
	// whose client_id is pinned here is served from this document and never
	// fetched (CIMD draft 03 section 9.2). Use it where the document cannot or
	// must not be fetched: an egress proxy that allows by domain, or a client
	// on a private address. Pin only a document reviewed against its live URL;
	// a change to the live document needs a new pin and a restart.
	PreRegisteredClientMetadata []ClientMetadataDocument `yaml:"preRegisteredClientMetadata,omitempty"`

	// RestrictClientMetadata accepts a URL client_id only when it is pinned in
	// PreRegisteredClientMetadata or its host is in ClientMetadataHosts; every
	// other one is refused before any DNS lookup. Needs at least one pin or
	// host. Default: false
	RestrictClientMetadata bool `yaml:"restrictClientMetadata,omitempty"`

	// ClientMetadataHosts lists the hosts whose documents RestrictClientMetadata
	// still lets the server fetch, under the SSRF guard (no private-address
	// allowance). Exact hostnames, no port, no wildcard. Requires
	// RestrictClientMetadata.
	ClientMetadataHosts []string `yaml:"clientMetadataHosts,omitempty"`

	// AllowPrivateIPRedirectURIs lets a client's redirect URI resolve to a
	// private address (a literal RFC 1918 host or a hostname that resolves to
	// one). Needed where the platform's own hostnames resolve to an internal
	// load balancer: the authorization-time check otherwise rejects the
	// client's callback with "redirect_uri: hostname resolves to private IP
	// address (DNS rebinding protection)" even though the client itself was
	// accepted. Reduces open-redirect/SSRF protection for redirect targets;
	// Default: false
	//
	// Deprecated: list the hosts in AllowPrivateIPRedirectURIHosts. Setting it
	// logs a startup warning.
	AllowPrivateIPRedirectURIs bool `yaml:"allowPrivateIPRedirectURIs,omitempty"`

	// AllowPrivateIPRedirectURIHosts is the host-scoped alternative to
	// AllowPrivateIPRedirectURIs: a redirect URI may resolve to an RFC 1918 or
	// RFC 4193 address only when its hostname is listed (exact match, no
	// port, no wildcard). AllowPrivateIPRedirectURIs overrides it. Default:
	// empty
	AllowPrivateIPRedirectURIHosts []string `yaml:"allowPrivateIPRedirectURIHosts,omitempty"`

	// SessionDuration is the maximum session duration before re-authentication
	// is required. This sets the server-side refresh token TTL.
	// Default: 720h (30 days), aligned with Dex's absoluteLifetime.
	// Format: Go duration string (e.g., "720h", "30d" is NOT valid, use hours).
	SessionDuration string `yaml:"sessionDuration,omitempty"`

	// ProviderTokenRefreshThreshold is how much lifetime the provider (Dex)
	// token muster holds for a user must have left before muster hands it out
	// as is; a token closer to its expiry is refreshed at the provider first.
	// It governs the token muster forwards to downstream servers and the one
	// a client's refresh returns. Raise it when a caller needs a forwarded
	// token that outlives a long operation (an agent turn of 20 minutes); keep
	// it below the provider's token lifetime, or every validation refreshes at
	// the provider.
	// Default: empty, the mcp-oauth default of 5m.
	// Format: Go duration string of at least one second (e.g., "25m").
	ProviderTokenRefreshThreshold string `yaml:"providerTokenRefreshThreshold,omitempty"`

	// AllowedOrigins lists comma-separated browser origins for CORS and the
	// MCP Origin check. Same-origin requests and clients without Origin are
	// allowed. An unlisted or malformed Origin gets 403 Forbidden. Entries
	// are exact origins without paths or wildcards.
	AllowedOrigins string `yaml:"allowedOrigins,omitempty"`

	// TrustedAudiences lists additional OAuth client IDs (audiences) whose
	// JWT ID tokens are accepted directly as bearer tokens, without requiring
	// the client to complete muster's own OAuth flow first. This enables
	// authenticating muster with tokens generated directly against Dex (e.g.
	// by dex-k8s-authenticator or another Dex client), as long as the token's
	// `aud` claim matches one of these values and its signature validates
	// against the provider's JWKS.
	//
	// SECURITY: only list client IDs you fully trust. Any JWT signed by the
	// configured OIDC provider and carrying one of these audiences is treated
	// as a valid muster bearer token.
	TrustedAudiences []string `yaml:"trustedAudiences,omitempty"`

	// TrustedIssuers registers external OIDC issuers for RFC 8693 token exchange.
	// Tokens are accepted as subject_tokens of type id_token, access_token, or jwt.
	TrustedIssuers []TrustedIssuerConfig `yaml:"trustedIssuers,omitempty"`

	// TrustedProxyCIDRs lists CIDRs from which X-Forwarded-Proto and
	// X-Forwarded-Host headers are trusted for DPoP htu URL reconstruction.
	// Required when muster runs behind a reverse proxy that terminates TLS.
	TrustedProxyCIDRs []string `yaml:"trustedProxyCIDRs,omitempty"`

	// ClientSecretFailureLimit refuses a confidential client's uncached
	// secret checks from a source with 429 once that source has failed
	// 10 checks of the client's secret, refilling one a second. muster takes
	// the source from the connection's address, so behind a shared proxy
	// every client shares one source, and anyone who knows a client ID can
	// keep that client's uncached checks refused. Off by default.
	ClientSecretFailureLimit bool `yaml:"clientSecretFailureLimit,omitempty"`

	// ResourceIdentifier is the canonical URI that identifies this muster instance
	// as an RFC 8707 resource server. When set, access tokens carry this value in
	// their aud claim and tokens bound to a different resource are rejected, preventing
	// replay across resource servers sharing the same IdP.
	// If empty the library defaults to BaseURL (the issuer URL).
	// Example: "https://muster.example.com/mcp"
	ResourceIdentifier string `yaml:"resourceIdentifier,omitempty"`

	// TokenExchangeBroker exposes muster's RFC 8693 token exchange to external
	// confidential clients: a broker client POSTs a token-exchange request with
	// an `audience` parameter to /oauth/token and receives a token issued by
	// the audience's downstream Dex (not a muster-signed JWT). Subject tokens
	// are validated against TrustedIssuers; the per-client allowlist below
	// gates which audiences each client may request.
	TokenExchangeBroker TokenExchangeBrokerConfig `yaml:"tokenExchangeBroker,omitempty"`

	// Delegation configures delegated callers, see DelegationConfig.
	Delegation DelegationConfig `yaml:"delegation,omitempty"`

	// OrganizationPrincipals are the organizations whose triggers and runs act
	// as a machine principal of their own: a confidential client of muster's
	// Dex (Dex.IssuerURL) with the client_credentials grant, accepted for the
	// organization's namespace and toolset only. See
	// OrganizationPrincipalConfig.
	OrganizationPrincipals []OrganizationPrincipalConfig `yaml:"organizationPrincipals,omitempty"`

	// PrincipalAudiences bound where muster sends an organization
	// principal's token for a tool server (spec.auth.principalAudience):
	// each audience only to the MCP server URLs listed for it. An MCPServer
	// whose audience or URL is not listed is refused, and muster obtains no
	// token for it. See PrincipalAudienceConfig.
	PrincipalAudiences []PrincipalAudienceConfig `yaml:"principalAudiences,omitempty"`

	// OutboundPrivateHosts mirrors the plain entries of
	// outbound.privateHosts, those for every guarded namespace: a principal
	// audience's URL may be plain http for one of them. An entry scoped to
	// namespaces does not count. Populated at wiring time, never from YAML.
	OutboundPrivateHosts []string `yaml:"-"`

	// ExtraCAFile mirrors the process-level --extra-ca-file flag. mcp-oauth's
	// permissive JWKS / token-exchange clients (used for private-IP trusted
	// issuers and forwarded-ID-token validation) no longer read a CA installed
	// on http.DefaultTransport, so the OAuth server must be handed the CA pool
	// explicitly. Populated at wiring time, never from YAML.
	ExtraCAFile string `yaml:"-"`
}

// TokenExchangeBrokerConfig configures brokered RFC 8693 token exchange
// (muster as a shared token broker for external clients).
type TokenExchangeBrokerConfig struct {
	// ClientAudiences maps an authenticated confidential broker client ID to
	// the audiences it may request. Requests for audiences outside the
	// client's list are rejected with invalid_target. Maps to mcp-oauth's
	// Config.TokenExchangeClientAudiences.
	ClientAudiences map[string][]string `yaml:"clientAudiences,omitempty"`

	// BrokerClients declaratively seeds confidential broker clients at startup
	// from mounted Kubernetes Secrets, keyed by client ID. mcp-oauth stores a
	// broker client's record (id -> bcrypt secret hash) only in its backing
	// store (Valkey); a store wipe leaves the audience allowlist in config and
	// the credentials in the holder's secret, but the client record gone, so
	// every exchange returns invalid_client. Seeding re-creates the record from
	// the same id+secret on every startup, so a wipe self-heals. The id+secret
	// must match those the broker client (e.g. Backstage) presents.
	BrokerClients map[string]BrokerClientConfig `yaml:"brokerClients,omitempty"`

	// Targets maps an RFC 8693 audience name (e.g. a management cluster name)
	// to the downstream credential provider target.
	Targets map[string]BrokerTargetConfig `yaml:"targets,omitempty"`

	// AllowPrivateIP lets a target's token endpoint be a private IP literal
	// (https://10.0.0.1/token). A hostname needs no setting: the broker's
	// client dials any address a target's hostname resolves to.
	//
	// Deprecated: name each target's token endpoint by hostname, then remove
	// it. Still accepted; setting it logs a startup warning.
	AllowPrivateIP bool `yaml:"allowPrivateIP,omitempty"`

	// DefaultSecretNamespace is the namespace used for target credential
	// secret refs that do not set an explicit namespace. Populated from the
	// muster namespace by the serve command; not user-facing config.
	DefaultSecretNamespace string `yaml:"-"`
}

// Enabled reports whether brokered token exchange is configured.
func (c TokenExchangeBrokerConfig) Enabled() bool {
	return len(c.Targets) > 0
}

// BrokerTargetConfig describes one downstream target of the token broker:
// either an RFC 8693 exchange at a downstream Dex (DexTokenEndpoint and the
// exchange fields) or the release of a person's own grant (GrantIssuer).
type BrokerTargetConfig struct {
	// DexTokenEndpoint is the downstream Dex token endpoint URL (HTTPS).
	// Example: https://dex.cluster-b.example.com/token
	// Mutually exclusive with GrantIssuer.
	DexTokenEndpoint string `yaml:"dexTokenEndpoint,omitempty"`

	// GrantIssuer makes the target a grant target: instead of exchanging
	// the subject token downstream, the broker returns the access token of
	// the person's own grant from this authorization server -- the grant an
	// MCPServer pinned with spec.auth.authorizationServer.grantScope:
	// subject filed under the person (GitHub's user access token, say). The
	// person is the Dex subject the exchange request's subject token was
	// validated to; the grant is refreshed first when it is due; the
	// response carries the access token and its expiry, never the refresh
	// token; a person without a grant gets invalid_target. HTTPS issuer,
	// identical to the MCPServer pin. Takes none of the exchange fields.
	// Example: https://github.com/login/oauth
	GrantIssuer string `yaml:"grantIssuer,omitempty"`

	// SubjectIssuers lists the issuers whose subject tokens may release a
	// grant target's grant: the verified iss of the exchange request's
	// subject token must be one of them. Empty means muster's own Dex
	// issuer only (dex.issuerUrl); with another provider it is required.
	// Each entry must be a trustedIssuers issuer. Grant targets only.
	SubjectIssuers []string `yaml:"subjectIssuers,omitempty"`

	// ExpectedIssuer is the expected iss claim of the exchanged token. If
	// empty, it is derived from DexTokenEndpoint (strip /token suffix).
	ExpectedIssuer string `yaml:"expectedIssuer,omitempty"`

	// ConnectorID is the downstream Dex OIDC connector that trusts the
	// subject token's issuer.
	ConnectorID string `yaml:"connectorId"`

	// Scopes is the space-separated scope set requested downstream. Defaults
	// to "openid profile email groups". For Kubernetes-bound audiences this
	// must include the Dex cross-client scope for the apiserver's client,
	// e.g. "audience:server:client_id:dex-k8s-authenticator" — without it
	// the exchanged token's aud is the exchange client only, which mcp-*
	// servers accept but kube-apiserver rejects.
	Scopes string `yaml:"scopes,omitempty"`

	// ClientCredentialsSecretRef references the Kubernetes Secret holding the
	// downstream exchange client credentials (same secrets the per-MCPServer
	// tokenExchange config uses; no duplication).
	ClientCredentialsSecretRef *BrokerSecretRefConfig `yaml:"clientCredentialsSecretRef,omitempty"`
}

// IsGrantTarget reports whether the target releases a person's grant rather
// than exchanging the subject token at a downstream Dex.
func (t BrokerTargetConfig) IsGrantTarget() bool {
	return t.GrantIssuer != ""
}

// BrokerClientConfig declaratively seeds one confidential broker client. The
// map key is the client ID; the secret is resolved from the referenced
// Kubernetes Secret at startup and the client record is idempotently ensured
// in mcp-oauth's store.
type BrokerClientConfig struct {
	// ClientCredentialsSecretRef references the Kubernetes Secret holding the
	// broker client's id and secret. The same secret the broker client (e.g.
	// Backstage) authenticates with. The ClientID resolved from the secret must
	// match the map key; the map key wins if they differ.
	ClientCredentialsSecretRef *BrokerSecretRefConfig `yaml:"clientCredentialsSecretRef,omitempty"`

	// ClientSecretFile is a file holding the broker client's secret (the map
	// key is the client id), for deployments without a Kubernetes Secret
	// store -- muster serve against a local config directory. Takes
	// precedence over ClientCredentialsSecretRef when both are set.
	ClientSecretFile string `yaml:"clientSecretFile,omitempty"`

	// Scopes optionally records the scopes granted to the seeded client. The
	// audiences a client may request are gated by ClientAudiences, not by these
	// scopes; this is informational on the client record.
	Scopes []string `yaml:"scopes,omitempty"`
}

// BrokerSecretRefConfig references a Kubernetes Secret with OAuth client
// credentials. Mirrors api.ClientCredentialsSecretRef (kept separate to avoid
// an import cycle between config and api).
type BrokerSecretRefConfig struct {
	// Name is the secret name. Required.
	Name string `yaml:"name"`
	// Namespace defaults to the broker's DefaultSecretNamespace (the muster
	// namespace) when empty.
	Namespace string `yaml:"namespace,omitempty"`
	// ClientIDKey defaults to "client-id".
	ClientIDKey string `yaml:"clientIdKey,omitempty"`
	// ClientSecretKey defaults to "client-secret".
	ClientSecretKey string `yaml:"clientSecretKey,omitempty"`
}

// TrustedIssuerConfig mirrors server.TrustedIssuer.
type TrustedIssuerConfig struct {
	// Issuer is the expected iss claim value.
	Issuer string `yaml:"issuer,omitempty"`
	// JwksURL is the JWKS endpoint. Independent of Issuer.
	JwksURL string `yaml:"jwksUrl,omitempty"`
	// AllowedAudiences lists accepted aud values. Empty accepts any audience.
	AllowedAudiences []string `yaml:"allowedAudiences,omitempty"`
	// AllowedScopes caps scopes for tokens from this issuer. Nil means no restriction.
	AllowedScopes []string `yaml:"allowedScopes,omitempty"`
	// SubjectClaim names the verified claim whose value becomes the canonical
	// subject (the sub of any token minted from this identity). Empty keeps the
	// standard sub claim. Set it to "email" for Dex, whose sub is opaque, when the
	// downstream trusts the email. Fail-closed: a token whose claim is absent or
	// non-string is rejected.
	SubjectClaim string `yaml:"subjectClaim,omitempty"`
	// AllowPrivateIPJWKS allows the JwksURL to resolve to a private or loopback
	// address, for a Dex on a private network. Default: false.
	//
	// Deprecated: list the host in AllowPrivateIPJWKSHosts. Setting it logs a
	// startup warning.
	AllowPrivateIPJWKS bool `yaml:"allowPrivateIPJWKS,omitempty"`
	// AllowPrivateIPJWKSHosts is the host-scoped alternative to AllowPrivateIPJWKS:
	// the JwksURL may resolve to a private IP only when its hostname matches one of
	// these values; all other hosts keep the SSRF guard. Prefer this over the
	// blanket bool for a known in-cluster endpoint (e.g. a Dex fronted by an
	// internal LB whose public hostname resolves to a private VIP).
	AllowPrivateIPJWKSHosts []string `yaml:"allowPrivateIPJWKSHosts,omitempty"`
	// AcceptedTypHeaders lists the JWT typ header values accepted for Bearer
	// tokens from this issuer. Empty keeps the RFC 9068 default ("at+jwt").
	// Dex sets no typ header on ID tokens; use [""] to accept them.
	AcceptedTypHeaders []string `yaml:"acceptedTypHeaders,omitempty"`
	// Delegation makes this issuer's tokens that name an acting party in the
	// act claim (RFC 8693 §4.1) delegated tokens: served as the person, never
	// forwarded. Without it, act is unchecked and such a token keeps the
	// on-behalf-of path.
	Delegation *TrustedIssuerDelegationConfig `yaml:"delegation,omitempty"`
}

// TrustedIssuerDelegationConfig lists the issuers a trusted issuer may name
// as the current actor (the outermost act) of a delegated token.
type TrustedIssuerDelegationConfig struct {
	// ActorIssuers are the accepted act.iss values of the current actor.
	ActorIssuers []string `yaml:"actorIssuers,omitempty"`
	// ActorSubjects maps an issuer of ActorIssuers to a glob pattern ('*'
	// spans '/') the current actor's sub must match. An issuer without an
	// entry accepts any sub, so an issuer that also signs other workloads'
	// tokens, such as a cluster's ServiceAccount issuer, needs one.
	ActorSubjects map[string]string `yaml:"actorSubjects,omitempty"`
}

// DelegationConfig configures how muster serves delegated callers: a token
// from a trusted issuer whose act claim names an acting party.
type DelegationConfig struct {
	// ActorTokenFile is the path of muster's own workload token (a projected
	// ServiceAccount token), presented as the RFC 8693 actor_token when muster
	// exchanges a delegated caller's token for a backend's token. It is read
	// on every exchange, so a rotated token is picked up. Empty disables
	// token exchange for delegated callers.
	ActorTokenFile string `yaml:"actorTokenFile,omitempty"`
}

// DexConfig holds configuration for the Dex OIDC provider.
type DexConfig struct {
	// IssuerURL is the Dex OIDC issuer URL.
	IssuerURL string `yaml:"issuerUrl,omitempty"`

	// ClientID is the Dex OAuth client ID.
	ClientID string `yaml:"clientId,omitempty"`

	// ClientSecret is the Dex OAuth client secret.
	// For production, use ClientSecretFile instead to avoid secrets in config files.
	ClientSecret string `yaml:"clientSecret,omitempty"`

	// ClientSecretFile is the path to a file containing the Dex OAuth client secret.
	// This is the recommended way to provide secrets in production deployments.
	// The file should contain only the secret value (no newlines at the end).
	ClientSecretFile string `yaml:"clientSecretFile,omitempty"`

	// ConnectorID is the optional Dex connector ID to bypass connector selection.
	ConnectorID string `yaml:"connectorId,omitempty"`

	// IdentityCheckConnectors lists Dex connectors besides ConnectorID that
	// the OAuth proxy's sign-in check may send a browser to: a session whose
	// subject was issued through a listed connector signs in there, every
	// other session through ConnectorID. The check is as strong as the weakest
	// connector listed, so list only connectors that authenticate a person,
	// never a mock or a shared account. muster's Dex client must be allowed to
	// use each of them.
	IdentityCheckConnectors []string `yaml:"identityCheckConnectors,omitempty"`

	// AllowPrivateIPJWKS lets the JWKS fetch that validates forwarded ID
	// tokens (TrustedAudiences) resolve to any private, loopback or
	// link-local address. Without it the Dex issuer host, which also serves
	// jwks_uri, may still resolve to an RFC 1918 or RFC 4193 address.
	//
	// Deprecated: remove it unless Dex resolves to a loopback or link-local
	// address. Setting it logs a startup warning.
	AllowPrivateIPJWKS bool `yaml:"allowPrivateIPJWKS,omitempty"`

	// AllowPrivateIPOIDC is the former name of AllowPrivateIPJWKS. Either true
	// value enables it.
	//
	// Deprecated: remove it. Setting it logs a startup warning.
	AllowPrivateIPOIDC bool `yaml:"allowPrivateIPOIDC,omitempty"`
}

// AllowsPrivateIPJWKS reports the effective private-address setting for
// verification with Dex's signing keys, including the former setting name.
func (d DexConfig) AllowsPrivateIPJWKS() bool {
	return d.AllowPrivateIPJWKS || d.AllowPrivateIPOIDC //nolint:staticcheck // SA1019: honor both names until the settings are removed
}

// GoogleConfig holds configuration for the Google OAuth provider.
type GoogleConfig struct {
	// ClientID is the Google OAuth client ID.
	ClientID string `yaml:"clientId,omitempty"`

	// ClientSecret is the Google OAuth client secret.
	// For production, use ClientSecretFile instead to avoid secrets in config files.
	ClientSecret string `yaml:"clientSecret,omitempty"`

	// ClientSecretFile is the path to a file containing the Google OAuth client secret.
	// This is the recommended way to provide secrets in production deployments.
	ClientSecretFile string `yaml:"clientSecretFile,omitempty"`
}

// OAuthStorageConfig holds configuration for OAuth token storage backend.
type OAuthStorageConfig struct {
	// Type is the storage backend type: "memory" or "valkey" (default: "memory").
	Type string `yaml:"type,omitempty"`

	// Valkey configuration (used when Type is "valkey").
	Valkey ValkeyConfig `yaml:"valkey,omitempty"`
}

// DefaultValkeyKeyPrefix is the default prefix prepended to every Valkey key
// used by muster's backed stores when the operator does not override it via
// ValkeyConfig.KeyPrefix. Centralised here so the OAuth client/state stores
// and the aggregator session/capability stores agree on the namespace.
const DefaultValkeyKeyPrefix = "muster:"

// ValkeyConfig holds configuration for Valkey storage backend.
type ValkeyConfig struct {
	// URL is the Valkey server address (e.g., "valkey.namespace.svc:6379").
	URL string `yaml:"url,omitempty"`

	// Username is the ACL user muster logs in as; empty logs in as the
	// server's default user.
	Username string `yaml:"username,omitempty"`

	// Password is the optional password for Valkey authentication.
	// For production, use PasswordFile instead to avoid secrets in config files.
	Password string `yaml:"password,omitempty"`

	// PasswordFile is the path to a file containing the Valkey password.
	// This is the recommended way to provide secrets in production deployments.
	PasswordFile string `yaml:"passwordFile,omitempty"`

	// TLSEnabled enables TLS for Valkey connections.
	TLSEnabled bool `yaml:"tlsEnabled,omitempty"`

	// TLSServerName overrides the server name used for TLS certificate verification.
	// Use this when the Valkey server certificate CN/SAN differs from the connection address.
	TLSServerName string `yaml:"tlsServerName,omitempty"`

	// KeyPrefix is the prefix for all Valkey keys (default: "muster:").
	KeyPrefix string `yaml:"keyPrefix,omitempty"`

	// DB is the Valkey database number (default: 0).
	DB int `yaml:"db,omitempty"`

	// Tracing makes every Valkey command a client span (default: off). The
	// command metrics are recorded either way.
	Tracing bool `yaml:"tracing,omitempty"`
}

// ClientMetadataDocument is a Client ID Metadata Document with its JSON field
// names, so a document can be pinned verbatim. Members mcp-oauth does not use,
// such as application_type, are ignored.
type ClientMetadataDocument struct {
	ClientID                string   `yaml:"client_id"`
	ClientName              string   `yaml:"client_name,omitempty"`
	ClientURI               string   `yaml:"client_uri,omitempty"`
	LogoURI                 string   `yaml:"logo_uri,omitempty"`
	RedirectURIs            []string `yaml:"redirect_uris"`
	GrantTypes              []string `yaml:"grant_types,omitempty"`
	ResponseTypes           []string `yaml:"response_types,omitempty"`
	TokenEndpointAuthMethod string   `yaml:"token_endpoint_auth_method,omitempty"`
	Scope                   string   `yaml:"scope,omitempty"`
	Contacts                []string `yaml:"contacts,omitempty"`
	JWKSURI                 string   `yaml:"jwks_uri,omitempty"`
}
