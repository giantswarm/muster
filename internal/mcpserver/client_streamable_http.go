package mcpserver

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/giantswarm/muster/v5/pkg/logging"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// StreamableHTTPClient implements the MCPClient interface using StreamableHTTP transport.
// It connects to remote MCP servers using HTTP with streaming support.
type StreamableHTTPClient struct {
	baseMCPClient
	url        string
	headers    map[string]string
	headerFunc transport.HTTPHeaderFunc // Dynamic header function called on each request

	// meta holds the spec.requestMeta entries merged into params._meta of every
	// outbound request. Consulted only when httpClientFunc is nil, because a
	// client that builds its own transport chain injects them there.
	meta map[string]string

	// httpClientFunc, when set, supplies the HTTP client the transport uses
	// instead of mcp-go's default. It is called on each connect attempt, under
	// the client lock, so a per-connection credential can be resolved with the
	// connect context. Used by the SigV4 and organization principal clients.
	httpClientFunc func(context.Context) (*http.Client, error)
}

// WithMeta sets the entries merged into the params._meta object of every
// outbound JSON-RPC request that carries params, and returns the client so a
// construction site reads as one expression.
func (c *StreamableHTTPClient) WithMeta(meta map[string]string) *StreamableHTTPClient {
	c.meta = meta
	return c
}

// WithTransport sets the base HTTP transport every request of the client ends
// on (api.ServerTransport), and returns the client so a construction site reads
// as one expression. nil keeps egress.Platform.
func (c *StreamableHTTPClient) WithTransport(rt http.RoundTripper) *StreamableHTTPClient {
	c.setTransport(rt)
	return c
}

// WithHeaders adds static headers sent with every request -- the
// definition's spec.headers on a client whose credential comes from a header
// func -- and returns the client so a construction site reads as one
// expression. The header func's entries win over a static one of the same
// name, so the credential stays the session's.
func (c *StreamableHTTPClient) WithHeaders(headers map[string]string) *StreamableHTTPClient {
	if c.headers == nil {
		c.headers = make(map[string]string, len(headers))
	}
	for k, v := range headers {
		c.headers[k] = v
	}
	return c
}

// WithTimeout sets the budget every operation on the client runs under, the
// server's spec.timeout (see baseMCPClient.timeout), and returns the client
// so a construction site reads as one expression.
func (c *StreamableHTTPClient) WithTimeout(timeout time.Duration) *StreamableHTTPClient {
	c.setTimeout(timeout)
	return c
}

// WithMaxCallDuration sets how long progress may keep a tool call going, the
// server's spec.progress.maxDuration (see baseMCPClient.maxCallDuration), and
// returns the client so a construction site reads as one expression.
func (c *StreamableHTTPClient) WithMaxCallDuration(maxCallDuration time.Duration) *StreamableHTTPClient {
	c.setMaxCallDuration(maxCallDuration)
	return c
}

// NewStreamableHTTPClientWithHeaders creates a new StreamableHTTP-based MCP client with custom headers
func NewStreamableHTTPClientWithHeaders(url string, headers map[string]string) *StreamableHTTPClient {
	if headers == nil {
		headers = make(map[string]string)
	}
	return &StreamableHTTPClient{
		url:     url,
		headers: headers,
	}
}

// NewStreamableHTTPClientWithHeaderFunc creates a new StreamableHTTP-based MCP client
// with a dynamic header function that is called on every request. This enables token
// refresh by resolving the latest token at call time instead of baking in a static header.
func NewStreamableHTTPClientWithHeaderFunc(url string, headerFunc transport.HTTPHeaderFunc) *StreamableHTTPClient {
	return &StreamableHTTPClient{
		url:        url,
		headers:    make(map[string]string),
		headerFunc: headerFunc,
	}
}

// Initialize establishes the connection and performs protocol handshake,
// under the client's timeout like every other operation.
func (c *StreamableHTTPClient) Initialize(ctx context.Context) error {
	ctx, cancel, _ := c.operationContext(ctx)
	defer cancel()

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.connected {
		return nil
	}

	c.reconnect = c.connectLocked
	return c.connectLocked(ctx)
}

