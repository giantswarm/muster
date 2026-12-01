package mcpserver

import (
	"fmt"
	"net/http"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
)

// MCPClientConfig contains configuration for creating an MCP client.
// This provides a unified configuration structure for all client types.
type MCPClientConfig struct {
	// Name is the MCPServer's name. A SigV4 server's assumed-role session is
	// named after it, so CloudTrail shows which server made a call.
	Name string
	// Command is the executable path for stdio servers
	Command string
	// Args are the command line arguments for stdio servers
	Args []string
	// Env contains environment variables for stdio servers
	Env map[string]string
	// URL is the endpoint for remote servers (streamable-http, sse)
	URL string
	// Headers are HTTP headers for remote servers
	Headers map[string]string
	// RequestMeta contains entries added to the params._meta object of every
	// outbound JSON-RPC request that carries params
	RequestMeta map[string]string
	// Auth is the authentication configuration for remote servers. Only the
	// machine-identity modes are handled here; the session-scoped OAuth modes
	// are resolved by the aggregator, not by this factory.
	Auth *api.MCPServerAuth
	// Timeout is the server's spec.timeout: the one budget every operation
	// on the client runs under, whatever its transport -- each request, a
	// tool call above all, and the handshake a session recovery performs on
	// the way. Zero means DefaultTimeout.
	Timeout time.Duration
	// Transport is the base HTTP transport of a remote server
	// (egress.ForNamespace); nil is egress.Platform. A SigV4 server, which
	// only muster's namespace may hold, always uses egress.Platform.
	Transport http.RoundTripper
	// MaxCallDuration is the server's spec.progress.maxDuration: how long
	// progress may keep a tool call going. Zero means DefaultMaxCallDuration;
	// at or below Timeout, progress extends nothing.
	MaxCallDuration time.Duration
}

// NewMCPClientFromType creates the appropriate MCP client based on the server type.
//
// Supported types:
//   - "stdio": Creates a StdioClient for local subprocess communication
//   - "streamable-http": Creates a StreamableHTTPClient for HTTP-based servers,
//     or a SigV4-signing one when the auth type is "sigv4"
//   - "sse": Creates an SSEClient for Server-Sent Events communication
func NewMCPClientFromType(serverType api.MCPServerType, config MCPClientConfig) (MCPClient, error) {
	client, err := newClientOfType(serverType, config)
	if err != nil {
		return nil, err
	}
	// The one place the server's budget reaches a client this factory
	// builds, so no transport can be left on the default.
	client.setTimeout(config.Timeout)
	client.setMaxCallDuration(config.MaxCallDuration)
	return client, nil
}

// budgetedClient is an MCPClient whose operations run under a budget set
// after construction; every transport gets it from baseMCPClient.
type budgetedClient interface {
	MCPClient
	setTimeout(time.Duration)
	setMaxCallDuration(time.Duration)
}

func newClientOfType(serverType api.MCPServerType, config MCPClientConfig) (budgetedClient, error) {
	// The single runtime enforcement point for the auth-versus-type rules: this
	// is the only function that holds both the server type and the auth config,
	// and every path that opens a connection comes through it. Admission checks
	// the same rules earlier so a caller sees the error before the CR is written.
	if err := api.ValidateSigV4(string(serverType), config.Auth); err != nil {
		return nil, err
	}
	// Same reason: this is the only function that holds both the server type
	// and the meta map, so a map that no transport would inject is refused
	// here rather than dropped on the way to the wire.
	if err := api.ValidateRequestMeta(string(serverType), config.Auth, config.RequestMeta); err != nil {
		return nil, err
	}

	switch serverType {
	case api.MCPServerTypeStdio:
		if config.Command == "" {
			return nil, fmt.Errorf("command is required for stdio type")
		}
		return NewStdioClientWithEnv(config.Command, config.Args, config.Env), nil

	case api.MCPServerTypeStreamableHTTP:
		if config.URL == "" {
			return nil, fmt.Errorf("url is required for streamable-http type")
		}
		if config.Auth != nil && config.Auth.Type == api.MCPServerAuthTypeSigV4 {
			// ValidateSigV4 above guarantees a non-nil block with a region.
			c, err := newSigV4Client(config.Name, config.URL, config.Headers, *config.Auth.SigV4, config.RequestMeta)
			if err != nil {
				return nil, err
			}
			return c, nil
		}
		return NewStreamableHTTPClientWithHeaders(config.URL, config.Headers).WithMeta(config.RequestMeta).WithTransport(config.Transport), nil

	case api.MCPServerTypeSSE:
		if config.URL == "" {
			return nil, fmt.Errorf("url is required for sse type")
		}
		return NewSSEClientWithHeaders(config.URL, config.Headers).WithMeta(config.RequestMeta).WithTransport(config.Transport), nil

	default:
		return nil, fmt.Errorf("unsupported MCP server type: %s (supported: %s, %s, %s)",
			serverType, api.MCPServerTypeStdio, api.MCPServerTypeStreamableHTTP, api.MCPServerTypeSSE)
	}
}
