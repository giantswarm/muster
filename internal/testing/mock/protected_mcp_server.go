package mock

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/giantswarm/muster/v5/internal/template"

	"github.com/mark3labs/mcp-go/server"
)

// ProtectedMCPServerConfig configures an OAuth-protected mock MCP server
type ProtectedMCPServerConfig struct {
	// Name is the name of this MCP server
	Name string

	// OAuthServer is the mock OAuth server to validate tokens against
	OAuthServer *OAuthServer

	// Issuer is the expected token issuer (used for WWW-Authenticate header)
	Issuer string

	// RequiredScope is the OAuth scope required to access this server
	RequiredScope string

	// OmitResourceMetadata makes the server publish no RFC 9728 metadata:
	// the 401 challenge carries no resource_metadata pointer and
	// /.well-known/oauth-protected-resource is not served. The aggregator
	// then learns the authorization server only from an operator pin
	// (spec.auth.authorizationServer), the shape of a backend that does not
	// implement resource metadata.
	OmitResourceMetadata bool

	// AdvertisedIssuer, when set, is the authorization server the RFC 9728
	// metadata and the 401 challenge name instead of the one tokens are
	// validated against: a backend that accepts tokens from an authorization
	// server other than the one it advertises.
	AdvertisedIssuer string

	// Tools are the tools to expose when authenticated
	Tools []ToolConfig

	// Transport is the HTTP transport type (sse or streamable-http)
	Transport HTTPTransportType

	// TrustJWKSURL, when set, switches token validation from the mock OAuth
	// server's opaque-token check to JWT signature verification against this
	// JWKS endpoint (the trusted issuer's JWKS, a dex stand-in). This is how
	// a backend proves it accepts a forwarded IdP-issued token end-to-end.
	TrustJWKSURL string

	// TrustJWKSRootCAs verifies the TLS certificate of the TrustJWKSURL
	// endpoint (mock issuers serve TLS with a test CA). nil keeps the
	// system pool.
	TrustJWKSRootCAs *x509.CertPool

	// ExpectedAudience is the aud value the minted token must carry when
	// TrustJWKSURL is set. Empty accepts any audience.
	ExpectedAudience string

	// ExpectedIssuer is the iss value the minted token must carry when
	// TrustJWKSURL is set. Empty accepts any issuer.
	ExpectedIssuer string

	// StartAnonymous makes the server accept every request without a token
	// until SetAuthRequired(true): the old, anonymous pod of a backend that
	// is being rolled over to OAuth. While anonymous it publishes no RFC 9728
	// metadata either.
	StartAnonymous bool

	// ConnectDelay holds every handshake request (initialize, or
	// server/discover from 2026-07-28) for this long before the server
	// answers it: a backend that is slow to connect, so a scenario can prove
	// what the aggregator does while a session's connect to it is still in
	// flight.
	ConnectDelay time.Duration

	// ProtocolVersion, when set, is the revision the server stands for, as
	// the protocol_version of a plain mock (addRevisionHooks).
	ProtocolVersion string

	// Now is the scenario clock the server records calls on (Calls); nil
	// keeps the system time.
	Now func() time.Time

	// Debug enables debug logging
	Debug bool
}

// ProtectedMCPServer is a mock MCP server that requires OAuth authentication
type ProtectedMCPServer struct {
	config         ProtectedMCPServerConfig
	mockServer     *Server //nolint:unused
	mcpServer      *server.MCPServer
	templateEngine *template.Engine
	toolHandlers   map[string]*ToolHandler
	httpServer     *http.Server
	listener       net.Listener
	port           int
	running        bool
	mu             sync.RWMutex
	// outage, when armed, answers requests with a fixed HTTP status before
	// the OAuth middleware sees them. It survives Stop/StartOnPort.
	outage outageGate
	// authRequired is whether requests need a valid bearer token. Flipped by
	// SetAuthRequired; survives Stop/StartOnPort and Redeploy.
	authRequired atomic.Bool
	// live is the handler behind the listening port; Redeploy replaces it.
	live *swappableHandler
	// conns are the open connections, which Redeploy closes.
	conns openConns
	// rejected and rejectedExpired count the requests answered with 401,
	// all of them and those whose bearer had expired. They survive
	// Stop/StartOnPort and Redeploy.
	rejected, rejectedExpired atomic.Int64
	// recorder records the requests the OAuth middleware lets through and
	// answers tool faults; it survives Stop/StartOnPort and Redeploy.
	recorder callRecorder
}

