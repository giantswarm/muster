package mcpserver

import (
	"net/http"
	"time"

	"context"
	"fmt"

	"github.com/giantswarm/muster/v5/pkg/logging"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// SSEClient implements the MCPClient interface using SSE transport.
// It connects to remote MCP servers using Server-Sent Events for communication.
type SSEClient struct {
	baseMCPClient
	url     string
	headers map[string]string

	// meta holds the spec.requestMeta entries merged into params._meta of every
	// outbound request.
	meta map[string]string
}

// WithMeta sets the entries merged into the params._meta object of every
// outbound JSON-RPC request that carries params, and returns the client so a
// construction site reads as one expression.
func (c *SSEClient) WithMeta(meta map[string]string) *SSEClient {
	c.meta = meta
	return c
}

// WithTimeout sets the budget every operation on the client runs under, the
// server's spec.timeout (see baseMCPClient.timeout), and returns the client
// so a construction site reads as one expression.
func (c *SSEClient) WithTimeout(timeout time.Duration) *SSEClient {
	c.setTimeout(timeout)
	return c
}

// WithMaxCallDuration sets how long progress may keep a tool call going, the
// server's spec.progress.maxDuration (see baseMCPClient.maxCallDuration), and
// returns the client so a construction site reads as one expression.
func (c *SSEClient) WithMaxCallDuration(maxCallDuration time.Duration) *SSEClient {
	c.setMaxCallDuration(maxCallDuration)
	return c
}

// WithTransport sets the base HTTP transport every request of the client ends
// on (api.ServerTransport), and returns the client so a construction site reads
// as one expression. nil keeps egress.Platform.
func (c *SSEClient) WithTransport(rt http.RoundTripper) *SSEClient {
	c.setTransport(rt)
	return c
}

// NewSSEClientWithHeaders creates a new SSE-based MCP client with custom headers
func NewSSEClientWithHeaders(url string, headers map[string]string) *SSEClient {
	if headers == nil {
		headers = make(map[string]string)
	}
	return &SSEClient{
		url:     url,
		headers: headers,
	}
}

// Initialize establishes the connection and performs protocol handshake
func (c *SSEClient) Initialize(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.connected {
		return nil
	}
	return c.connectLocked(ctx)
}

func (c *SSEClient) connectLocked(ctx context.Context) error {

	logging.Debug("SSEClient", "Creating SSE client for URL: %s", c.url)

	// Build client options including headers if provided
	var opts []transport.ClientOption
	if len(c.headers) > 0 {
		opts = append(opts, transport.WithHeaders(c.headers))
		logging.Debug("SSEClient", "Configured %d custom headers", len(c.headers))
	}

	opts = append(opts, transport.WithHeaderFunc(withCallHeaders(nil)))

	opts = append(opts, transport.WithHTTPClient(httpClientFor(c.baseTransport(), c.meta)))

	mcpClient, err := client.NewSSEMCPClient(c.url, opts...)
	if err != nil {
		return fmt.Errorf("failed to create SSE client: %w", err)
	}
	withClientTracing(mcpClient)

	if err := mcpClient.Start(ctx); err != nil {
		// Check if this is a 401 authentication error
		if authErr := CheckForAuthRequiredError(ctx, err, c.url); authErr != nil {
			logging.Debug("SSEClient", "Authentication required for URL: %s", c.url)
			return authErr
		}
		return fmt.Errorf("failed to start SSE transport: %w", err)
	}

	initResult, err := c.initialize(ctx, mcpClient, mcp.Implementation{Name: clientName, Version: clientVersion})
	if err != nil {
		_ = mcpClient.Close()

		// Check if this is a 401 authentication error
		if authErr := CheckForAuthRequiredError(ctx, err, c.url); authErr != nil {
			logging.Debug("SSEClient", "Authentication required for URL: %s", c.url)
			return authErr
		}

		return fmt.Errorf("failed to initialize MCP protocol: %w", err)
	}

	if c.fellBackToLegacy(initResult) && len(c.declaredExtensions) > 0 {
		_ = mcpClient.Close()
		return c.connectLocked(ctx)
	}

	c.client = mcpClient
	c.connected = true
	c.recordHandshake(initResult)
	c.wireNotificationHandler()
	c.startListChangedStream(mcpClient, c.url)

	logging.Debug("SSEClient", "SSE client initialized. Server: %s, Version: %s",
		initResult.ServerInfo.Name, initResult.ServerInfo.Version)

	return nil
}

// Close cleanly shuts down the client connection
func (c *SSEClient) Close() error {
	return c.closeClient()
}

// ListTools returns all available tools from the server
func (c *SSEClient) ListTools(ctx context.Context) ([]mcp.Tool, error) {
	return c.listTools(ctx)
}

// CallTool executes a specific tool and returns the result
func (c *SSEClient) CallTool(ctx context.Context, name string, args map[string]interface{}) (*mcp.CallToolResult, error) {
	return c.callTool(ctx, name, args)
}

// ListResources returns all available resources from the server
func (c *SSEClient) ListResources(ctx context.Context) ([]mcp.Resource, error) {
	return c.listResources(ctx)
}

// ReadResource retrieves a specific resource
func (c *SSEClient) ReadResource(ctx context.Context, uri string) (*mcp.ReadResourceResult, error) {
	return c.readResource(ctx, uri)
}

// ListPrompts returns all available prompts from the server
func (c *SSEClient) ListPrompts(ctx context.Context) ([]mcp.Prompt, error) {
	return c.listPrompts(ctx)
}

// GetPrompt retrieves a specific prompt
func (c *SSEClient) GetPrompt(ctx context.Context, name string, args map[string]interface{}) (*mcp.GetPromptResult, error) {
	return c.getPrompt(ctx, name, args)
}

// Ping checks if the server is responsive
func (c *SSEClient) Ping(ctx context.Context) error {
	return c.ping(ctx)
}

// OnNotification registers a handler for server-pushed notifications.
func (c *SSEClient) OnNotification(handler func(mcp.JSONRPCNotification)) {
	c.onNotification(handler)
}
