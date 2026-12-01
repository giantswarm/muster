package mcpserver

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/giantswarm/muster/v5/internal/egress"
	"github.com/giantswarm/muster/v5/pkg/logging"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// DynamicAuthClient implements the MCPClient interface using StreamableHTTP transport
// with mcp-go's built-in OAuth handler for automatic bearer token injection and
// typed 401 error handling.
//
// Instead of manually injecting Authorization headers via WithHTTPHeaderFunc,
// this client delegates token management to mcp-go's WithHTTPOAuth transport option.
// The transport.TokenStore adapter bridges muster's session-scoped token management
// to mcp-go's OAuth handler, enabling:
//   - Automatic bearer token injection on every request
//   - Typed OAuthAuthorizationRequiredError on 401 (preserving error details)
//   - Transparent token refresh via the TokenStore
type DynamicAuthClient struct {
	baseMCPClient
	url          string
	tokenStore   transport.TokenStore
	scope        string
	clientID     string
	clientSecret string

	// meta holds the spec.requestMeta entries merged into params._meta of every
	// outbound request.
	meta map[string]string

	// headers holds the definition's spec.headers, sent with every request
	// next to the bearer the OAuth handler injects. See DefinitionHeaders for
	// why Authorization is never among them.
	headers map[string]string

	// headerFunc, when set, adds headers computed per request, after the
	// OAuth handler's bearer; see WithHeaderFunc.
	headerFunc transport.HTTPHeaderFunc

	// onAuthLost, when set, is invoked once when the connection's
	// authentication is observed lost (see authLossDetector). Immutable after
	// construction; set via WithAuthLossHandler.
	onAuthLost func(reason string)
}

// WithMeta sets the entries merged into the params._meta object of every
// outbound JSON-RPC request that carries params, and returns the client so a
// construction site reads as one expression.
func (c *DynamicAuthClient) WithMeta(meta map[string]string) *DynamicAuthClient {
	c.meta = meta
	return c
}

// WithHeaders sets the definition's spec.headers the client sends with every
// request, next to the bearer the OAuth handler injects, and returns the
// client so a construction site reads as one expression. Callers pass the
// set through DefinitionHeaders; an Authorization entry would be overridden
// by the handler's bearer anyway.
func (c *DynamicAuthClient) WithHeaders(headers map[string]string) *DynamicAuthClient {
	c.headers = headers
	return c
}

// WithHeaderFunc sets a function whose headers are added to every request,
// resolved per request so a value that changes over the connection's life (the
// session's ID token of spec.auth.forwardIdentity) is current on each call. The
// headers are set after the OAuth handler's bearer, so the function must not
// return Authorization. A nil function adds nothing. Returns the client so a
// construction site reads as one expression.
func (c *DynamicAuthClient) WithHeaderFunc(fn transport.HTTPHeaderFunc) *DynamicAuthClient {
	c.headerFunc = fn
	return c
}

// WithTransport sets the base HTTP transport every request of the client
// ends on, the backend's and the OAuth handler's (api.ServerTransport), and
// returns the client so a construction site reads as one expression. nil
// keeps egress.Platform.
func (c *DynamicAuthClient) WithTransport(rt http.RoundTripper) *DynamicAuthClient {
	c.setTransport(rt)
	return c
}

// WithTimeout sets the budget every operation on the client runs under, the
// server's spec.timeout (see baseMCPClient.timeout), and returns the client
// so a construction site reads as one expression.
func (c *DynamicAuthClient) WithTimeout(timeout time.Duration) *DynamicAuthClient {
	c.setTimeout(timeout)
	return c
}

// WithMaxCallDuration sets how long progress may keep a tool call going, the
// server's spec.progress.maxDuration (see baseMCPClient.maxCallDuration), and
// returns the client so a construction site reads as one expression.
func (c *DynamicAuthClient) WithMaxCallDuration(maxCallDuration time.Duration) *DynamicAuthClient {
	c.setMaxCallDuration(maxCallDuration)
	return c
}