// Rejections returns how many requests the server answered with 401, and
// how many of them presented a bearer past its exp (JWKS validation only:
// a token of the mock authorization server is opaque to the backend).
func (s *ProtectedMCPServer) Rejections() (rejected, expired int64) {
	return s.rejected.Load(), s.rejectedExpired.Load()
}

// NewProtectedMCPServer creates a new OAuth-protected mock MCP server
func NewProtectedMCPServer(config ProtectedMCPServerConfig) (*ProtectedMCPServer, error) {
	if config.Transport == "" {
		config.Transport = HTTPTransportStreamableHTTP
	}

	s := &ProtectedMCPServer{config: config}
	s.authRequired.Store(!config.StartAnonymous)
	s.recorder.now = config.Now
	if config.OAuthServer != nil {
		// The mock authorization server's tokens are opaque: whose they are
		// is in its own record of the token.
		s.recorder.subjectOf = func(token string) string {
			if info := config.OAuthServer.GetTokenInfo(token); info != nil {
				return info.Subject
			}
			return ""
		}
	}
	return s, nil
}

// SetAuthRequired switches the server between answering anonymously and
// requiring a bearer token (401 with the RFC 9728 challenge). The change
// applies to the next request; sessions already established stay.
func (s *ProtectedMCPServer) SetAuthRequired(required bool) {
	s.authRequired.Store(required)
	if s.config.Debug {
		fmt.Fprintf(os.Stderr, "🔒 Protected MCP server %s: auth required = %t\n", s.config.Name, required)
	}
}

// AuthRequired reports whether requests currently need a bearer token.
func (s *ProtectedMCPServer) AuthRequired() bool {
	return s.authRequired.Load()
}

// Redeploy replaces the handler behind the listening port with a fresh one
// built from the server's tools (configured and added at runtime) with change
// applied: every MCP session is forgotten and every open connection closed
// while the port keeps accepting, and a changed tool set is announced to
// nobody, see HTTPServer.Redeploy.
func (s *ProtectedMCPServer) Redeploy(change ToolSetChange) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running {
		return fmt.Errorf("protected MCP server %s is not running", s.config.Name)
	}
	s.config.Tools = change.apply(s.config.Tools)
	handler, err := s.createProtectedHandler()
	if err != nil {
		return fmt.Errorf("failed to create handler: %w", err)
	}
	s.live.set(handler)
	s.conns.closeAll()
	if s.config.Debug {
		fmt.Fprintf(os.Stderr, "🔁 Redeployed protected MCP server %s on port %d: sessions forgotten, %s\n", s.config.Name, s.port, change.Summary())
	}
	return nil
}

// Start starts the protected MCP server on a random available port
func (s *ProtectedMCPServer) Start(ctx context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.running {
		return s.port, nil
	}

	listener, err := net.Listen("tcp", ":0") //nolint:gosec
	if err != nil {
		return 0, fmt.Errorf("failed to listen: %w", err)
	}

	s.listener = listener
	s.port = listener.Addr().(*net.TCPAddr).Port

	// Create the protected HTTP handler
	handler, err := s.createProtectedHandler()
	if err != nil {
		_ = listener.Close()
		return 0, fmt.Errorf("failed to create handler: %w", err)
	}

	s.live = &swappableHandler{h: handler}
	httpServer := &http.Server{Handler: s.outage.wrap(s.live), ConnState: s.conns.track} //nolint:gosec
	s.httpServer = httpServer

	// Serve on the captured server, not on the field: Stop clears the field
	// and may run before this goroutine is scheduled.
	go func() {
		if err := httpServer.Serve(listener); err != nil && err != http.ErrServerClosed {
			if s.config.Debug {
				fmt.Fprintf(os.Stderr, "Protected MCP server error: %v\n", err)
			}
		}
	}()

	s.running = true

	if s.config.Debug {
		fmt.Fprintf(os.Stderr, "🔒 Protected MCP server %s started on port %d\n", s.config.Name, s.port)
	}

	return s.port, nil
}

