package testing

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/mcpevents"
)

// testTokenStore implements transport.TokenStore for the test client.
// It holds a pre-set access token and returns it on GetToken(), allowing
// mcp-go's WithHTTPOAuth to handle bearer token injection and typed 401 errors.
type testTokenStore struct {
	token *transport.Token
}

func (s *testTokenStore) GetToken(_ context.Context) (*transport.Token, error) {
	if s.token == nil {
		return nil, transport.ErrNoToken
	}
	return s.token, nil
}

func (s *testTokenStore) SaveToken(_ context.Context, token *transport.Token) error {
	s.token = token
	return nil
}

var _ transport.TokenStore = (*testTokenStore)(nil)

// newHarnessHTTPClient returns the HTTP client the harness talks to muster
// serve with: one connection per request, never reused.
//
// On a reused connection Go's transport can hold a call past its context's
// deadline until the connection's idle timeout (90s) reaps it. mcp-go closes
// an SSE response body while its reader is still blocked in Read; when the
// stream ends inside the transport's post-close drain, the reader's EOF waits
// for a signal the connection's read loop has already given, while it holds
// the body's lock. The connection goes back to the pool regardless: the next
// response on it can be held the same way, and the call's own Close waits on
// that lock until the idle connection is closed. A connection that is closed
// after its response releases the wait at once (#1206).
func newHarnessHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableKeepAlives = true
	return &http.Client{Transport: transport}
}

// mcpTestClient implements the MCPTestClient interface
type mcpTestClient struct {
	client      client.MCPClient
	endpoint    string
	debug       bool
	logger      TestLogger
	accessToken string // Current access token used for authentication
	initResult  *mcp.InitializeResult

	// eventStreams routes the notifications of the MCP event streams the
	// client holds open (test_events); eventsWiredFor is the mcp-go client
	// whose notification handler feeds it.
	eventsMu       sync.Mutex
	eventsWiredFor *client.Client
	eventStreams   mcpevents.Router
}

// NewMCPTestClient creates a new MCP test client
func NewMCPTestClient(debug bool) MCPTestClient {
	return &mcpTestClient{
		debug:  debug,
		logger: NewStdoutLogger(false, debug), // Default to stdout logger
	}
}

// NewMCPTestClientWithLogger creates a new MCP test client with custom logger
func NewMCPTestClientWithLogger(debug bool, logger TestLogger) MCPTestClient {
	return &mcpTestClient{
		debug:  debug,
		logger: logger,
	}
}

// Connect establishes connection to the MCP aggregator
func (c *mcpTestClient) Connect(ctx context.Context, endpoint string) error {
	return c.connectWithOptions(ctx, endpoint, "")
}

// ConnectWithAuth establishes connection to the MCP aggregator with an access token.
// This is used when muster's OAuth server is enabled and requires authentication.
func (c *mcpTestClient) ConnectWithAuth(ctx context.Context, endpoint, accessToken string) error {
	return c.connectWithOptions(ctx, endpoint, accessToken)
}

// connectWithOptions establishes connection with optional authentication.
func (c *mcpTestClient) connectWithOptions(ctx context.Context, endpoint, accessToken string, extraHeaders ...map[string]string) error {
	c.endpoint = endpoint
	c.accessToken = accessToken

	if c.debug {
		if accessToken != "" {
			c.logger.Debug("🔗 Connecting to MCP aggregator at %s (with auth)\n", endpoint)
		} else {
			c.logger.Debug("🔗 Connecting to MCP aggregator at %s\n", endpoint)
		}
	}

	opts := []transport.StreamableHTTPCOption{transport.WithHTTPBasicClient(newHarnessHTTPClient())}

	if accessToken != "" {
		opts = append(opts, transport.WithHTTPOAuth(transport.OAuthConfig{
			TokenStore: &testTokenStore{
				token: &transport.Token{
					AccessToken: accessToken,
					TokenType:   "Bearer",
				},
			},
		}))
	}
	for _, h := range extraHeaders {
		if len(h) > 0 {
			opts = append(opts, transport.WithHTTPHeaders(h))
		}
	}
	// Per-request headers: a step's `headers:` travel in the step context and
	// are applied to that request only (mcp-go applies the header func last).
	opts = append(opts, transport.WithHTTPHeaderFunc(requestHeadersFromContext))

	// On 2026-07-28 (a scenario's protocol_version) the client answers input
	// requests itself (a step's elicitation field), and server/discover is
	// bounded by the initialize timeout only, so a slow discover is not read
	// as a server older than 2026-07-28.
	httpTransport, err := transport.NewStreamableHTTP(endpoint, opts...)
	if err != nil {
		return fmt.Errorf("failed to create streamable HTTP client: %w", err)
	}
	httpClient := client.NewClient(httpTransport,
		client.WithManualInputRoundTrips(),
		client.WithDiscoverTimeout(-1),
	)

	// Start the streamable HTTP transport
	if err := httpClient.Start(ctx); err != nil {
		_ = httpClient.Close() // Clean up failed client
		return fmt.Errorf("failed to start streamable HTTP client: %w", err)
	}

	// Initialize the MCP protocol
	initRequest := mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ProtocolVersion: clientProtocolVersionFromContext(ctx),
			ClientInfo: mcp.Implementation{
				Name:    "muster-test-client",
				Version: "1.0.0",
			},
			Capabilities: mcp.ClientCapabilities{},
		},
	}

	// Initialize with timeout
	initCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// CRITICAL: Only store the client AFTER successful initialization
	initResult, err := httpClient.Initialize(initCtx, initRequest)
	if err != nil {
		_ = httpClient.Close() // Clean up failed client
		return fmt.Errorf("failed to initialize MCP protocol: %w", err)
	}

	// SUCCESS: Store the client only after full initialization
	c.client = httpClient
	c.initResult = initResult

	if c.debug {
		c.logger.Debug("✅ Successfully connected to MCP aggregator at %s\n", endpoint)
	}

	return nil
}

