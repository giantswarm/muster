package aggregator

import (
	"context"
	"sync"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
	configPkg "github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/mcpserver"

	"github.com/mark3labs/mcp-go/mcp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MCPClient defines the interface for MCP client operations.
// This interface abstracts the underlying MCP client implementation
// and will be implemented by the client in the mcpserver package.
// It provides all necessary operations for interacting with MCP servers
// including initialization, tool execution, and resource/prompt access.
type MCPClient interface {
	// Initialize establishes the connection and performs protocol handshake.
	// This must be called before any other operations on the client.
	// Returns an error if the handshake fails or connection cannot be established.
	Initialize(ctx context.Context) error

	// Close cleanly shuts down the client connection.
	// This should be called when the client is no longer needed
	// to ensure proper cleanup of resources.
	Close() error

	// ListTools returns all available tools from the server.
	// This is used to discover what capabilities the server provides.
	ListTools(ctx context.Context) ([]mcp.Tool, error)

	// CallTool executes a specific tool and returns the result.
	// The name arg should match one of the tools returned by ListTools.
	// The args arg contains the tool-specific arguments as key-value pairs.
	CallTool(ctx context.Context, name string, args map[string]interface{}) (*mcp.CallToolResult, error)

	// ListResources returns all available resources from the server.
	// Resources are data sources that can be read by the client.
	ListResources(ctx context.Context) ([]mcp.Resource, error)

	// ReadResource retrieves a specific resource by its URI.
	// The URI should match one of the resources returned by ListResources.
	ReadResource(ctx context.Context, uri string) (*mcp.ReadResourceResult, error)

	// ListPrompts returns all available prompts from the server.
	// Prompts are templates or structured text that can be retrieved and used.
	ListPrompts(ctx context.Context) ([]mcp.Prompt, error)

	// GetPrompt retrieves a specific prompt with optional arguments.
	// The name should match one of the prompts returned by ListPrompts.
	// Args can be used to customize the prompt content.
	GetPrompt(ctx context.Context, name string, args map[string]interface{}) (*mcp.GetPromptResult, error)

	// Ping checks if the server is responsive.
	// This is used for health checking and connection validation.
	Ping(ctx context.Context) error

	// OnNotification registers a handler for server-pushed JSON-RPC
	// notifications (e.g. notifications/tools/list_changed).
	OnNotification(handler func(mcp.JSONRPCNotification))

	// ServerCapabilities returns the capabilities the server declared in its
	// initialize result, the zero value before a successful Initialize. A
	// re-listing asks only for what was declared: resources/list and
	// prompts/list are reserved for servers that offer them.
	ServerCapabilities() mcp.ServerCapabilities
}

// ServerRegistration carries the configuration needed to register a backend
// MCP server with the aggregator. Use this struct instead of passing fields
// positionally to avoid silent swaps between same-typed identifiers
// (toolPrefix, family, name) that the type system would otherwise tolerate.
type ServerRegistration struct {
	// Name is the unique identifier for the server within the aggregator.
	Name string

	// Namespace is the Kubernetes namespace of the MCPServer resource behind
	// this registration. It becomes ServerInfo.Namespace: the default for the
	// server's Secret references (clientCredentialsSecretRef) and the namespace
	// its events are filed under. Empty in filesystem mode, where ServerInfo
	// falls back to "default".
	Namespace string

	// UID is the Kubernetes UID of the MCPServer resource (api.MCPServer.UID).
	// A server outside muster's namespace is adopted by it before it
	// registers (adoptTenantServer). Empty in filesystem mode.
	UID string

	// CreatedAt is the creation time of the MCPServer resource
	// (api.MCPServer.CreatedAt). Zero in filesystem mode.
	CreatedAt time.Time

	// ToolPrefix is the per-server tool prefix used when Family is nil.
	// Pattern: {musterPrefix}_{toolPrefix-or-name}_{toolName}.
	ToolPrefix string

	// Family declares that this server is an instance of a family of
	// equivalent servers. When set, tools are exposed as
	// {musterPrefix}_{family.Name}_{toolName} with a required parameter
	// named by family.InstanceArg.
	Family *api.MCPServerFamily

	// Timeout is the server's spec.timeout, the budget every operation on a
	// session-scoped client runs under; zero means the client's default.
	Timeout time.Duration

	// MaxCallDuration is the server's spec.progress.maxDuration, how long progress
	// may keep a tool call on a session-scoped client going.
	MaxCallDuration time.Duration
}

// PendingAuthRegistration carries the configuration needed to register a
// backend MCP server that is reachable but requires OAuth authentication
// before its tools can be exposed. AuthConfig may be nil; an empty
// AuthConfig is equivalent to a nil one — both mark the server as requiring
// per-session authentication.
type PendingAuthRegistration struct {
	ServerRegistration

	// URL is the remote server endpoint.
	URL string

	// AuthInfo carries the OAuth metadata returned in the 401 response.
	AuthInfo *AuthInfo

	// AuthConfig describes how to forward or exchange tokens, when set.
	AuthConfig *api.MCPServerAuth

	// RequestMeta carries MCPServer.RequestMeta to the session-scoped clients.
	// See api.PendingAuthRegistration.RequestMeta.
	RequestMeta map[string]string

	// Headers carries MCPServer.Headers to the session-scoped clients. See
	// api.PendingAuthRegistration.Headers.
	Headers map[string]string

	// HeadersFrom carries MCPServer.HeadersFrom to the session-scoped clients.
	// See api.PendingAuthRegistration.HeadersFrom.
	HeadersFrom []api.MCPServerHeaderFrom
}

// ServerInfo contains information about a registered MCP server.
// This structure maintains both the connection details and cached
// capabilities for efficient access. It is thread-safe for concurrent
// access to cached data.
type ServerInfo struct {
	// Name is the unique identifier for this server within the aggregator
	Name string

	// Namespace is the Kubernetes namespace for this server.
	// This is used for event emission and resource references.
	// Defaults to "default" if not specified.
	Namespace string

	// UID is the Kubernetes UID of the server's MCPServer object
	// (ServerRegistration.UID). Empty in filesystem mode.
	UID string

	// CreatedAt is the creation time of the server's MCPServer object
	// (ServerRegistration.CreatedAt); issuerOwner orders by it. Zero in
	// filesystem mode.
	CreatedAt time.Time

	// Client is the MCP client instance used to communicate with the server
	Client MCPClient

	// LastUpdate tracks when the server information was last refreshed
	LastUpdate time.Time

	// RegisteredAt records when this registry entry was created (set once by
	// Register/RegisterPendingAuth, never refreshed). Deregistration requests
	// skip entries created after the request began, so a concurrent
	// re-registration is not clobbered by a stale deregister.
	RegisteredAt time.Time

	// ToolPrefix is the configured prefix for tools from this server.
	// This is used for name collision resolution.
	ToolPrefix string

	// Family, when set, declares that this server is an instance of a
	// family of equivalent servers. Tools from all servers in the same family
	// are exposed as {musterPrefix}_{family.Name}_{toolName} with a required
	// parameter named by family.InstanceArg selecting the instance.
	Family *api.MCPServerFamily

	// URL is the server endpoint URL (for remote servers)
	URL string

	// AuthInfo contains OAuth information if authentication is required.
	// This is populated when a 401 is received during initialization.
	AuthInfo *AuthInfo

	// AuthConfig contains the authentication configuration for this server.
	// This is used to determine token forwarding behavior for SSO.
	// Immutable after registration — set once by RegisterPendingAuthWithConfig
	// and never modified, so RequiresSessionAuth() is safe without locking.
	AuthConfig *api.MCPServerAuth

	// RequestMeta holds the MCPServer.RequestMeta entries that every
	// session-scoped client for this server adds to params._meta. Immutable
	// after registration, like AuthConfig, so readers need no lock.
	RequestMeta map[string]string

	// Headers holds the MCPServer.Headers entries every session-scoped client
	// of this server sends with each request, next to the session's own
	// Authorization header. See api.PendingAuthRegistration.Headers.
	Headers map[string]string

	// HeadersFrom holds the MCPServer.HeadersFrom references. A session-scoped
	// client reads their values from the Secrets when it connects
	// (sessionHeaders); the values are never kept here.
	HeadersFrom []api.MCPServerHeaderFrom

	// Timeout is the budget every operation on a session-scoped client of this
	// server runs under: the server's spec.timeout, zero for the client's default.
	Timeout time.Duration

	// MaxCallDuration is the server's spec.progress.maxDuration, how long progress
	// may keep a tool call on a session-scoped client going.
	MaxCallDuration time.Duration

	// Cached capabilities - these are updated periodically to avoid
	// repeated calls to the backend server for performance
	mu        sync.RWMutex
	Tools     []mcp.Tool     // Cached list of available tools
	Resources []mcp.Resource // Cached list of available resources
	Prompts   []mcp.Prompt   // Cached list of available prompts
	// Events are the MCP event types the server lists, nil for a server
	// without the events extension (registry_events.go).
	Events []api.MCPEventType

	// rolledAt is when the aggregator last saw this server's backend change
	// underneath it: a connection whose MCP session the backend had forgotten
	// (a new process behind the address), or a listing that answered
	// differently from the one before. A session's cached capabilities
	// listed before it describe the old process and are re-listed on the
	// session's next read (catalogue_freshness.go). Zero until a change was
	// seen; kept for this process's lifetime.
	rolledAt time.Time
	// toolsVersion counts UpdateTools calls, so a session catalogue built
	// from the old tool list is not served after the server's tools changed.
	toolsVersion uint64
	// serial tells this registry entry from an earlier one under the same
	// name, so a session catalogue built before the server was registered
	// again is not served. Set once, before the entry is stored.
	serial uint64
}

// rollCoalesce is how close two signs of a backend change have to be to count
// as one change: a recovered session and the listing it enabled arrive
// moments apart, and a backend does not roll twice within a second.
const rollCoalesce = time.Second

// MarkRolled records that the server's backend was seen to have changed at
// now (on the process clock) and reports whether that is news: false when a
// change was recorded within rollCoalesce of it already.
func (s *ServerInfo) MarkRolled() bool {
	now := clock.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Sub(s.rolledAt) < rollCoalesce {
		return false
	}
	s.rolledAt = now
	return true
}

// RolledAt returns when the server's backend was last seen to have changed,
// or the zero time when it never was in this process's lifetime.
func (s *ServerInfo) RolledAt() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.rolledAt
}