// StartOnPort starts the protected MCP server on a specific port. It lets a
// scenario bring a server back on the port muster already knows it by after a
// Stop, so the MCPServer definition keeps pointing at a live endpoint.
func (s *ProtectedMCPServer) StartOnPort(ctx context.Context, port int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.running {
		if s.port == port {
			return nil
		}
		return fmt.Errorf("server already running on port %d", s.port)
	}

	listener, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return fmt.Errorf("failed to listen on port %d: %w", port, err)
	}

	s.listener = listener
	s.port = port

	handler, err := s.createProtectedHandler()
	if err != nil {
		_ = listener.Close()
		return fmt.Errorf("failed to create handler: %w", err)
	}

	s.live = &swappableHandler{h: handler}
	httpServer := &http.Server{Handler: s.outage.wrap(s.live), ConnState: s.conns.track} //nolint:gosec
	s.httpServer = httpServer

	// Serve on the captured server, not on the field: Stop clears the field
	// and may run before this goroutine is scheduled.
	go func() {
		if err := httpServer.Serve(listener); err != nil && err != http.ErrServerClosed {
			if s.config.Debug {
				fmt.Fprintf(os.Stderr, "Protected MCP server error: %v\n", err)
			}
		}
	}()

	s.running = true

	if s.config.Debug {
		fmt.Fprintf(os.Stderr, "🔒 Protected MCP server %s started on port %d\n", s.config.Name, s.port)
	}
	return nil
}

// Stop stops the protected MCP server
func (s *ProtectedMCPServer) Stop(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.running {
		return nil
	}

	if s.config.Debug {
		fmt.Fprintf(os.Stderr, "🔒 Stopping protected MCP server %s on port %d\n", s.config.Name, s.port)
	}

	// Shutdown closes the listener at once but then waits for open
	// connections to drain, and a streamable-HTTP client keeps its
	// notification stream open indefinitely. Give the drain a bounded grace
	// period and force-close what is left, as HTTPServer.Stop does.
	shutdownCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		shutdownCtx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	if err := s.httpServer.Shutdown(shutdownCtx); err != nil {
		_ = s.httpServer.Close()
		if s.config.Debug {
			fmt.Fprintf(os.Stderr, "⚠️  Force closed protected MCP server %s: %v\n", s.config.Name, err)
		}
	}
	// Release the port even when the serving goroutine has not registered the
	// listener yet, so StartOnPort can rebind at once (see HTTPServer.Stop).
	if s.listener != nil {
		_ = s.listener.Close()
		s.listener = nil
	}
	s.running = false
	s.httpServer = nil
	return nil
}

// Port returns the port the server is listening on
func (s *ProtectedMCPServer) Port() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.port
}

// IsRunning returns whether the server is currently running
func (s *ProtectedMCPServer) IsRunning() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.running
}

// Endpoint returns the MCP endpoint URL
func (s *ProtectedMCPServer) Endpoint() string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if !s.running {
		return ""
	}

	switch s.config.Transport {
	case HTTPTransportSSE:
		return fmt.Sprintf("http://localhost:%d/sse", s.port)
	default:
		return fmt.Sprintf("http://localhost:%d/mcp", s.port)
	}
}

// advertisedIssuer is the authorization server the backend names in its
// RFC 9728 metadata and 401 challenges: AdvertisedIssuer when set, else the
// one it validates tokens against.
func (s *ProtectedMCPServer) advertisedIssuer() string {
	if s.config.AdvertisedIssuer != "" {
		return s.config.AdvertisedIssuer
	}
	return s.GetIssuer()
}

// GetIssuer returns the OAuth issuer for this server
func (s *ProtectedMCPServer) GetIssuer() string {
	if s.config.Issuer != "" {
		return s.config.Issuer
	}
	if s.config.OAuthServer != nil {
		return s.config.OAuthServer.GetIssuerURL()
	}
	return ""
}