// connectLocked creates the mcp-go client and performs the handshake. Caller
// must hold c.mu for writing; also runs as the session-recovery reconnect.
func (c *StreamableHTTPClient) connectLocked(ctx context.Context) error {
	logging.Debug("StreamableHTTPClient", "Creating StreamableHTTP client for URL: %s", c.url)

	// Static headers first, the header func after: the transport sets them
	// on each request in that order, so a per-request credential from the
	// func overrides a static entry of the same name, never the reverse.
	var opts []transport.StreamableHTTPCOption
	if len(c.headers) > 0 {
		opts = append(opts, transport.WithHTTPHeaders(c.headers))
		logging.Debug("StreamableHTTPClient", "Configured %d custom headers", len(c.headers))
	}
	if c.headerFunc != nil {
		logging.Debug("StreamableHTTPClient", "Configured dynamic header function")
	}
	opts = append(opts, transport.WithHTTPHeaderFunc(withCallHeaders(c.headerFunc)))

	var httpClient *http.Client
	if c.httpClientFunc != nil {
		built, err := c.httpClientFunc(ctx)
		if err != nil {
			return fmt.Errorf("failed to build HTTP client: %w", err)
		}
		httpClient = built
		logging.Debug("StreamableHTTPClient", "Configured custom HTTP client")
	} else {
		httpClient = httpClientFor(c.baseTransport(), c.meta)
	}
	// Every connection records the backend's 401 challenge so a rejection can
	// be attributed (see challengeRecorder).
	challenges := &challengeRecorder{}
	opts = append(opts, transport.WithHTTPBasicClient(recordingHTTPClient(httpClient, challenges)))

	// A legacy client receives server-pushed notifications on a long-lived
	// GET stream; one in listen mode on its subscriptions/listen stream.
	opts = append(opts, c.handshakeOptions()...)
	opts = append(opts, transport.WithHTTPLogger(mcpTransportLogger(c.url)))

	mcpClient, err := client.NewStreamableHttpClient(c.url, opts...)
	if err != nil {
		return fmt.Errorf("failed to create StreamableHTTP client: %w", err)
	}
	withClientTracing(mcpClient)

	// Start with a background context so the continuous GET listener goroutine
	// survives after the caller's initialization context (which may be short-lived) completes.
	// The listener goroutine is separately cancelled when the client is closed.
	if err := mcpClient.Start(context.Background()); err != nil {
		_ = mcpClient.Close()
		if authErr := CheckForAuthRequiredError(ctx, err, c.url); authErr != nil {
			authErr.Challenge = challenges.challenge()
			logging.Debug("StreamableHTTPClient", "Authentication required for URL: %s", c.url)
			return authErr
		}
		return fmt.Errorf("failed to start StreamableHTTP transport: %w", err)
	}

	initResult, err := c.initialize(ctx, mcpClient, mcp.Implementation{Name: clientName, Version: clientVersion})
	if err != nil {
		_ = mcpClient.Close()

		// Check if this is a 401 authentication error
		if authErr := CheckForAuthRequiredError(ctx, err, c.url); authErr != nil {
			authErr.Challenge = challenges.challenge()
			logging.Debug("StreamableHTTPClient", "Authentication required for URL: %s", c.url)
			return authErr
		}

		if listenErr := c.checkListenInitializeError(c.url, err); listenErr != nil {
			return listenErr
		}

		// Anything else the endpoint answered the initialize with: a 4xx (the
		// path is not served yet, or the server speaks only legacy SSE) or a
		// 429/503 transient refusal is typed with the status mcp-go dropped
		// and the Retry-After, so the service retries it and the log and CR
		// status name it (issues #1295, #1303).
		return initializeError(c.url, err, challenges)
	}

	if err := c.checkListenHandshake(c.url, initResult); err != nil {
		_ = mcpClient.Close()
		return err
	}
	// A backend on an earlier revision delivers its notifications on the
	// standalone GET stream, which only a new transport opens.
	if c.fellBackToLegacy(initResult) {
		_ = mcpClient.Close()
		return c.connectLocked(ctx)
	}

	c.client = mcpClient
	c.streamableHTTP = true
	c.connected = true
	c.recordHandshake(initResult)
	c.hadSession = sessionIDOf(mcpClient) != ""
	c.wireNotificationHandler()
	c.startListChangedStream(mcpClient, c.url)

	logging.Debug("StreamableHTTPClient", "StreamableHTTP client initialized. Server: %s, Version: %s",
		initResult.ServerInfo.Name, initResult.ServerInfo.Version)

	return nil
}

// Close cleanly shuts down the client connection
func (c *StreamableHTTPClient) Close() error {
	return c.closeClient()
}

// ListTools returns all available tools from the server
func (c *StreamableHTTPClient) ListTools(ctx context.Context) ([]mcp.Tool, error) {
	return c.listTools(ctx)
}

// CallTool executes a specific tool and returns the result
func (c *StreamableHTTPClient) CallTool(ctx context.Context, name string, args map[string]interface{}) (*mcp.CallToolResult, error) {
	return c.callTool(ctx, name, args)
}

// ListResources returns all available resources from the server
func (c *StreamableHTTPClient) ListResources(ctx context.Context) ([]mcp.Resource, error) {
	return c.listResources(ctx)
}

// ReadResource retrieves a specific resource
func (c *StreamableHTTPClient) ReadResource(ctx context.Context, uri string) (*mcp.ReadResourceResult, error) {
	return c.readResource(ctx, uri)
}

// ListPrompts returns all available prompts from the server
func (c *StreamableHTTPClient) ListPrompts(ctx context.Context) ([]mcp.Prompt, error) {
	return c.listPrompts(ctx)
}

// GetPrompt retrieves a specific prompt
func (c *StreamableHTTPClient) GetPrompt(ctx context.Context, name string, args map[string]interface{}) (*mcp.GetPromptResult, error) {
	return c.getPrompt(ctx, name, args)
}

// Ping checks if the server is responsive
func (c *StreamableHTTPClient) Ping(ctx context.Context) error {
	return c.ping(ctx)
}

// OnNotification registers a handler for server-pushed notifications.
func (c *StreamableHTTPClient) OnNotification(handler func(mcp.JSONRPCNotification)) {
	c.onNotification(handler)
}