// PredatesRoll reports whether capabilities listed at listedAt describe the
// server's backend from before the change last seen: they are stale and are
// re-listed before they are served.
func (s *ServerInfo) PredatesRoll(listedAt time.Time) bool {
	return listedAt.Before(s.RolledAt())
}

// UpdateTools safely updates the server's cached tool list.
// This method is thread-safe and should be used whenever
// the server's available tools change.
func (s *ServerInfo) UpdateTools(tools []mcp.Tool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Tools = tools
	s.toolsVersion++
}

// Tool returns the server's own tool named name from its cached list.
func (s *ServerInfo) Tool(name string) (mcp.Tool, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, t := range s.Tools {
		if t.Name == name {
			return t, true
		}
	}
	return mcp.Tool{}, false
}

// UpdateResources safely updates the server's cached resource list.
// This method is thread-safe and should be used whenever
// the server's available resources change.
func (s *ServerInfo) UpdateResources(resources []mcp.Resource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Resources = resources
}

// UpdatePrompts safely updates the server's cached prompt list.
// This method is thread-safe and should be used whenever
// the server's available prompts change.
func (s *ServerInfo) UpdatePrompts(prompts []mcp.Prompt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Prompts = prompts
}

// GetStatus returns the current service state from the canonical service registry.
// Returns api.StateUnknown if the service is not found in the registry.
func (s *ServerInfo) GetStatus() api.ServiceState {
	registry := api.GetServiceRegistry()
	if registry == nil {
		return api.StateUnknown
	}
	svc, ok := registry.Get(s.Name)
	if !ok {
		return api.StateUnknown
	}
	return svc.GetState()
}