// createProtectedHandler wraps the MCP handler with OAuth validation
func (s *ProtectedMCPServer) createProtectedHandler() (http.Handler, error) {
	// Create the underlying MCP server
	hooks := &server.Hooks{}
	if s.config.ConnectDelay > 0 {
		hooks.AddOnRequestInitialization(func(ctx context.Context, _ any, message any) error {
			if !isHandshake(message) {
				return nil
			}
			select {
			case <-time.After(s.config.ConnectDelay):
			case <-ctx.Done():
			}
			return nil
		})
	}
	if s.config.ProtocolVersion != "" {
		addRevisionHooks(hooks, s.config.ProtocolVersion)
	}
	mcpServer := server.NewMCPServer(
		fmt.Sprintf("protected-%s", s.config.Name),
		"1.0.0",
		server.WithToolCapabilities(true),
		server.WithResourceCapabilities(false, false),
		server.WithPromptCapabilities(false),
		server.WithHooks(hooks),
		server.WithToolHandlerMiddleware(answerToolFaults),
	)
	s.mcpServer = mcpServer

	// Create template engine for response rendering
	s.templateEngine = template.New()
	s.toolHandlers = make(map[string]*ToolHandler)

	// Register tools if provided
	for _, toolConfig := range s.config.Tools {
		handler := NewToolHandler(toolConfig, s.templateEngine, s.config.Debug)
		if handler != nil {
			s.toolHandlers[toolConfig.Name] = handler
			mcpServer.AddTool(handler.createMCPTool(), handler.createMCPHandler())
		}
	}

	var underlyingHandler http.Handler
	switch s.config.Transport {
	case HTTPTransportSSE:
		baseURL := fmt.Sprintf("http://localhost:%d", s.port)
		underlyingHandler = server.NewSSEServer(
			mcpServer,
			server.WithBaseURL(baseURL),
			server.WithSSEEndpoint("/sse"),
			server.WithMessageEndpoint("/message"),
		)
	default:
		// The request headers ride on the handler context for echo_headers
		// tools, the same as on the plain mock.
		underlyingHandler = server.NewStreamableHTTPServer(mcpServer,
			server.WithStateful(true),
			server.WithAllowedHosts(OrganizationHost),
			server.WithHTTPContextFunc(withRequestHeaders))
	}

	// Create OAuth protection middleware. The recorder sits behind it: a
	// request answered 401 never reached the backend's MCP server.
	protectedHandler := &oauthProtectionMiddleware{
		required:             s.authRequired.Load,
		handler:              s.recorder.wrap(underlyingHandler),
		oauthServer:          s.config.OAuthServer,
		issuer:               s.advertisedIssuer(),
		requiredScope:        s.config.RequiredScope,
		omitResourceMetadata: s.config.OmitResourceMetadata,
		debug:                s.config.Debug,
		rejected:             &s.rejected,
		rejectedExpired:      &s.rejectedExpired,
	}
	if s.config.TrustJWKSURL != "" {
		protectedHandler.jwksValidator = newJWKSValidator(
			s.config.TrustJWKSURL, s.config.ExpectedAudience, s.config.ExpectedIssuer, s.config.TrustJWKSRootCAs)
	}

	// Create a mux to handle special endpoints
	mux := http.NewServeMux()

	// Serve OAuth protected resource metadata (RFC 9728)
	// This tells clients where to find the authorization server
	// Format matches real mcp-kubernetes (mcp-oauth library)
	resourceMetadata := func(w http.ResponseWriter, r *http.Request) {
		resourceURL := fmt.Sprintf("http://localhost:%d", s.port)
		metadata := map[string]interface{}{
			"resource":                 resourceURL,
			"authorization_servers":    []string{s.advertisedIssuer()},
			"bearer_methods_supported": []string{"header"},
		}
		if s.config.RequiredScope != "" {
			metadata["scopes_supported"] = []string{s.config.RequiredScope}
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(metadata)
	}
	if s.config.OmitResourceMetadata {
		// A backend without RFC 9728 support: nothing to discover.
		resourceMetadata = http.NotFound
	}
	mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
		if !s.authRequired.Load() {
			// An anonymous backend publishes no resource metadata.
			http.NotFound(w, r)
			return
		}
		resourceMetadata(w, r)
	})

	// Pass all other requests to the protected handler
	mux.Handle("/", protectedHandler)

	return mux, nil
}