// AccessToken returns the bearer this client presents, or "" when anonymous.
func (c *mcpTestClient) AccessToken() string {
	return c.accessToken
}

// InitializeResult returns the negotiated handshake result from the last
// successful Connect, or nil when the client is not connected.
func (c *mcpTestClient) InitializeResult() *mcp.InitializeResult {
	return c.initResult
}

// CallTool executes a tool via MCP using the call_tool meta-tool.
// This implements the server-side meta-tools pattern (Issue #343) where all tool
// calls are routed through the call_tool meta-tool for centralized execution.
func (c *mcpTestClient) CallTool(ctx context.Context, toolName string, toolArgs map[string]interface{}) (interface{}, error) {
	if c.client == nil {
		return nil, fmt.Errorf("MCP client not connected")
	}

	if c.debug {
		argsJSON, _ := json.MarshalIndent(toolArgs, "", "  ")
		c.logger.Debug("🔧 Calling tool: %s\n", toolName)
		c.logger.Debug("📋 Args: %s\n", string(argsJSON))
	}

	timeout := 120 * time.Second

	// Create timeout context for the tool call
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Wrap the tool call through the call_tool meta-tool
	// This is the server-side meta-tools pattern (Issue #343)
	metaToolArgs := map[string]interface{}{
		"name":      toolName,
		"arguments": toolArgs,
	}

	// Create the request for the call_tool meta-tool
	request := mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name:      "call_tool",
			Arguments: metaToolArgs,
		},
	}

	// Make the tool call through call_tool meta-tool
	defer watchCallOverrun(callCtx, c.endpoint)()
	result, err := callWithElicitationAnswer(callCtx, func(ctx context.Context, roundTrip mcp.MultiRoundTripParams) (*mcp.CallToolResult, error) {
		request.Params.MultiRoundTripParams = roundTrip
		return c.client.CallTool(ctx, request)
	})
	if err != nil {
		if c.debug {
			c.logger.Debug("❌ Tool call failed: %v\n", err)
		}
		return nil, fmt.Errorf("tool call %s failed: %w", toolName, err)
	}

	// Unwrap the nested response from call_tool
	// The call_tool meta-tool returns a JSON string containing the wrapped result
	unwrappedResult, err := c.unwrapMetaToolResponse(result, toolName)
	if err != nil {
		if c.debug {
			c.logger.Debug("❌ Failed to unwrap meta-tool response: %v\n", err)
		}
		return nil, fmt.Errorf("tool call %s failed: failed to unwrap response: %w", toolName, err)
	}

	if c.debug {
		resultJSON, _ := json.MarshalIndent(unwrappedResult, "", "  ")
		c.logger.Debug("✅ Tool call result: %s\n", string(resultJSON))
	}

	// Return the unwrapped result
	return unwrappedResult, nil
}

// CallToolDirect invokes an MCP tool directly on the server without wrapping through call_tool.
// This is needed for calling meta-tools (list_tools, describe_tool, etc.) that are registered
// on the MCP server but cannot be dispatched through CallToolInternal.
func (c *mcpTestClient) CallToolDirect(ctx context.Context, toolName string, args map[string]interface{}) (*mcp.CallToolResult, error) {
	if c.client == nil {
		return nil, fmt.Errorf("MCP client not connected")
	}

	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	request := mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name:      toolName,
			Arguments: args,
		},
	}

	defer watchCallOverrun(callCtx, c.endpoint)()
	result, err := c.client.CallTool(callCtx, request)
	if err != nil {
		return nil, fmt.Errorf("direct tool call %s failed: %w", toolName, err)
	}

	return result, nil
}