// RequiresSessionAuth reports whether this server uses per-session authentication.
// This is a permanent property based on the server's auth configuration,
// set during RegisterPendingAuth and never changed by connection state transitions.
func (s *ServerInfo) RequiresSessionAuth() bool {
	return s.AuthConfig != nil
}

// IsConnected reports whether the server is in an active (running/connected) state.
// Falls back to checking for a live client when the service registry
// has no entry (e.g. servers registered directly via Register).
func (s *ServerInfo) IsConnected() bool {
	status := s.GetStatus()
	if api.IsActiveState(status) {
		return true
	}
	s.mu.RLock()
	client := s.Client
	s.mu.RUnlock()
	if status == api.StateUnknown && client != nil {
		return true
	}
	return false
}

// IsDown reports whether the server's service is in a state from which it
// serves nothing: stopped, disconnected, failed, errored or unreachable. It is
// false for active, transitional and auth-required states, and for servers the
// service registry does not know (StateUnknown -- registered directly, as in
// tests), whose availability IsConnected judges from the client instead.
//
// This matters for servers that authenticate per session: their registry entry
// is kept across service failures so that core_auth_login keeps working once
// the server is back, and the capability store still holds what they offered
// each session. Neither says anything about whether the server can be used
// now; the service state does.
func (s *ServerInfo) IsDown() bool {
	status := s.GetStatus()
	return status != api.StateUnknown && api.IsDownState(status)
}