// oauthProtectionMiddleware validates OAuth tokens before passing to MCP handler
type oauthProtectionMiddleware struct {
	// required reports whether a bearer token is needed right now; false
	// passes every request through anonymously.
	required      func() bool
	handler       http.Handler
	oauthServer   *OAuthServer
	jwksValidator *jwksValidator
	issuer        string
	requiredScope string
	// omitResourceMetadata drops the resource_metadata pointer from 401s.
	omitResourceMetadata bool
	debug                bool
	// rejected and rejectedExpired are the server's counters (see
	// ProtectedMCPServer.Rejections).
	rejected, rejectedExpired *atomic.Int64
}

func (m *oauthProtectionMiddleware) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if m.required != nil && !m.required() {
		m.handler.ServeHTTP(w, r)
		return
	}
	// Check for Authorization header and extract Bearer token
	auth := r.Header.Get("Authorization")
	if auth == "" {
		if m.debug {
			fmt.Fprintf(os.Stderr, "🔒 Missing Authorization header, returning 401\n")
		}
		m.sendAuthChallenge(w, "invalid_token", "Missing Authorization header")
		return
	}

	token := ExtractBearerToken(auth)
	if token == "" {
		if m.debug {
			fmt.Fprintf(os.Stderr, "🔒 Invalid Authorization header format, returning 401\n")
		}
		m.sendAuthChallenge(w, "invalid_token", "Authorization header must use Bearer scheme")
		return
	}

	// JWKS mode: verify the bearer JWT's signature against the trusted JWKS
	// (e.g. muster's signing key) plus audience/issuer, and thread the decoded
	// claims down to the tool handler for echo_token tools.
	if m.jwksValidator != nil {
		claims, err := m.jwksValidator.validate(r.Context(), token)
		if err != nil {
			if errors.Is(err, errTokenExpired) {
				m.rejectedExpired.Add(1)
			}
			if m.debug {
				fmt.Fprintf(os.Stderr, "🔒 JWKS validation failed: %v, returning 401\n", err)
			}
			// The description states the reason, the way a real resource
			// server (mcp-oauth) does, so scenarios can assert that muster
			// surfaces the backend's own account of a rejection.
			m.sendAuthChallenge(w, "invalid_token", fmt.Sprintf("token validation failed: %v", err))
			return
		}
		r = r.WithContext(withReceivedToken(r.Context(), &receivedToken{Raw: token, Claims: claims,
			Authorization: &authorizationObservation{Subject: claims.Sub, Issuer: claims.Iss},
		}))
		if m.debug {
			fmt.Fprintf(os.Stderr, "🔒 JWKS-validated token (sub=%s), passing to MCP handler\n", claims.Sub)
		}
		m.handler.ServeHTTP(w, r)
		return
	}

	// Validate token with the OAuth server
	if m.oauthServer != nil {
		if !m.oauthServer.ValidateToken(token) {
			if m.debug {
				fmt.Fprintf(os.Stderr, "🔒 Token validation failed, returning 401\n")
			}
			m.sendAuthChallenge(w, "invalid_token", "The access token is invalid or expired")
			return
		}

		// Check scope if required
		if m.requiredScope != "" {
			tokenInfo := m.oauthServer.GetTokenInfo(token)
			if tokenInfo != nil && !strings.Contains(tokenInfo.Scope, m.requiredScope) {
				if m.debug {
					fmt.Fprintf(os.Stderr, "🔒 Token missing required scope %s, returning 403\n", m.requiredScope)
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte("insufficient_scope"))
				return
			}
		}
	}

	if m.debug {
		fmt.Fprintf(os.Stderr, "🔒 Token validated, passing request to MCP handler\n")
	}

	received := &receivedToken{Raw: token}
	if m.oauthServer != nil {
		if identity := m.oauthServer.GetTokenInfo(token); identity != nil {
			received.Authorization = &authorizationObservation{
				Subject: identity.Subject, Issuer: m.oauthServer.GetIssuerURL(),
				ClientID: identity.ClientID, Scopes: strings.Fields(identity.Scope),
			}
		}
	}
	r = r.WithContext(withReceivedToken(r.Context(), received))
	m.handler.ServeHTTP(w, r)
}