// unwrapMetaToolResponse extracts the actual tool result from a call_tool meta-tool response.
// The call_tool meta-tool wraps tool results in a JSON structure for proper serialization.
//
// The outer result.IsError mirrors the wrapped tool's IsError (see metatools.handleCallTool),
// so we unwrap the JSON payload first regardless of the outer flag. An outer IsError=true with
// a non-JSON payload indicates a meta-tool level failure (e.g. missing arguments).
func (c *mcpTestClient) unwrapMetaToolResponse(result *mcp.CallToolResult, toolName string) (*mcp.CallToolResult, error) {
	if result == nil {
		return nil, fmt.Errorf("nil result from call_tool")
	}

	if len(result.Content) == 0 {
		return nil, fmt.Errorf("empty content from call_tool")
	}

	textContent, ok := mcp.AsTextContent(result.Content[0])
	if !ok {
		return nil, fmt.Errorf("unexpected content type from call_tool")
	}

	// Parse the wrapped result
	var wrappedResult struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text,omitempty"`
		} `json:"content"`
	}

	if err := json.Unmarshal([]byte(textContent.Text), &wrappedResult); err != nil {
		// No JSON wrapper — this is a meta-tool level failure (e.g. validation error).
		if result.IsError {
			return nil, fmt.Errorf("meta-tool error: %s", textContent.Text)
		}
		return nil, fmt.Errorf("failed to parse wrapped result: %w", err)
	}

	// Reconstruct the CallToolResult from the wrapped structure
	unwrapped := &mcp.CallToolResult{
		IsError: wrappedResult.IsError,
	}

	for _, item := range wrappedResult.Content {
		if item.Type == "text" {
			unwrapped.Content = append(unwrapped.Content, mcp.TextContent{
				Type: "text",
				Text: item.Text,
			})
		}
	}

	return unwrapped, nil
}

// ListTools returns available MCP tools
func (c *mcpTestClient) ListTools(ctx context.Context) ([]string, error) {
	if c.client == nil {
		return nil, fmt.Errorf("MCP client not connected")
	}

	// Create timeout context for the tools list request
	listCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	// Get the list of available tools
	defer watchCallOverrun(listCtx, c.endpoint)()
	result, err := c.client.ListTools(listCtx, mcp.ListToolsRequest{})
	if err != nil {
		return nil, fmt.Errorf("failed to list tools: %w", err)
	}

	// Extract tool names
	var toolNames []string
	for _, tool := range result.Tools {
		toolNames = append(toolNames, tool.Name)
	}

	if c.debug {
		c.logger.Debug("🛠️  Available tools (%d): %v\n", len(toolNames), toolNames)
	}

	return toolNames, nil
}

// ListCoreToolsWithSchemas returns muster's core_* tools with their input
// schemas. tools/list only carries the meta-tools, so the core tools are read
// through the list_core_tools meta-tool.
func (c *mcpTestClient) ListCoreToolsWithSchemas(ctx context.Context) ([]mcp.Tool, error) {
	result, err := c.CallToolDirect(ctx, "list_core_tools", map[string]interface{}{"include_schema": true})
	if err != nil {
		return nil, err
	}
	if len(result.Content) == 0 {
		return nil, fmt.Errorf("empty content from list_core_tools")
	}
	text, ok := mcp.AsTextContent(result.Content[0])
	if !ok {
		return nil, fmt.Errorf("unexpected content type from list_core_tools")
	}
	if result.IsError {
		return nil, fmt.Errorf("list_core_tools: %s", text.Text)
	}

	var page struct {
		Tools []struct {
			Name        string              `json:"name"`
			Description string              `json:"description"`
			InputSchema mcp.ToolInputSchema `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal([]byte(text.Text), &page); err != nil {
		return nil, fmt.Errorf("failed to parse list_core_tools response: %w", err)
	}

	tools := make([]mcp.Tool, 0, len(page.Tools))
	for _, t := range page.Tools {
		tools = append(tools, mcp.Tool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
	}

	if c.debug {
		c.logger.Debug("🛠️  Core tools with schemas (%d)\n", len(tools))
	}

	return tools, nil
}

// ReadResource reads an MCP resource by URI
func (c *mcpTestClient) ReadResource(ctx context.Context, uri string) (*mcp.ReadResourceResult, error) {
	if c.client == nil {
		return nil, fmt.Errorf("MCP client not connected")
	}

	if c.debug {
		c.logger.Debug("📖 Reading resource: %s\n", uri)
	}

	// Create timeout context for the resource read
	readCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	// Create the request
	request := mcp.ReadResourceRequest{
		Params: mcp.ReadResourceParams{
			URI: uri,
		},
	}

	// Read the resource
	defer watchCallOverrun(readCtx, c.endpoint)()
	result, err := c.client.ReadResource(readCtx, request)
	if err != nil {
		if c.debug {
			c.logger.Debug("❌ Resource read failed: %v\n", err)
		}
		return nil, fmt.Errorf("resource read %s failed: %w", uri, err)
	}

	if c.debug {
		c.logger.Debug("✅ Resource read successful\n")
	}

	return result, nil
}

// Close closes the MCP connection
func (c *mcpTestClient) Close() error {
	if c.client == nil {
		return nil
	}

	if c.debug {
		c.logger.Debug("🔌 Closing MCP client connection to %s\n", c.endpoint)
	}

	err := c.client.Close()
	c.client = nil
	c.initResult = nil
	return err
}

// IsConnected returns whether the client is connected
func (c *mcpTestClient) IsConnected() bool {
	return c.client != nil
}

// GetEndpoint returns the current endpoint
func (c *mcpTestClient) GetEndpoint() string {
	return c.endpoint
}