// WithAuthLossHandler registers a function invoked once when the client's
// authentication is observed lost: the token store no longer holds a token,
// or the server keeps rejecting the held token with 401 (authLossThreshold
// consecutive failures either way). The handler runs on its own goroutine and
// is expected to retire this client — a lost grant never heals on its own, it
// needs a human to re-authenticate, so leaving the client running means
// mcp-go's continuous listener retries (and logs) every second forever.
//
// Returns the client so a construction site reads as one expression.
func (c *DynamicAuthClient) WithAuthLossHandler(fn func(reason string)) *DynamicAuthClient {
	c.onAuthLost = fn
	return c
}

// NewDynamicAuthClient creates a new StreamableHTTP-based MCP client with mcp-go's
// built-in OAuth handler. The TokenStore is queried on each HTTP request to get
// the current access token for bearer injection.
//
// Args:
//   - url: The MCP server URL
//   - tokenStore: Adapter providing OAuth tokens (implements transport.TokenStore)
//   - scope: The OAuth scope for this connection
//   - clientID: The OAuth client_id the tokens were issued under (CIMD URL or
//     DCR-registered id); mcp-go sends it on token refresh requests
//   - clientSecret: The client secret when the issuer registered muster as a
//     confidential client via DCR; empty for public clients
//
// Returns a new DynamicAuthClient ready for initialization.
func NewDynamicAuthClient(url string, tokenStore transport.TokenStore, scope, clientID, clientSecret string) *DynamicAuthClient {
	return &DynamicAuthClient{
		url:          url,
		tokenStore:   tokenStore,
		scope:        scope,
		clientID:     clientID,
		clientSecret: clientSecret,
	}
}

// Initialize establishes the connection and performs protocol handshake.
// Uses mcp-go's WithHTTPOAuth for automatic token injection and typed 401 handling.
func (c *DynamicAuthClient) Initialize(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.connected {
		return nil
	}

	c.reconnect = c.connectLocked
	return c.connectLocked(ctx)
}

// oauthHandlerTimeout bounds each call of mcp-go's OAuth handler, its
// default.
const oauthHandlerTimeout = 30 * time.Second

// oauthHandlerClient is the HTTP client of mcp-go's OAuth handler on base,
// with the cross-origin redirect rule in place of mcp-go's own policy. Like
// mcp-go's policy it refuses a redirect from https to plain http, which
// would let anyone on the path answer with metadata naming their own token
// endpoint.
func oauthHandlerClient(base http.RoundTripper) *http.Client {
	client := egress.NewClient(base)
	client.Timeout = oauthHandlerTimeout
	crossOrigin := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 0 && via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
			return fmt.Errorf("refusing a redirect from https to %s: %s", req.URL.Scheme, req.URL.Redacted())
		}
		return crossOrigin(req, via)
	}
	return client
}