func (m *oauthProtectionMiddleware) sendAuthChallenge(w http.ResponseWriter, errorCode, errorDesc string) {
	m.rejected.Add(1)
	// Send WWW-Authenticate header per RFC 9728
	// Format matches real mcp-kubernetes (mcp-oauth library):
	// Bearer resource_metadata=".../.well-known/oauth-protected-resource", error="...", error_description="..."
	var params []string
	if !m.omitResourceMetadata {
		resourceMetadataURL := fmt.Sprintf("%s/.well-known/oauth-protected-resource", m.issuer)
		params = append(params, fmt.Sprintf(`resource_metadata="%s"`, resourceMetadataURL))
	}
	if errorCode != "" {
		params = append(params, fmt.Sprintf(`error="%s"`, errorCode))
	}
	if errorDesc != "" {
		// A quoted-string parameter cannot carry a bare double quote; a
		// validation error that quotes a value would end the parameter early.
		params = append(params, fmt.Sprintf(`error_description="%s"`, strings.ReplaceAll(errorDesc, `"`, "'")))
	}
	authHeader := "Bearer"
	if len(params) > 0 {
		authHeader += " " + strings.Join(params, ", ")
	}

	w.Header().Set("WWW-Authenticate", authHeader)
	w.WriteHeader(http.StatusUnauthorized)
}

// WaitForReady waits for the server to be ready to accept connections
func (s *ProtectedMCPServer) WaitForReady(ctx context.Context) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if s.IsRunning() {
				// Try to connect to verify it's really ready
				conn, err := net.DialTimeout("tcp", fmt.Sprintf("localhost:%d", s.Port()), 1*time.Second)
				if err == nil {
					_ = conn.Close()
					return nil
				}
			}
		}
	}
}

// AddDynamicTool adds a tool to the running protected MCP server at runtime.
// This triggers a notifications/tools/list_changed notification to connected clients.
func (s *ProtectedMCPServer) AddDynamicTool(toolConfig ToolConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.mcpServer == nil || s.templateEngine == nil {
		return
	}

	handler := NewToolHandler(toolConfig, s.templateEngine, s.config.Debug)
	s.toolHandlers[toolConfig.Name] = handler
	s.mcpServer.AddTool(handler.createMCPTool(), handler.createMCPHandler())
	// Kept in the configuration too, so a Redeploy rebuilds the tool set as it is.
	s.config.Tools = slices.DeleteFunc(s.config.Tools, func(t ToolConfig) bool { return t.Name == toolConfig.Name })
	s.config.Tools = append(s.config.Tools, toolConfig)

	if s.config.Debug {
		fmt.Fprintf(os.Stderr, "Dynamically added tool '%s' to protected server '%s'\n", toolConfig.Name, s.config.Name)
	}
}

// RemoveDynamicTool removes a tool from the running protected MCP server at runtime.
// This triggers a notifications/tools/list_changed notification to connected clients.
func (s *ProtectedMCPServer) RemoveDynamicTool(toolName string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.mcpServer == nil {
		return
	}

	delete(s.toolHandlers, toolName)
	s.mcpServer.DeleteTools(toolName)
	s.config.Tools = slices.DeleteFunc(s.config.Tools, func(t ToolConfig) bool { return t.Name == toolName })

	if s.config.Debug {
		fmt.Fprintf(os.Stderr, "Dynamically removed tool '%s' from protected server '%s'\n", toolName, s.config.Name)
	}
}

// GetName returns the server name
func (s *ProtectedMCPServer) GetName() string {
	return s.config.Name
}