// GetNamespace returns the namespace for this server, defaulting to
// metav1.NamespaceDefault when no namespace is set.
func (s *ServerInfo) GetNamespace() string {
	if s.Namespace == "" {
		return metav1.NamespaceDefault
	}
	return s.Namespace
}

// SecretOwner is the MCPServer this server's Secret references are read for
// (spec.headersFrom, the client Secrets of auth.tokenExchange and
// auth.authorizationServer): only a Secret bound to it is read.
func (s *ServerInfo) SecretOwner() api.SecretOwner {
	return api.MCPServerSecretOwner(s.Name, s.GetNamespace(), s.UID)
}

// AggregatorConfig holds configuration args for the aggregator.
// This structure defines how the aggregator should behave and
// what endpoints it should expose.
type AggregatorConfig struct {
	// ApprovalTTL is how long a pending approval lives (approval.ttl).
	ApprovalTTL time.Duration
	// ApprovalLastObservedMaxAge is how old a server's last observed
	// definition may be and still decide a call while the API server cannot
	// be reached (approval.lastObservedMaxAge); zero is
	// DefaultLastObservedMaxAge.
	ApprovalLastObservedMaxAge time.Duration
	// ApprovalInstallation names the installation on the approval page.
	ApprovalInstallation string
	// ApprovalTrustedClients are the OAuth clients muster trusts with a
	// person's approvals (approval.trustedClients, formerly handoffClients):
	// sign-in handoff tickets and the decision API. Empty trusts none.
	ApprovalTrustedClients []string

	// ServerReadyWait bounds how long a request waits for the session's MCP
	// servers to be ready (connected, the person's grant adopted, the tool
	// list fresh) before it answers with what is ready. It bounds the
	// listings (list_tools, filter_tools, describe_tool, resources, prompts,
	// a workflow's availability check) and a call's tool resolution. What is
	// still running past it finishes in the background. Zero waits without a
	// bound.
	ServerReadyWait time.Duration

	// Port specifies the port number to listen on for the aggregated MCP endpoint
	Port int

	// Host specifies the host address to bind to (default: localhost)
	Host string

	// Transport defines the protocol to use for MCP communication.
	// Supported values: "sse", "streamable-http", "stdio"
	Transport string

	// ConfigDir is the user configuration directory for workflows and other configs.
	// This is used to load workflow definitions and make them available as tools.
	ConfigDir string

	// MusterPrefix is the global prefix applied to all aggregated tools.
	// This helps distinguish muster tools from other MCP tools in mixed environments.
	// Default value is "x".
	MusterPrefix string

	// Version is the muster server version to report in the MCP protocol handshake.
	// This should be set to the build version during application initialization.
	// Defaults to "dev" if not specified.
	Version string

	// OAuth configuration for remote MCP server authentication (client role).
	// This is the merged (config file + serve flags) MCP client config, passed
	// through unconverted so no field can be lost on the way to the OAuth
	// manager.
	OAuth configPkg.OAuthMCPClientConfig

	// OAuthServer configuration for protecting the Muster Server (resource server role)
	OAuthServer OAuthServerConfig

	// Debug enables debug logging
	Debug bool

	// Admin, when enabled, starts a separate HTTP listener that serves the
	// session management web UI. See internal/admin for details.
	Admin AdminConfig

	// CredentialProvider, when enabled, serves FetchSecret to Substrate's
	// egress gateway and the /session-bindings endpoints. See
	// internal/credprovider.
	CredentialProvider configPkg.CredentialProviderConfig

	// ProviderApps are the provider instances' OAuth Apps a person grants once
	// in muster, apart from any MCPServer. See provider_apps.go.
	ProviderApps []configPkg.ProviderAppConfig

	// MusterNamespace is muster's own namespace, where a provider App's client
	// Secret lives unless its reference names another.
	MusterNamespace string

	// MCPServersListed is closed once the MCPServer objects of every
	// namespace are listed (the reconciler's informer has synced). When set,
	// muster then sweeps the sign-ins of the organization namespaces whose
	// recorded servers are gone (tenant_sweep_start.go); nil sweeps nothing
	// at start.
	MCPServersListed <-chan struct{}
}