// connectLocked creates the mcp-go client and performs the handshake. Caller
// must hold c.mu for writing; also runs as the session-recovery reconnect.
func (c *DynamicAuthClient) connectLocked(ctx context.Context) error {
	logging.Debug("DynamicAuthClient", "Creating StreamableHTTP client for URL: %s with OAuth handler", c.url)

	// The detector watches both places a lost grant shows up: the token store
	// (token gone) and the wire (token rejected with 401). Nil when no handler
	// is registered — every observer method tolerates a nil detector.
	var detector *authLossDetector
	if c.onAuthLost != nil {
		detector = &authLossDetector{onAuthLost: c.onAuthLost}
	}

	var opts []transport.StreamableHTTPCOption
	if c.tokenStore != nil {
		tokenStore := c.tokenStore
		if detector != nil {
			tokenStore = &authObservingTokenStore{TokenStore: tokenStore, detector: detector}
		}
		opts = append(opts, transport.WithHTTPOAuth(transport.OAuthConfig{
			ClientID:     c.clientID,
			ClientSecret: c.clientSecret,
			TokenStore:   tokenStore,
			Scopes:       []string{c.scope},
			// The handler's own calls (a refresh at the server's token
			// endpoint) go where the backend's do.
			HTTPClient: oauthHandlerClient(c.baseTransport()),
		}))
	}

	// The definition's headers are set on the request before the OAuth
	// handler's bearer, so a server that selects what it serves by a header
	// (a toolset selector) sees them on the handshake and on every call.
	if len(c.headers) > 0 {
		opts = append(opts, transport.WithHTTPHeaders(c.headers))
		logging.Debug("DynamicAuthClient", "Configured %d definition headers", len(c.headers))
	}
	opts = append(opts, transport.WithHTTPHeaderFunc(withCallHeaders(c.headerFunc)))

	// The OAuth handler is separate from the transport's HTTP client, so a
	// metadata-injecting client composes with bearer injection instead of
	// replacing it.
	httpClient := httpClientFor(c.baseTransport(), c.meta)
	if detector != nil {
		httpClient.Transport = &authObservingTransport{next: httpClient.Transport, detector: detector}
	}
	// Record the POST status and any Retry-After so a refused or rate-limited
	// initialize is typed with the status mcp-go drops, the way the
	// static-header client already is (see initializeError).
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
			logging.Debug("DynamicAuthClient", "Authentication required for URL: %s", c.url)
			return authErr
		}
		return fmt.Errorf("failed to start StreamableHTTP transport: %w", err)
	}

	initResult, err := c.initialize(ctx, mcpClient, mcp.Implementation{Name: clientName, Version: clientVersion})
	if err != nil {
		_ = mcpClient.Close()

		if authErr := CheckForAuthRequiredError(ctx, err, c.url); authErr != nil {
			logging.Debug("DynamicAuthClient", "Authentication required for URL: %s", c.url)
			return authErr
		}

		if listenErr := c.checkListenInitializeError(c.url, err); listenErr != nil {
			return listenErr
		}

		// A 4xx (path not served yet, legacy SSE) or a 429/503 transient
		// refusal is typed with the status and the Retry-After, so the
		// person's session connect names the real cause instead of "likely a
		// legacy SSE server" and keeps the grant to retry (issue #1303).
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

	logging.Debug("DynamicAuthClient", "StreamableHTTP client initialized with OAuth handler. Server: %s, Version: %s",
		initResult.ServerInfo.Name, initResult.ServerInfo.Version)

	return nil
}

// Close cleanly shuts down the client connection
func (c *DynamicAuthClient) Close() error {
	return c.closeClient()
}

// ListTools returns all available tools from the server
func (c *DynamicAuthClient) ListTools(ctx context.Context) ([]mcp.Tool, error) {
	return c.listTools(ctx)
}

// CallTool executes a specific tool and returns the result
func (c *DynamicAuthClient) CallTool(ctx context.Context, name string, args map[string]interface{}) (*mcp.CallToolResult, error) {
	return c.callTool(ctx, name, args)
}

// ListResources returns all available resources from the server
func (c *DynamicAuthClient) ListResources(ctx context.Context) ([]mcp.Resource, error) {
	return c.listResources(ctx)
}

// ReadResource retrieves a specific resource
func (c *DynamicAuthClient) ReadResource(ctx context.Context, uri string) (*mcp.ReadResourceResult, error) {
	return c.readResource(ctx, uri)
}

// ListPrompts returns all available prompts from the server
func (c *DynamicAuthClient) ListPrompts(ctx context.Context) ([]mcp.Prompt, error) {
	return c.listPrompts(ctx)
}

// GetPrompt retrieves a specific prompt
func (c *DynamicAuthClient) GetPrompt(ctx context.Context, name string, args map[string]interface{}) (*mcp.GetPromptResult, error) {
	return c.getPrompt(ctx, name, args)
}

// Ping checks if the server is responsive
func (c *DynamicAuthClient) Ping(ctx context.Context) error {
	return c.ping(ctx)
}

// OnNotification registers a handler for server-pushed notifications.
func (c *DynamicAuthClient) OnNotification(handler func(mcp.JSONRPCNotification)) {
	c.onNotification(handler)
}
