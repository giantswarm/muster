package v1alpha1

import (
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// IssuerURL is a normalized OAuth/OIDC issuer URL.
// Per RFC 8414 §2: HTTPS, no trailing slash, no fragment, no query string.
//
// Accepted: https://issuer.example.com
//
//	https://issuer.example.com:8443
//	https://issuer.example.com/tenant
//	https://login.microsoftonline.com/<tenant-uuid>/v2.0
//
// Rejected: https://issuer.example.com/  (trailing slash)
//
//	https://issuer.example.com#frag  (fragment)
//	https://issuer.example.com?x=1  (query)
//	http://issuer.example.com  (non-HTTPS)
//
// +kubebuilder:validation:Pattern=`^https://[^/?#]+(/[^?#]*[^/?#])?$`
type IssuerURL string

// Normalize returns the issuer URL with any trailing slash removed.
// RFC 8414 §2 forbids trailing slashes; mirrors pkg/oauth/client.go's
// canonical form so allowlist or override comparisons match downstream
// AS metadata `issuer` values.
func (u IssuerURL) Normalize() string {
	return strings.TrimSuffix(string(u), "/")
}

// MCPServerSpec defines the desired state of MCPServer
// +kubebuilder:validation:XValidation:rule="!has(self.progress) || !has(self.progress.maxDuration) || self.progress.maxDuration >= (has(self.timeout) ? self.timeout : 30)",message="progress.maxDuration must be at least timeout"
// +kubebuilder:validation:XValidation:rule="!(has(self.meta) && has(self.requestMeta))",message="meta is the deprecated name of requestMeta: set requestMeta only"
// +kubebuilder:validation:XValidation:rule="!has(self.auth) || !has(self.auth.sigv4) || (has(self.requestMeta) && 'AWS_REGION' in self.requestMeta && size(self.requestMeta['AWS_REGION']) > 0) || (has(self.meta) && 'AWS_REGION' in self.meta && size(self.meta['AWS_REGION']) > 0)",message="a sigv4 server needs requestMeta.AWS_REGION: the AWS MCP server runs every call in us-east-1 without it"
type MCPServerSpec struct {
	// Type specifies how this MCP server should be executed.
	// Supported values: "stdio" for local processes, "streamable-http" for HTTP-based servers, "sse" for Server-Sent Events.
	//
	// "stdio" is CLI-only. A stdio server is started as a subprocess of the muster
	// process, so a muster running in Kubernetes mode rejects it: the tool handlers
	// fail the call, and a CR applied directly through the API server is reconciled
	// to state Failed instead of spawning a process in the muster pod. Run the MCP
	// server as its own workload and use "streamable-http" or "sse" instead.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=stdio;streamable-http;sse
	Type string `json:"type" yaml:"type"`

	// ToolPrefix is an optional prefix that will be prepended to all tool names
	// provided by this MCP server. This helps avoid naming conflicts when multiple
	// servers provide tools with similar names.
	// +kubebuilder:validation:Pattern="^[a-zA-Z][a-zA-Z0-9_-]*$"
	ToolPrefix string `json:"toolPrefix,omitempty" yaml:"toolPrefix,omitempty"`

	// Family declares that this MCP server is an instance of a family of
	// equivalent servers (for example, multiple kubernetes MCP servers pointed
	// at different clusters). When set, the aggregator exposes tools from all
	// servers in the same family under a single name
	// ({musterPrefix}_{family.name}_{toolName}) with a required parameter
	// (named by family.instanceArg) that selects which instance handles the
	// call. The parameter is always required even for single-instance families
	// so skills written against the family name remain stable as instances are
	// added or removed. When unset, the legacy per-server prefixing applies
	// ({musterPrefix}_{toolPrefix-or-name}_{toolName}).
	Family *MCPServerFamily `json:"family,omitempty" yaml:"family,omitempty"`

	// Description provides a human-readable description of this MCP server's purpose.
	// +kubebuilder:validation:MaxLength=500
	Description string `json:"description,omitempty" yaml:"description,omitempty"`

	// AutoStart determines whether this MCP server should be automatically started
	// when the muster system initializes or when dependencies become available.
	// +kubebuilder:default=false
	AutoStart bool `json:"autoStart,omitempty" yaml:"autoStart,omitempty"`

	// Command specifies the executable path for stdio type servers.
	// This field is required when Type is "stdio".
	Command string `json:"command,omitempty" yaml:"command,omitempty"`

	// Args specifies the command line arguments for stdio type servers.
	// This field is only available when Type is "stdio".
	Args []string `json:"args,omitempty" yaml:"args,omitempty"`

	// URL is the endpoint where the remote MCP server can be reached
	// This field is required when Type is "streamable-http" or "sse".
	// Examples: http://mcp-server:8080/mcp, https://api.example.com/mcp
	//
	// The URL holds no credential: a user name or password in it is refused.
	// Put the credential in a Secret and send it with HeadersFrom. The rule is
	// a regex, because CEL's URL library has no accessor for the user info.
	// +kubebuilder:validation:Pattern=`^https?://[^\s/$.?#].[^\s]*$`
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:XValidation:rule="!self.matches('^[^:/?#]+://[^/?#]*@')",message="url must not hold a user name or password: put the credential in a Secret and refer to it in headersFrom"
	URL string `json:"url,omitempty" yaml:"url,omitempty"`

	// Env contains environment variables to set for a stdio server's process
	// when it is started. Only allowed when Type is "stdio": a remote server
	// has no process to receive them. A remote server that needs a credential
	// reads it from a Secret through HeadersFrom.
	Env map[string]string `json:"env,omitempty" yaml:"env,omitempty"`

	// Headers contains HTTP headers to send with requests to remote MCP servers.
	// This field is only relevant when Type is "streamable-http" or "sse".
	//
	// Everyone who can read the MCPServer can read these values, so they hold
	// no credential: a value in an Authorization, Proxy-Authorization, Cookie
	// or X-API-Key header (in any case) is refused. Send a credential with
	// HeadersFrom instead.
	// +kubebuilder:validation:MaxProperties=32
	// +kubebuilder:validation:XValidation:rule="self.all(k, self[k] == '' || !k.matches('^(?i)(authorization|proxy-authorization|cookie|x-api-key)$'))",message="headers must not hold a credential (Authorization, Proxy-Authorization, Cookie, X-API-Key): put it in a Secret and refer to it in headersFrom"
	Headers map[string]string `json:"headers,omitempty" yaml:"headers,omitempty"`

	// HeadersFrom lists HTTP headers whose values muster reads from a Secret
	// in the MCPServer's own namespace, each time it connects to the server.
	// It is the place for a credential such as an Authorization header: the
	// value never enters the MCPServer, muster's service data or the output
	// of a core tool. An entry wins over a Headers entry of the same name.
	// Only relevant when Type is "streamable-http" or "sse".
	//
	// A connection that carries a person's own credential (an OAuth sign-in,
	// a forwarded or exchanged token) sends its own Authorization header, so
	// an Authorization entry here reaches only muster's own connection.
	//
	// Header names are case-insensitive, so two entries whose names differ
	// only in case are refused.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:XValidation:rule="self.all(x, self.exists_one(y, y.name.lowerAscii() == x.name.lowerAscii()))",message="headersFrom names a header twice: header names are case-insensitive"
	// +listType=map
	// +listMapKey=name
	HeadersFrom []MCPServerHeaderFrom `json:"headersFrom,omitempty" yaml:"headersFrom,omitempty"`

	// RequestMeta contains entries added to the `params._meta` object of every
	// outbound JSON-RPC request that carries `params`. It carries server-wide
	// configuration to a backend that reads it from the MCP metadata field
	// instead of from tool arguments.
	//
	// Keys follow the MCP `_meta` key format. Keys reserved by MCP, and the
	// ones muster and OpenTelemetry set themselves, are refused. muster does
	// not forward a caller's `_meta`, so an entry here applies to every call
	// unless muster has already set the same key on that request. Requests
	// without `params` are left untouched.
	//
	// Everyone who can read the MCPServer can read these values, so they hold
	// no credential.
	//
	// The entries are added by an HTTP round tripper shared by every remote
	// client, so they apply to `streamable-http` and `sse` alike, with or
	// without auth. For a SigV4 server the round tripper runs before the
	// signer, because the signature covers a hash of the body.
	//
	// The AWS-hosted MCP server reads the region it operates in from
	// `AWS_REGION` and falls back to us-east-1 without it, so a SigV4 server
	// must set that key. It is a different value from Auth.SigV4.Region, the
	// signing region, which must match the endpoint.
	// +kubebuilder:validation:MaxProperties=32
	// +kubebuilder:validation:XValidation:rule="self.all(k, k.matches('^([a-zA-Z]([a-zA-Z0-9-]*[a-zA-Z0-9])?([.][a-zA-Z]([a-zA-Z0-9-]*[a-zA-Z0-9])?)*/)?[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$'))",message="a key must follow the MCP _meta key format: an optional dot-separated prefix ending in '/', then a name that begins and ends with a letter or digit"
	// +kubebuilder:validation:XValidation:rule="self.all(k, !k.matches('^(?i)[^./]+[.](modelcontextprotocol|mcp)([.][^/]*)?/'))",message="a key prefix whose second label is modelcontextprotocol or mcp is reserved for MCP"
	// +kubebuilder:validation:XValidation:rule="self.all(k, !(k in ['progressToken', 'traceparent', 'tracestate', 'baggage']))",message="progressToken, traceparent, tracestate and baggage are set by muster and OpenTelemetry, not by configuration"
	RequestMeta map[string]string `json:"requestMeta,omitempty" yaml:"requestMeta,omitempty"`

	// Meta is the former name of RequestMeta and is read the same way.
	// Setting both is refused.
	//
	// Deprecated: use RequestMeta.
	//
	// +kubebuilder:validation:MaxProperties=32
	// +kubebuilder:validation:XValidation:rule="self.all(k, k.matches('^([a-zA-Z]([a-zA-Z0-9-]*[a-zA-Z0-9])?([.][a-zA-Z]([a-zA-Z0-9-]*[a-zA-Z0-9])?)*/)?[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$'))",message="a key must follow the MCP _meta key format: an optional dot-separated prefix ending in '/', then a name that begins and ends with a letter or digit"
	// +kubebuilder:validation:XValidation:rule="self.all(k, !k.matches('^(?i)[^./]+[.](modelcontextprotocol|mcp)([.][^/]*)?/'))",message="a key prefix whose second label is modelcontextprotocol or mcp is reserved for MCP"
	// +kubebuilder:validation:XValidation:rule="self.all(k, !(k in ['progressToken', 'traceparent', 'tracestate', 'baggage']))",message="progressToken, traceparent, tracestate and baggage are set by muster and OpenTelemetry, not by configuration"
	Meta map[string]string `json:"meta,omitempty" yaml:"meta,omitempty"`

	// Auth configures authentication behavior for this MCP server.
	// This is only relevant for remote servers (streamable-http or sse).
	Auth *MCPServerAuth `json:"auth,omitempty" yaml:"auth,omitempty"`

	// Timeout bounds every operation on the server in seconds, a tool call
	// included, for every type; for a remote server also the connect and the
	// health probe. See Progress for a tool call that reports progress.
	// +kubebuilder:default=30
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=300
	Timeout int `json:"timeout,omitempty" yaml:"timeout,omitempty"`

	// Progress configures how progress the server reports on a tool call
	// affects that call's budget. Unset, progress keeps a tool call going for
	// up to 3600 seconds.
	// +optional
	Progress *MCPServerProgress `json:"progress,omitempty" yaml:"progress,omitempty"`

	// Suspended declares the desired lifecycle state of this server's service.
	// When true, the reconciler stops the service (and refuses to start it)
	// until the field is set back to false. This is the CR-driven replacement
	// for the imperative start/stop tools: writing it is authorized and
	// audited by the apiserver like any other spec mutation (issue #1055).
	// +kubebuilder:default=false
	Suspended bool `json:"suspended,omitempty" yaml:"suspended,omitempty"`

	// RestartRequestedAt requests a one-shot restart of this server's service.
	// Restart is an action, not a steady state, so it cannot be a boolean: the
	// caller writes a timestamp, which doubles as the audit record of when the
	// restart was requested. The reconciler restarts the service only when this
	// differs from status.lastRestartedAt, then mirrors the processed value
	// into status — repeated reconciles of an already-processed request are
	// no-ops (issue #1055).
	RestartRequestedAt *metav1.Time `json:"restartRequestedAt,omitempty" yaml:"restartRequestedAt,omitempty"`

	// Approval sets, per tool of this server, whether a call runs (Allow),
	// asks a person first (Ask) or is hidden and refused (Block). It is set
	// by the server's connector admins: whoever may update MCPServers in its
	// namespace.
	//
	// Unset, every tool is Allow and reported as not reviewed. There is
	// deliberately no default: a default would be applied to existing objects
	// on read and change what they allow.
	// +optional
	Approval *MCPServerApproval `json:"approval,omitempty" yaml:"approval,omitempty"`
}

// MCPServerApproval holds a server's approval settings.
type MCPServerApproval struct {
	// Rule is what a tool without its own entry in Tools gets, a tool the
	// server adds later included: Allow, Ask or Block (hidden and refused
	// like a tool's own Block). Unset, such a tool is Allow.
	// +kubebuilder:validation:XValidation:rule="self in ['Allow', 'Ask', 'Block']",message="rule must be Allow, Ask or Block"
	// +optional
	Rule string `json:"rule,omitempty" yaml:"rule,omitempty"`

	// Tools maps a tool's own name, as the server lists it (without
	// spec.toolPrefix, the family name or muster's x_ prefix), to Allow, Ask
	// or Block. An entry wins over Rule.
	// +kubebuilder:validation:MaxProperties=512
	// +kubebuilder:validation:XValidation:rule="self.all(k, self[k] in ['Allow', 'Ask', 'Block'])",message="a tool's setting must be Allow, Ask or Block"
	// +optional
	Tools map[string]string `json:"tools,omitempty" yaml:"tools,omitempty"`
}

// MCPServerHeaderFrom is an HTTP header whose value muster reads from a
// Secret, in the shape of kagent's RemoteMCPServer headersFrom.
type MCPServerHeaderFrom struct {
	// Name is the HTTP header name, for example Authorization.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Name string `json:"name" yaml:"name"`

	// ValueFrom names the Secret key that holds the header's value.
	// +kubebuilder:validation:Required
	ValueFrom MCPServerValueSource `json:"valueFrom" yaml:"valueFrom"`
}

// MCPServerValueSource names a key of a Secret in the MCPServer's own
// namespace. It has no namespace field: a server reads no Secret of another
// namespace.
type MCPServerValueSource struct {
	// Type is the kind of object that holds the value. Only Secret.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=Secret
	Type string `json:"type" yaml:"type"`

	// Name is the name of the Secret.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name" yaml:"name"`

	// Key is the key in the Secret's data that holds the value.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Key string `json:"key" yaml:"key"`
}

// MCPServerProgress configures how progress the server reports on a tool
// call affects that call's budget.
type MCPServerProgress struct {
	// MaxDuration bounds, in seconds, a tool call kept going by progress. On
	// a tool call, each progress notification from the server restarts
	// Timeout, up to MaxDuration; muster sends the server a progressToken on
	// every tool call, whether its caller asked for progress or not. Any other
	// operation stays bounded by Timeout. A value equal to Timeout extends
	// nothing. Unset, 3600.
	// +kubebuilder:default=3600
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3600
	// +optional
	MaxDuration int `json:"maxDuration,omitempty" yaml:"maxDuration,omitempty"`
}

// MCPServerFamily groups equivalent MCP server instances under a shared
// exposed surface. When MCPServerSpec.Family is set, the aggregator emits a
// single family-scoped tool per backend tool name with a required parameter
// (named by InstanceArg) that selects which instance handles the call.
type MCPServerFamily struct {
	// Name is the family identifier. Servers sharing the same Name expose
	// their tools as {musterPrefix}_{Name}_{toolName}.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern="^[a-zA-Z][a-zA-Z0-9_-]*$"
	Name string `json:"name" yaml:"name"`

	// InstanceArg names the required parameter callers use to select which
	// family member handles the tool call (for example "management_cluster",
	// "country", "model"). All servers declaring the same family.name must
	// agree on InstanceArg; if they diverge, the aggregator falls back to
	// per-server prefixing for the entire family and logs a warning.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern="^[a-zA-Z][a-zA-Z0-9_]*$"
	InstanceArg string `json:"instanceArg" yaml:"instanceArg"`
}

// MCPServerAuth configures authentication behavior for an MCP server.
// This enables Single Sign-On (SSO) via token forwarding between muster and
// downstream MCP servers that share the same Identity Provider.
// +kubebuilder:validation:XValidation:rule="!has(self.authorizationServer) || self.type == 'oauth'",message="authorizationServer is only valid when type is oauth"
// +kubebuilder:validation:XValidation:rule="!(has(self.forwardToken) && self.forwardToken == true && has(self.authorizationServer))",message="forwardToken bypasses per-backend OAuth; set one or the other, not both"
// +kubebuilder:validation:XValidation:rule="!(has(self.tokenExchange) && has(self.tokenExchange.enabled) && self.tokenExchange.enabled == true && has(self.authorizationServer))",message="tokenExchange has its own issuer/endpoint config; set one or the other, not both"
// +kubebuilder:validation:XValidation:rule="has(self.sigv4) == (self.type == 'sigv4')",message="type 'sigv4' requires the sigv4 block, and the sigv4 block requires type 'sigv4'"
// +kubebuilder:validation:XValidation:rule="!has(self.sigv4) || (self.forwardToken == false && !has(self.tokenExchange))",message="sigv4 signs as muster's own machine identity, so forwardToken and tokenExchange do not apply"
// +kubebuilder:validation:XValidation:rule="!has(self.forwardIdentity) || !self.forwardIdentity || (self.type == 'oauth' && has(self.authorizationServer))",message="forwardIdentity sends the session's ID token next to a pinned grant, so it needs type oauth and authorizationServer"
// +kubebuilder:validation:XValidation:rule="!has(self.providerApps) || size(self.providerApps) == 0 || (has(self.forwardToken) && self.forwardToken) || (has(self.forwardIdentity) && self.forwardIdentity)",message="providerApps attaches the person's App tokens to a connection made as the person, so it needs forwardToken or forwardIdentity"
// +kubebuilder:validation:XValidation:rule="!has(self.grantScope) || self.grantScope != 'subject' || (self.type == 'oauth' && !(has(self.forwardToken) && self.forwardToken) && !(has(self.tokenExchange) && has(self.tokenExchange.enabled) && self.tokenExchange.enabled))",message="grantScope subject files the grant of a per-server OAuth sign-in under the person, so it needs type oauth and neither forwardToken nor tokenExchange"
// +kubebuilder:validation:XValidation:rule="!has(self.grantScope) || !has(self.authorizationServer) || !has(self.authorizationServer.grantScope) || self.grantScope == self.authorizationServer.grantScope",message="grantScope and authorizationServer.grantScope disagree: set one of them, or both to the same value"
// +kubebuilder:validation:XValidation:rule="!has(self.principalAudience) || ((!has(self.type) || self.type == 'none') && !(has(self.forwardToken) && self.forwardToken) && !(has(self.forwardIdentity) && self.forwardIdentity) && !has(self.tokenExchange) && !has(self.authorizationServer) && (!has(self.providerApps) || size(self.providerApps) == 0) && (!has(self.requiredAudiences) || size(self.requiredAudiences) == 0))",message="principalAudience reaches the server with the organization principal's token or a person's grant of grantApp only, so it takes type none and no forwardToken, forwardIdentity, tokenExchange, authorizationServer, providerApps or requiredAudiences"
// +kubebuilder:validation:XValidation:rule="!has(self.grantApp) || has(self.principalAudience)",message="grantApp lets people reach a server for the organization principal with their grant of a provider App, so it needs principalAudience"
// +kubebuilder:validation:XValidation:rule="!has(self.tokenExchange) || !has(self.tokenExchange.idJAG) || (self.type == 'oauth' && !(has(self.forwardToken) && self.forwardToken) && !(has(self.forwardIdentity) && self.forwardIdentity) && (!has(self.requiredAudiences) || size(self.requiredAudiences) == 0) && (!has(self.providerApps) || size(self.providerApps) == 0))",message="ID-JAG requires type oauth without forwarding, requiredAudiences or providerApps"
type MCPServerAuth struct {
	// Type specifies the authentication type.
	// Supported values:
	//   - "oauth": OAuth 2.0/OIDC authentication
	//   - "none": No authentication
	//   - "sigv4": AWS Signature Version 4, signed with muster's own machine
	//     identity. See SigV4.
	// +kubebuilder:validation:Enum=oauth;none;sigv4
	// +kubebuilder:default=none
	Type string `json:"type,omitempty" yaml:"type,omitempty"`

	// GrantScope decides whom the grant of this server's OAuth sign-in
	// belongs to, whichever authorization server the server uses: the one
	// muster discovers through the server's RFC 9728 Protected Resource
	// Metadata, or the one pinned in AuthorizationServer. `session` (the
	// default) binds the grant to the login session that completed the
	// browser flow. `subject` files it under the person as well, so every
	// later session of the same person -- another client, an agent
	// conversation, a session after a muster restart -- connects with it
	// without a new consent, until the person signs out of the server
	// (`core_auth_logout`). The semantics are those of
	// AuthorizationServer.GrantScope, which a pinned server may set instead;
	// set both only to the same value.
	//
	// muster decides grant scope per authorization server: a server with
	// `subject` and no pin makes the issuer it discovers subject-scoped, as a
	// pin with `grantScope: subject` does for its issuer, and the
	// one-description-per-issuer rule of the pins applies to it, except that
	// an issuer an operator names in an AuthorizationServer pin keeps that
	// pin's description. `subject` is only valid with Type "oauth" and
	// neither ForwardToken nor TokenExchange, which obtain no grant of their
	// own; `session` is accepted everywhere.
	// +kubebuilder:validation:Enum=session;subject
	GrantScope string `json:"grantScope,omitempty" yaml:"grantScope,omitempty"`

	// ForwardToken enables ID token forwarding for SSO.
	// When true, muster forwards the session's upstream dex ID token (or, for
	// sessions established by a trusted-issuer bearer, that IdP-issued bearer)
	// to this server byte-identical, instead of triggering a separate OAuth
	// flow. Every forwarded token is issued by the IdP (dex); muster is not
	// an identity provider, never signs tokens, and no backend is ever
	// configured to trust a muster JWKS. The downstream server must trust the
	// IdP's issuer/JWKS (e.g. muster's client ID in its TrustedAudiences for
	// forwarded dex ID tokens).
	//
	// The forwarded token is not audience-scoped to this server: the same
	// token is accepted by every forwardToken backend, so all forwardToken
	// backends must be equally trusted. A token's nested act claim (minted
	// by the IdP, e.g. via exchange at dex) carries the delegation chain for
	// backend authorization decisions.
	// +kubebuilder:default=false
	ForwardToken bool `json:"forwardToken,omitempty" yaml:"forwardToken,omitempty"`

	// ForwardIdentity sends the session's upstream ID token -- the token
	// ForwardToken would put in Authorization -- in the X-Muster-Id-Token
	// header on every request to this server, next to the grant of its pinned
	// authorization server, which Authorization keeps carrying unchanged. It
	// is for a server that acts for the person on two systems: one through the
	// pinned grant (a GitHub App user token, say) and one through calls back
	// with the person's own identity (their Kubernetes access). The token is
	// read on every request, so a refreshed one is sent once the session holds
	// it; a session without an upstream ID token sends no header, and a server
	// without this field never receives it.
	//
	// Only valid with Type "oauth" and AuthorizationServer set. RequiredAudiences
	// of such a server are requested at login as for a ForwardToken server, so
	// the forwarded ID token carries them.
	//
	// The forwarded ID token is not audience-scoped to this server, as with
	// ForwardToken: the same token is accepted by every backend that trusts
	// its issuer and audiences, so a ForwardIdentity server must be trusted as
	// much as a ForwardToken backend.
	// +kubebuilder:default=false
	ForwardIdentity bool `json:"forwardIdentity,omitempty" yaml:"forwardIdentity,omitempty"`

	// ProviderApps names the provider Apps (muster's aggregator.providerApps)
	// whose grants this server receives. On every request muster attaches the
	// access token of each named App the person granted, in the header
	// X-Muster-Grant-<app>, refreshed ahead of its expiry; an App the person
	// did not grant sends no header. A tool result that names missing Apps
	// ({"status": "grant_required", "apps": [...]} in structuredContent) is
	// answered auth_required with each App's sign-in link. The person's
	// connection is made as the person, so this needs ForwardToken or
	// ForwardIdentity.
	// +listType=set
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`
	ProviderApps []string `json:"providerApps,omitempty" yaml:"providerApps,omitempty"`

	// RequiredAudiences specifies additional audience(s) that the forwarded ID token
	// should contain. When ForwardToken is true, muster will request these audiences
	// from the upstream IdP (e.g., Dex) using cross-client scopes.
	//
	// This is used when the downstream server requires tokens with specific audiences,
	// for example when forwarding tokens to Kubernetes for OIDC authentication:
	//   requiredAudiences:
	//     - "dex-k8s-authenticator"
	//
	// At user authentication, muster collects all requiredAudiences from MCPServers
	// with forwardToken: true or forwardIdentity: true and requests them all
	// from the IdP.
	RequiredAudiences []string `json:"requiredAudiences,omitempty" yaml:"requiredAudiences,omitempty"`

	// TokenExchange enables SSO via RFC 8693 Token Exchange for cross-cluster SSO.
	// When configured, muster exchanges its local token for a token valid on the
	// remote cluster's Identity Provider (e.g., Dex).
	//
	// Use TokenExchange when:
	//   - The remote cluster has its own Dex instance
	//   - The remote Dex is configured with an OIDC connector for muster's Dex
	//   - You need a token issued by the remote cluster's IdP (not just forwarded)
	//
	// Token exchange takes precedence over ForwardToken if both are configured.
	TokenExchange *TokenExchangeConfig `json:"tokenExchange,omitempty" yaml:"tokenExchange,omitempty"`

	// AuthorizationServer is an opt-out for backends that don't publish RFC 9728
	// Protected Resource Metadata. When set, muster's per-server OAuth login flow
	// (core_auth_login) skips PRM probing and uses these values directly. muster
	// logs each override use at INFO so non-compliance is observable.
	//
	// This override does NOT bypass mcp-go's connect-time PRM probe; backends
	// without RFC 9728 metadata still reconcile to "Auth Required" on first
	// connect, then transition to "Connected" after `muster auth login`.
	//
	// Setting AuthorizationServer does NOT change the RFC 8707 `resource`
	// parameter — that remains driven by the MCP server URL.
	//
	// AuthorizationServer is mutually exclusive with ForwardToken: true and
	// TokenExchange.Enabled: true. The CRD admission rules above reject any
	// CR that combines them. Only valid when Type is "oauth". A server that
	// needs the session's ID token next to the pinned grant sets
	// ForwardIdentity instead.
	//
	// Use case: Atlassian Remote MCP and similar backends that publish RFC 8414
	// metadata at their resource origin instead of via RFC 9728.
	AuthorizationServer *MCPServerAuthAuthorizationServer `json:"authorizationServer,omitempty" yaml:"authorizationServer,omitempty"`

	// SigV4 configures AWS Signature Version 4 request signing. Required when
	// Type is "sigv4", and rejected otherwise.
	//
	// Unlike the OAuth mechanisms above, this is a machine identity: every
	// request signs as muster itself, not as the calling user, so it never
	// touches the session-scoped client machinery. Only valid together with
	// spec.type "streamable-http".
	//
	// ForwardToken and TokenExchange are rejected alongside it by the rule
	// above. AuthorizationServer needs no rule of its own: it already requires
	// Type "oauth", which the sigv4 pairing rule excludes.
	SigV4 *MCPServerSigV4 `json:"sigv4,omitempty" yaml:"sigv4,omitempty"`

	// PrincipalAudience is this server's client ID at muster's Dex. Set, the
	// server is one for the organization principal of its namespace
	// (muster's aggregator.oauth.server.organizationPrincipals): muster
	// reaches it on the principal's own connection with the principal's token,
	// and a person only through grantApp, with the person's own grant of a
	// provider App. No Dex identity of a person ever goes to it.
	//
	// On every request of the principal's connection muster sends
	// `Authorization: Bearer <ID token>`, the principal's token from muster's
	// Dex for this audience (client credentials with the scope
	// audience:server:client_id:<principalAudience>), renewed before it
	// expires. Its iss is muster's Dex, its aud
	// [<principalAudience>, <principal's client ID>], its azp the principal's
	// client ID and its sub Dex's encoding of that client; it names no
	// organization, so the server maps azp to the organization in its own
	// configuration. Dex issues it only when this client lists the
	// principal's client in its trustedPeers.
	//
	// muster sends it only to a URL the platform lists for this audience in
	// its own configuration (aggregator.oauth.server.principalAudiences);
	// any other server is Failed (reason PrincipalAudienceNotAllowed) and
	// muster obtains no token for it.
	//
	// Allowed in an organization's namespace. Only with type
	// "streamable-http" and auth type "none", and with none of the person's
	// identity: forwardToken, forwardIdentity, tokenExchange,
	// authorizationServer, providerApps, requiredAudiences.
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9_-]+$`
	PrincipalAudience string `json:"principalAudience,omitempty" yaml:"principalAudience,omitempty"`

	// GrantApp names a provider App of muster's configuration
	// (aggregator.providerApps[].name) and lets the people who see this
	// server for the organization principal reach it too: each on a
	// connection of their own, with their own grant of the App, its access
	// token in `Authorization: Bearer`, refreshed by muster when it is due. A
	// person who has not granted the App is answered auth_required with the
	// App's sign-in (core_auth_login app=<grantApp>), and the server connects
	// once they have granted it.
	//
	// muster sends the grant only to a URL the platform lists for the App in
	// its own configuration (aggregator.providerApps[].serverURLs); a server
	// naming an App that is not configured, or at a URL the App does not
	// list, is Failed (reason GrantAppNotAllowed) and muster reads no grant
	// for it.
	//
	// Only next to principalAudience. Allowed in an organization's namespace.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`
	GrantApp string `json:"grantApp,omitempty" yaml:"grantApp,omitempty"`
}

// MCPServerSigV4 configures AWS Signature Version 4 signing for an MCP server.
//
// Everything here is AWS-specific because SigV4 is AWS. MCPServerAuth.Type is
// an enum, so another provider's signing scheme gets its own sub-struct rather
// than sharing these fields.
//
// +kubebuilder:validation:XValidation:rule="!has(self.sourceIdentity) || has(self.roleArn)",message="sourceIdentity needs roleArn: STS sets a source identity only when a role is assumed"
type MCPServerSigV4 struct {
	// Region is the SigV4 signing region. It must match the region in URL,
	// because the signature's credential scope is checked against the
	// endpoint. This is not the region the backend operates in — that is
	// MCPServerSpec.RequestMeta.
	// +kubebuilder:validation:Required
	Region string `json:"region" yaml:"region"`

	// Service is the SigV4 signing service name. It defaults to the first
	// hostname label of URL, which is how AWS's own clients derive it:
	// aws-mcp.eu-central-1.api.aws signs as service "aws-mcp".
	Service string `json:"service,omitempty" yaml:"service,omitempty"`

	// RoleARN, when set, is assumed from the pod's base credentials before
	// signing. Leave empty to sign as the pod's own identity.
	RoleARN string `json:"roleArn,omitempty" yaml:"roleArn,omitempty"`

	// SourceIdentity "caller" uses separate role sessions per caller and sets the
	// caller's subject as the session's STS source identity, so CloudTrail
	// records who made each call and a trust policy can require it through
	// sts:SourceIdentity. A request with no caller, such as the initialize
	// muster sends on connect, carries "muster-aggregator". Every caller still
	// gets RoleARN's permissions. Both muster's identity policy and RoleARN's
	// trust policy must allow sts:SetSourceIdentity, or AssumeRole fails.
	// +kubebuilder:validation:Enum=caller
	SourceIdentity string `json:"sourceIdentity,omitempty" yaml:"sourceIdentity,omitempty"`
}

// MCPServerAuthAuthorizationServer pins the OAuth authorization server for an
// MCP server when RFC 9728 PRM discovery is unavailable.
//
// Three optional additions turn the pin into a full description of an
// authorization server muster cannot discover or register with on its own,
// GitHub being the prompting case: it publishes no RFC 8414 metadata, accepts
// neither Client ID Metadata Documents nor RFC 7591 registration, and issues
// user tokens that belong to the person rather than to one login session.
//
// +kubebuilder:validation:XValidation:rule="has(self.authorizationEndpoint) == has(self.tokenEndpoint)",message="authorizationEndpoint and tokenEndpoint must be set together"
// +kubebuilder:validation:XValidation:rule="!has(self.expectedIssuer) || has(self.authorizationEndpoint)",message="expectedIssuer needs authorizationEndpoint and tokenEndpoint"
type MCPServerAuthAuthorizationServer struct {
	// Issuer is the OAuth 2.0 / OIDC issuer URL of the authorization server
	// the sign-in runs against, and the identity the session's grants are
	// filed under. It takes precedence over the authorization server the
	// endpoint's own RFC 9728 metadata names: the browser flow, the token
	// store, the connection and core_auth_logout all use this issuer, so an
	// endpoint that accepts tokens from an authorization server other than the
	// one it advertises is pinned by naming the accepting one here. It may be
	// muster's own identity provider; muster keeps the session's login token
	// apart from the grant. A change to this field takes effect on the next
	// core_auth_login, without a restart.
	// muster fetches AS metadata via the existing OAuth client, which performs
	// RFC 8414 / OIDC discovery against this issuer -- unless
	// AuthorizationEndpoint and TokenEndpoint are set, in which case no
	// discovery happens and the issuer is only that identity. When the
	// authorization server publishes a different issuer identifier than the
	// identity pinned here, set ExpectedIssuer.
	// +kubebuilder:validation:Required
	Issuer IssuerURL `json:"issuer" yaml:"issuer"`

	// AuthorizationEndpoint is the authorization server's authorization
	// endpoint. Set it together with TokenEndpoint for an authorization server
	// that publishes no RFC 8414 / OIDC discovery document (GitHub:
	// https://github.com/login/oauth/authorize). muster then performs no
	// discovery for this issuer and assumes S256 PKCE support, which the
	// operator asserts by pinning the endpoints.
	AuthorizationEndpoint IssuerURL `json:"authorizationEndpoint,omitempty" yaml:"authorizationEndpoint,omitempty"`

	// TokenEndpoint is the authorization server's token endpoint (GitHub:
	// https://github.com/login/oauth/access_token). See AuthorizationEndpoint.
	TokenEndpoint IssuerURL `json:"tokenEndpoint,omitempty" yaml:"tokenEndpoint,omitempty"`

	// ExpectedIssuer is the issuer identifier the authorization server itself
	// publishes and puts in the RFC 9207 `iss` parameter of its authorization
	// responses, when that differs from Issuer. Issuer stays the identity the
	// grants are filed under; ExpectedIssuer only decides which value a
	// present `iss` on the callback has to equal. Set it when several
	// MCPServers pin one authorization server under different identities so
	// their grants stay apart -- two GitHub Apps, say: each is pinned under
	// its own identity (https://github.com/apps/<slug>) with ExpectedIssuer
	// https://github.com/login/oauth, the issuer GitHub sends. Needs
	// AuthorizationEndpoint and TokenEndpoint. Default: Issuer.
	ExpectedIssuer IssuerURL `json:"expectedIssuer,omitempty" yaml:"expectedIssuer,omitempty"`

	// RevocationEndpoint is the authorization server's RFC 7009 token
	// revocation endpoint. When the person disconnects a subject-scoped grant
	// (core_auth_logout), muster revokes its refresh and access tokens there
	// before dropping its copy, so the provider stops honouring them and the
	// next sign-in asks for consent again. Default: the revocation_endpoint
	// of the authorization server's metadata; set it for one whose metadata
	// names none or is pinned through AuthorizationEndpoint and TokenEndpoint
	// (GitLab: https://gitlab.example.com/oauth/revoke). Without either, the
	// grant stays valid at the provider until it expires.
	RevocationEndpoint IssuerURL `json:"revocationEndpoint,omitempty" yaml:"revocationEndpoint,omitempty"`

	// ClientCredentialsSecretRef references a Kubernetes Secret holding a
	// client registered with this authorization server out of band (a GitHub
	// App or OAuth App). When set, muster identifies itself with these
	// credentials instead of its Client ID Metadata Document or a dynamic
	// registration -- the only option against an authorization server that
	// supports neither. The secret carries `client-id` and `client-secret`
	// (key names configurable in the reference).
	ClientCredentialsSecretRef *ClientCredentialsSecretRef `json:"clientCredentialsSecretRef,omitempty" yaml:"clientCredentialsSecretRef,omitempty"`

	// GrantScope decides whom a token obtained from this authorization server
	// belongs to. `session` (the default) keeps today's behavior: the token is
	// bound to the login session that completed the browser flow, so every new
	// session signs in again. `subject` files the token under the user's
	// identity as well, so any later session of the same person -- another
	// client, a re-login, a front-end whose bearer rotates -- reuses the grant
	// without a new consent, until the person signs out of this server
	// (`core_auth_logout`) or everywhere. Use `subject` for external accounts
	// the person owns (GitHub), never for tokens that carry session-specific
	// authority. MCPServerAuth.GrantScope says the same for a server that
	// discovers its authorization server instead of pinning it.
	// +kubebuilder:validation:Enum=session;subject
	GrantScope string `json:"grantScope,omitempty" yaml:"grantScope,omitempty"`

	// Scopes is the OAuth scope parameter value (RFC 6749 §3.3 wire format:
	// space-separated scope tokens). Matches existing TokenExchangeConfig.Scopes.
	// +optional
	Scopes string `json:"scopes,omitempty" yaml:"scopes,omitempty"`
}

// TokenExchangeConfig configures RFC 8693 Token Exchange for cross-cluster SSO.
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
//
// +kubebuilder:validation:XValidation:rule="!has(self.idJAG) || (self.enabled && (has(self.dexTokenEndpoint) ? has(self.connectorId) && has(self.clientCredentialsSecretRef) : !has(self.expectedIssuer) && !has(self.clientCredentialsSecretRef)))",message="ID-JAG requires enabled exchange; dexTokenEndpoint needs connectorId and clientCredentialsSecretRef, and without it muster's own Dex client is used"
type TokenExchangeConfig struct {
	// IDJAG obtains the backend's own access token with an identity assertion grant.
	// +optional
	IDJAG *IDJAGConfig `json:"idJAG,omitempty" yaml:"idJAG,omitempty"`

	// Enabled determines whether token exchange should be attempted.
	// +kubebuilder:default=false
	Enabled bool `json:"enabled,omitempty" yaml:"enabled,omitempty"`

	// DexTokenEndpoint is the URL used to connect to the remote cluster's Dex token endpoint.
	// This may differ from the issuer URL when access goes through a proxy.
	// Required when Enabled is true and IDJAG is unset. With IDJAG it is
	// optional: set, the caller's token is exchanged here first, through
	// ConnectorID and with ClientCredentialsSecretRef, and the ID-JAG is
	// requested here with the result, so callers whose token was issued to
	// another client or by another Dex are served too.
	// Example: https://dex.cluster-b.example.com/token (direct)
	// Example: https://dex-cluster.proxy.example.com/token (via proxy)
	// +kubebuilder:validation:Pattern=`^https://[^\s/$.?#].[^\s]*$`
	DexTokenEndpoint string `json:"dexTokenEndpoint,omitempty" yaml:"dexTokenEndpoint,omitempty"`

	// ExpectedIssuer is the expected issuer URL in the exchanged token's "iss" claim.
	// This should match the remote Dex's configured issuer URL.
	// When access goes through a proxy, this differs from DexTokenEndpoint.
	// If not specified, the issuer is derived from DexTokenEndpoint (backward compatible).
	// Example: https://dex.cluster-b.example.com
	// +kubebuilder:validation:Pattern=`^https://[^\s/$.?#].[^\s]*$`
	ExpectedIssuer string `json:"expectedIssuer,omitempty" yaml:"expectedIssuer,omitempty"`

	// ConnectorID is the ID of the OIDC connector on the remote Dex that
	// trusts the local cluster's Dex, sent as Dex's connector_id parameter.
	// Required for a person's exchange. A delegated caller's exchange sends
	// none: it goes to the Dex that issued the delegated token, which verifies
	// it with its own keys, so a server only delegated callers reach may leave
	// it empty. With IDJAG and no DexTokenEndpoint it is optional: unset, no
	// connector_id is sent and Dex reads the connector from the subject token;
	// set, Dex serves only people signed in through that connector.
	// Example: "cluster-a-dex"
	// +kubebuilder:validation:Pattern="^[a-zA-Z][a-zA-Z0-9_-]*$"
	ConnectorID string `json:"connectorId,omitempty" yaml:"connectorId,omitempty"`

	// Scopes are permissions at the target authorization server. With IDJAG,
	// these are backend permissions; empty leaves the IdP's default policy.
	// Legacy ID-token exchanges default to "openid profile email groups" at runtime.
	Scopes string `json:"scopes,omitempty" yaml:"scopes,omitempty"`

	// ClientCredentialsSecretRef references a Kubernetes Secret containing
	// client credentials for authenticating with the remote Dex's token endpoint.
	// This is required when the remote Dex requires client authentication for
	// token exchange (RFC 8693).
	//
	// The secret should contain:
	//   - client-id: The OAuth client ID registered on the remote Dex
	//   - client-secret: The OAuth client secret for authentication
	//
	// Example secret:
	//
	//	apiVersion: v1
	//	kind: Secret
	//	metadata:
	//	  name: grizzly-token-exchange-credentials
	//	  namespace: muster
	//	type: Opaque
	//	stringData:
	//	  client-id: muster-token-exchange
	//	  client-secret: <secret-value>
	ClientCredentialsSecretRef *ClientCredentialsSecretRef `json:"clientCredentialsSecretRef,omitempty" yaml:"clientCredentialsSecretRef,omitempty"`
}

// ClientCredentialsSecretRef references a Kubernetes Secret containing
// OAuth client credentials for token exchange authentication.
type ClientCredentialsSecretRef struct {
	// Name is the name of the Kubernetes Secret.
	// Required.
	Name string `json:"name" yaml:"name"`

	// Namespace is the Kubernetes namespace where the secret is located.
	// If not specified, defaults to the MCPServer's namespace. An MCPServer
	// outside muster's own namespace may name only its own namespace here;
	// muster refuses the server otherwise.
	Namespace string `json:"namespace,omitempty" yaml:"namespace,omitempty"`

	// ClientIDKey is the key in the secret data that contains the client ID.
	// Defaults to "client-id" if not specified.
	// +kubebuilder:default="client-id"
	ClientIDKey string `json:"clientIdKey,omitempty" yaml:"clientIdKey,omitempty"`

	// ClientSecretKey is the key in the secret data that contains the client secret.
	// Defaults to "client-secret" if not specified.
	// +kubebuilder:default="client-secret"
	ClientSecretKey string `json:"clientSecretKey,omitempty" yaml:"clientSecretKey,omitempty"`
}

// MCPServerStateValue represents the high-level infrastructure state of an MCPServer.
// This is independent of user session state (authentication, per-user connection status).
//
// Status values reflect infrastructure availability with context-appropriate terminology:
//
// For stdio (local process) servers:
//   - Running: Process is running and responding
//   - Starting: Process is being started
//   - Stopped: Process is not running (initial state or explicitly stopped)
//   - Failed: Process crashed or cannot be started
//
// For remote (streamable-http, sse) servers:
//   - Connected: TCP connection established and authenticated
//   - AuthRequired: Server is reachable; a person signs in through muster before it connects
//   - AwaitingSession: Server is reachable and served per session with the caller's identity; no session is connected
//   - Connecting: Attempting to establish connection
//   - Disconnected: Not connected (initial state or connection closed)
//   - Failed: Endpoint unreachable (network error, DNS failure, etc.), or the token exchange is broken for every caller
type MCPServerStateValue string

const (
	// Stdio server states (local process)

	// MCPServerStateRunning indicates a stdio server process is running.
	MCPServerStateRunning MCPServerStateValue = "Running"

	// MCPServerStateStarting indicates a stdio server process is being started.
	MCPServerStateStarting MCPServerStateValue = "Starting"

	// MCPServerStateStopped indicates a stdio server process is not running.
	MCPServerStateStopped MCPServerStateValue = "Stopped"

	// Remote server states (streamable-http, sse)

	// MCPServerStateConnected indicates a remote server is reachable and authenticated.
	// The server answered muster's own initialize successfully, or -- for a
	// server whose callers bring their own credentials (forwardToken,
	// tokenExchange, an OAuth login through muster) -- a session has connected
	// with its own token. Such a server stays Connected while sessions come
	// and go: a later session's failure is reported on that session, never as
	// the server's state.
	MCPServerStateConnected MCPServerStateValue = "Connected"

	// MCPServerStateAuthRequired indicates a remote server is reachable but requires authentication.
	// The server answered muster's token-less initialize with a 401 Unauthorized, indicating
	// it IS reachable at the network level but needs OAuth authentication before it can be
	// used: a person signs in through muster (`muster auth login --server <name>`,
	// core_auth_login, the Dev Portal's Sign in) and muster holds that grant.
	MCPServerStateAuthRequired MCPServerStateValue = "Auth Required"

	// MCPServerStateAwaitingSession indicates a remote server that is served per
	// session with the caller's own identity (auth.forwardToken or
	// auth.tokenExchange) and currently has no session connected. muster's
	// token-less probe reached the endpoint (a 401, or an accepted anonymous
	// initialize that muster discards), so the server is up; muster holds no
	// connection of its own because every connection belongs to a session, and
	// there is no login to run: the caller's Dex token is forwarded or
	// exchanged when a session uses the server. The server is Connected while a
	// session holds a live connection and returns here when the last one is
	// lost. The Ready condition names the mechanism and, for token exchange,
	// when the last exchange succeeded.
	MCPServerStateAwaitingSession MCPServerStateValue = "Awaiting Session"

	// MCPServerStateConnecting indicates a connection attempt is in progress.
	MCPServerStateConnecting MCPServerStateValue = "Connecting"

	// MCPServerStateDisconnected indicates a remote server is not connected.
	MCPServerStateDisconnected MCPServerStateValue = "Disconnected"

	// Common states (both server types)

	// MCPServerStateFailed indicates infrastructure is not available.
	// For stdio: process crashed or cannot be started.
	// For http/sse: the endpoint does not answer the initialize -- network error,
	// DNS failure, timeout, an HTTP 5xx, or a 4xx other than 401 (the path is
	// not served yet, as during a rollout). Retried with backoff; the server
	// leaves Failed on its own once the endpoint answers.
	// For a server served per session through token exchange, also: the
	// client credentials Secret is missing or unreadable (retried with backoff
	// until it exists), or a caller's exchange failed in a way that is the
	// server's -- the token endpoint did not answer, the client credentials
	// were rejected (invalid_client), the connector is unknown. Such a server
	// leaves Failed on the next successful exchange, on a restart or on a
	// spec change; the Ready condition's reason names the class.
	MCPServerStateFailed MCPServerStateValue = "Failed"
)

// MCPServerStatus defines the observed state of MCPServer.
//
// This status reflects server-side observable state including auth requirements.
// It captures infrastructure connectivity as well as whether the server demands
// authentication (e.g. "Auth Required"). Per-user session state (which specific
// user is authenticated, token expiry, etc.) is tracked separately in the
// Session Registry (internal/aggregator/session_registry.go).
//
// Server-Side State (CRD):
//   - State: Running/Connected/Starting/Connecting/Stopped/Disconnected/Auth Required/Awaiting Session/Failed
//   - Conditions: Standard K8s conditions for detailed status
//
// Per-User Session State (Session Registry):
//   - ConnectionStatus: Connected, PendingAuth, Failed (per-user)
//   - AuthStatus: Authenticated, AuthRequired, TokenExpired (per-user)
//   - AvailableTools: Tools visible to this specific user
type MCPServerStatus struct {
	// State represents the high-level infrastructure state of the MCP server.
	// This is independent of user session state (authentication, connection status).
	//
	// For stdio servers: Running, Starting, Stopped, Failed
	// For remote servers: Connected, Auth Required, Awaiting Session, Connecting, Disconnected, Failed
	// +kubebuilder:validation:Enum=Running;Starting;Stopped;Connected;Auth Required;Awaiting Session;Connecting;Disconnected;Failed
	State MCPServerStateValue `json:"state,omitempty" yaml:"state,omitempty"`

	// LastError contains any error message from the most recent server operation.
	// Note: Per-user authentication errors are tracked in the Session Registry,
	// not here. This field only contains infrastructure-level errors.
	LastError string `json:"lastError,omitempty" yaml:"lastError,omitempty"`

	// LastConnected indicates when the server was last successfully connected
	LastConnected *metav1.Time `json:"lastConnected,omitempty" yaml:"lastConnected,omitempty"`

	// RestartCount tracks how many times this server has been restarted (stdio only)
	RestartCount int `json:"restartCount,omitempty" yaml:"restartCount,omitempty"`

	// ConsecutiveFailures tracks the number of consecutive connection failures.
	// This is used for exponential backoff and to identify unreachable servers.
	// Reset to 0 when a connection succeeds.
	ConsecutiveFailures int `json:"consecutiveFailures,omitempty" yaml:"consecutiveFailures,omitempty"`

	// LastAttempt indicates when the last connection attempt was made.
	// Used with ConsecutiveFailures to implement exponential backoff.
	LastAttempt *metav1.Time `json:"lastAttempt,omitempty" yaml:"lastAttempt,omitempty"`

	// NextRetryAfter indicates the earliest time when the next retry should be attempted.
	// The wait doubles with every consecutive failure, starting at 30 seconds,
	// and is capped (2 minutes by default) so a recovered upstream is noticed
	// within the cap plus the retry tick, however long the outage lasted.
	// Absent while no retry is scheduled.
	NextRetryAfter *metav1.Time `json:"nextRetryAfter,omitempty" yaml:"nextRetryAfter,omitempty"`

	// LastFailureHTTPStatus is the HTTP status code the endpoint answered the
	// most recent failed connection attempt with, for example 504 from a
	// gateway in front of the server or 404 from a backend whose route is
	// not served yet. Absent when the attempt got no HTTP response at all
	// (connection refused, DNS failure, timeout) or the last attempt
	// succeeded. Together with LastError it tells an upstream outage from an
	// endpoint nothing listens on.
	LastFailureHTTPStatus int `json:"lastFailureHTTPStatus,omitempty" yaml:"lastFailureHTTPStatus,omitempty"`

	// LastRestartedAt mirrors the spec.restartRequestedAt value most recently
	// processed by the reconciler. A restart is performed only when the two
	// differ (spec-is-desired / status-is-observed idiom, issue #1055).
	LastRestartedAt *metav1.Time `json:"lastRestartedAt,omitempty" yaml:"lastRestartedAt,omitempty"`

	// Icon is the icon the server declares in its initialize result,
	// otherwise a built-in brand icon when spec.url is on a known brand
	// domain, or is in-cluster and names a known brand as service,
	// namespace or first path segment. It is a data: URI (data:<mime>;base64,...) of type
	// image/svg+xml, image/png, image/jpeg or image/webp; the whole data: URI
	// is at most 65536 characters. SVG icons are sanitised (allowlist) before
	// they are stored. Absent when there is neither.
	// Render only as an image (e.g. <img src>); never inline the markup.
	// +optional
	// +kubebuilder:validation:MaxLength=65536
	// +kubebuilder:validation:Pattern=`^data:image/(svg\+xml|png|jpeg|webp);base64,[A-Za-z0-9+/]+={0,2}$`
	Icon string `json:"icon,omitempty" yaml:"icon,omitempty"`

	// Conditions represent the latest available observations of the MCPServer's current state.
	// Standard condition types:
	//   - Ready: True while the server is reachable (Running, Connected, Auth
	//     Required, Awaiting Session), False otherwise. The reason is the state
	//     in one word (Connected, AwaitingSession, AuthRequired, Connecting,
	//     Disconnected, Suspended, Failed) or, for a server Failed by its token
	//     exchange, the class of the failure (TokenExchangeCredentials,
	//     TokenExchangeEndpoint, TokenExchangeConnector). The message explains
	//     the state: for Awaiting Session the per-session mechanism, the token
	//     endpoint and connector, and when the last exchange succeeded; for
	//     Failed the error.
	Conditions []metav1.Condition `json:"conditions,omitempty" yaml:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=mcps
// +kubebuilder:printcolumn:name="Type",type="string",JSONPath=".spec.type"
// +kubebuilder:printcolumn:name="URL",type="string",JSONPath=".spec.url"
// +kubebuilder:printcolumn:name="AutoStart",type="boolean",JSONPath=".spec.autoStart"
// +kubebuilder:printcolumn:name="Status",type="string",JSONPath=".status.state"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:validation:XValidation:rule="self.spec.type != 'stdio' || has(self.spec.command)",message="command is required when type is stdio"
// +kubebuilder:validation:XValidation:rule="self.spec.type == 'stdio' || has(self.spec.url)",message="url is required when type is streamable-http or sse"
// +kubebuilder:validation:XValidation:rule="self.spec.type == 'stdio' || !has(self.spec.args)",message="args field is only allowed when type is stdio"
// +kubebuilder:validation:XValidation:rule="self.spec.type != 'stdio' || !has(self.spec.headers)",message="headers field is only allowed when type is streamable-http or sse"
// +kubebuilder:validation:XValidation:rule="self.spec.type != 'stdio' || !has(self.spec.requestMeta)",message="requestMeta field is only allowed when type is streamable-http or sse"
// +kubebuilder:validation:XValidation:rule="self.spec.type != 'stdio' || !has(self.spec.meta)",message="meta field is only allowed when type is streamable-http or sse"
// +kubebuilder:validation:XValidation:rule="self.spec.type != 'stdio' || !has(self.spec.headersFrom)",message="headersFrom field is only allowed when type is streamable-http or sse"
// +kubebuilder:validation:XValidation:rule="self.spec.type == 'stdio' || !has(self.spec.env)",message="env field is only allowed when type is stdio: put a remote server's credential in a Secret and refer to it in headersFrom"
// +kubebuilder:validation:XValidation:rule="!has(self.spec.auth) || !has(self.spec.auth.sigv4) || self.spec.type == 'streamable-http'",message="auth.sigv4 is only allowed when type is streamable-http"
// +kubebuilder:validation:XValidation:rule="!has(self.spec.auth) || !has(self.spec.auth.principalAudience) || self.spec.type == 'streamable-http'",message="auth.principalAudience is only allowed when type is streamable-http"

// MCPServer is the Schema for the mcpservers API
type MCPServer struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   MCPServerSpec   `json:"spec,omitempty"`
	Status MCPServerStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// MCPServerList contains a list of MCPServer
type MCPServerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MCPServer `json:"items"`
}

func init() {
	SchemeBuilder.Register(&MCPServer{}, &MCPServerList{})
}