// AdminConfig holds admin web UI configuration for the aggregator.
type AdminConfig struct {
	// Enabled controls whether the admin listener is started.
	Enabled bool

	// Port is the TCP port for the admin listener (default: 9999 when enabled).
	Port int

	// BindAddress is the interface to bind the admin listener to (default: 127.0.0.1).
	BindAddress string

	// Token is the shared admin token every request carries. Required when
	// Enabled.
	Token string

	// AllowedHosts are the Host header names accepted besides the loopback
	// names.
	AllowedHosts []string
}

// OAuthServerConfig holds OAuth server configuration for protecting the Muster Server.
// This is a simplified configuration that references the full config from the config package.
type OAuthServerConfig struct {
	// Enabled controls whether OAuth server protection is active.
	Enabled bool

	// Config holds the full OAuth server configuration.
	// This is populated from the config.OAuthServerConfig during initialization.
	Config interface{}
}

// RegistrationEvent represents a server registration or deregistration event.
// These events are used internally to coordinate between different components
// when servers are added or removed from the aggregator.
type RegistrationEvent struct {
	// Type indicates whether this is a registration or deregistration event
	Type EventType

	// ServerName is the unique identifier of the server involved in the event
	ServerName string

	// Client is the MCP client associated with the server (may be nil for deregistration)
	Client MCPClient
}

// EventType represents the type of registration event.
// This enumeration defines the possible state changes for server registration.
type EventType int

const (
	// EventRegister indicates a server is being registered with the aggregator
	EventRegister EventType = iota

	// EventDeregister indicates a server is being removed from the aggregator
	EventDeregister
)

// AuthInfo is an alias to the mcpserver AuthInfo type for OAuth authentication.
// It contains OAuth authentication information extracted from a 401 response.
// See mcpserver.AuthInfo for detailed field documentation.
type AuthInfo = mcpserver.AuthInfo
