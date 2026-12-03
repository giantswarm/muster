package mock

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/muster/v5/internal/mcpevents"
)

// HTTPTransportType represents the type of HTTP transport for mock servers
type HTTPTransportType string

const (
	// HTTPTransportStreamableHTTP uses streamable HTTP protocol
	HTTPTransportStreamableHTTP HTTPTransportType = "streamable-http"
	// HTTPTransportSSE uses Server-Sent Events protocol
	HTTPTransportSSE HTTPTransportType = "sse"
)

// HTTPServer wraps a mock MCP server with HTTP transport capabilities.
// It can serve either SSE or streamable-http transport types.
type HTTPServer struct {
	mockServer    *Server
	httpServer    *http.Server
	sseServer     *server.SSEServer
	listener      net.Listener
	transport     HTTPTransportType
	port          int
	mu            sync.RWMutex
	running       bool
	debug         bool
	shutdownError error
	// outage, when armed, answers requests with a fixed HTTP status before
	// the MCP handler sees them. It survives Stop/StartOnPort.
	outage outageGate
	// live is the MCP handler behind the listening port; Redeploy replaces it.
	live *swappableHandler
	// conns are the open connections, which Redeploy closes.
	conns openConns
	// recorder records the requests the server receives and answers tool
	// faults, behind the outage gate; it survives Stop/StartOnPort and
	// Redeploy.
	recorder callRecorder
}

// openConns tracks a server's open connections (http.Server.ConnState).
type openConns struct {
	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

func (o *openConns) track(conn net.Conn, state http.ConnState) {
	o.mu.Lock()
	defer o.mu.Unlock()
	switch state {
	case http.StateNew:
		if o.conns == nil {
			o.conns = make(map[net.Conn]struct{})
		}
		o.conns[conn] = struct{}{}
	case http.StateClosed, http.StateHijacked:
		delete(o.conns, conn)
	}
}

// closeAll closes every open connection, as a process that exits does.
func (o *openConns) closeAll() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for conn := range o.conns {
		_ = conn.Close()
	}
	clear(o.conns)
}

// swappableHandler serves the handler it currently holds and lets Redeploy
// replace it while the listener keeps accepting connections.
type swappableHandler struct {
	mu sync.RWMutex
	h  http.Handler
}

func (s *swappableHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	h := s.h
	s.mu.RUnlock()
	h.ServeHTTP(w, r)
}

func (s *swappableHandler) set(h http.Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.h = h
}

// NewHTTPServer creates a new HTTP mock server from an existing mock server
func NewHTTPServer(mockServer *Server, transport HTTPTransportType, debug bool) *HTTPServer {
	return &HTTPServer{
		mockServer: mockServer,
		transport:  transport,
		debug:      debug,
	}
}

// NewHTTPServerFromConfig creates a new HTTP mock server from a config file
func NewHTTPServerFromConfig(configPath string, transport HTTPTransportType, debug bool) (*HTTPServer, error) {
	mockServer, err := NewServerFromFile(configPath, debug)
	if err != nil {
		return nil, fmt.Errorf("failed to create mock server from config: %w", err)
	}

	return NewHTTPServer(mockServer, transport, debug), nil
}

// createHandler creates the appropriate HTTP handler based on the transport type.
// This is called after s.port has been set since SSE needs the port for baseURL.
// Note: Caller must hold the lock on s.mu.
func (s *HTTPServer) createHandler() http.Handler {
	switch s.transport {
	case HTTPTransportSSE:
		baseURL := fmt.Sprintf("http://localhost:%d", s.port)
		s.sseServer = server.NewSSEServer(
			s.mockServer.mcp(),
			server.WithBaseURL(baseURL),
			server.WithSSEEndpoint("/sse"),
			server.WithMessageEndpoint("/message"),
			server.WithKeepAlive(true),
			server.WithKeepAliveInterval(30*time.Second),
		)
		return s.sseServer
	case HTTPTransportStreamableHTTP:
		fallthrough
	default:
		// The request headers ride on the handler context for echo_headers
		// tools; the OAuth middleware runs before this handler, so a
		// protected mock sees them too.
		var h http.Handler = server.NewStreamableHTTPServer(s.mockServer.mcp(),
			server.WithStateful(true),
			server.WithAllowedHosts(OrganizationHost),
			server.WithHTTPContextFunc(withRequestHeaders))
		if events := s.mockServer.events; events != nil {
			// The MCP events extension, which mcp-go does not know, is
			// served in front of it; its history outlives a redeploy, as
			// an upstream's does.
			h = mcpevents.Handler(h, events, mcpevents.Options{})
		}
		return h
	}
}

// EmitEvents appends occurrences to one of the server's event types and
// wakes the streams of it: the upstream events happening.
func (s *HTTPServer) EmitEvents(name string, occurrences []EventOccurrenceConfig) error {
	if s.mockServer.events == nil {
		return fmt.Errorf("mock server on port %d declares no event types", s.Port())
	}
	return s.mockServer.events.Emit(name, occurrences)
}

// startServing starts the HTTP server with the given listener.
// It creates the handler, starts serving in a goroutine, and marks the server as running.
// Note: Caller must hold the lock on s.mu, and s.port must already be set.
func (s *HTTPServer) startServing() {
	if s.debug {
		fmt.Fprintf(os.Stderr, "🌐 Starting mock HTTP server (%s) on port %d\n", s.transport, s.port)
	}

	s.live = &swappableHandler{h: s.createHandler()}
	httpServer := &http.Server{ //nolint:gosec
		Handler:   s.outage.wrap(principalGate(s.recorder.principalVerifier, s.recorder.wrap(s.live))),
		ConnState: s.conns.track,
	}
	s.httpServer = httpServer
	listener := s.listener

	// Start serving in background, on the captured server and listener:
	// Stop clears the fields and may run before this goroutine is scheduled.
	go func() {
		if err := httpServer.Serve(listener); err != nil && err != http.ErrServerClosed {
			s.mu.Lock()
			s.shutdownError = err
			s.mu.Unlock()
			if s.debug {
				fmt.Fprintf(os.Stderr, "❌ Mock HTTP server error: %v\n", err)
			}
		}
	}()

	s.running = true

	if s.debug {
		fmt.Fprintf(os.Stderr, "✅ Mock HTTP server started on port %d with %s transport\n", s.port, s.transport)
	}
}

// Start starts the HTTP server on a dynamically allocated port.
// Returns the port number the server is listening on.
func (s *HTTPServer) Start(ctx context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.running {
		return s.port, nil
	}

	// Find an available port by listening on :0
	listener, err := net.Listen("tcp", ":0") //nolint:gosec
	if err != nil {
		return 0, fmt.Errorf("failed to find available port: %w", err)
	}

	s.listener = listener
	s.port = listener.Addr().(*net.TCPAddr).Port

	s.startServing()
	return s.port, nil
}

// StartOnPort starts the HTTP server on a specific port.
// This is useful when you need to control the port (e.g., for deterministic testing).
func (s *HTTPServer) StartOnPort(ctx context.Context, port int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.running {
		if s.port == port {
			return nil
		}
		return fmt.Errorf("server already running on port %d", s.port)
	}

	addr := fmt.Sprintf(":%d", port)
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("failed to listen on port %d: %w", port, err)
	}

	s.listener = listener
	s.port = port

	s.startServing()
	return nil
}

// Stop gracefully shuts down the HTTP server
func (s *HTTPServer) Stop(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.running {
		return nil
	}

	if s.debug {
		fmt.Fprintf(os.Stderr, "🛑 Stopping mock HTTP server on port %d\n", s.port)
	}

	// Use shutdown context with timeout
	shutdownCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		shutdownCtx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}

	if s.httpServer != nil {
		if err := s.httpServer.Shutdown(shutdownCtx); err != nil {
			// Force close if graceful shutdown fails
			_ = s.httpServer.Close()
			if s.debug {
				fmt.Fprintf(os.Stderr, "⚠️  Force closed mock HTTP server: %v\n", err)
			}
		}
	}
	// Shutdown only closes the listeners Serve has registered. When Stop runs
	// before the serving goroutine got there, the port would stay bound until
	// that goroutine returns; release it here so StartOnPort can rebind at once.
	if s.listener != nil {
		_ = s.listener.Close()
		s.listener = nil
	}

	s.running = false
	s.httpServer = nil
	s.sseServer = nil

	if s.debug {
		fmt.Fprintf(os.Stderr, "✅ Mock HTTP server stopped\n")
	}

	return nil
}

// Redeploy replaces the MCP handler behind the listening port with a fresh
// one, built from the server's tools with change applied: every MCP session
// the old handler knew is forgotten, and the port never stopped accepting --
// a backend pod replaced behind the same Service, by the same image or by
// one that offers other tools. The open connections close, as the old
// process's do when it exits, streams included. A client that keeps using its
// session id is answered 404 ("Invalid session ID") by the new handler, as
// mcp-go's streamable-HTTP server answers for a session it does not know. A
// changed tool set announces itself to nobody: the new process has never seen
// a client's session or subscription, so no notifications/tools/list_changed
// goes out.
func (s *HTTPServer) Redeploy(change ToolSetChange) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running {
		return fmt.Errorf("mock server on port %d is not running", s.port)
	}
	s.mockServer.redeploy(change)
	s.live.set(s.createHandler())
	s.conns.closeAll()
	if s.debug {
		fmt.Fprintf(os.Stderr, "🔁 Redeployed mock HTTP server on port %d: sessions forgotten, %s\n", s.port, change.Summary())
	}
	return nil
}

// Port returns the port the server is listening on
func (s *HTTPServer) Port() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.port
}

// IsRunning returns whether the server is currently running
func (s *HTTPServer) IsRunning() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.running
}

// Transport returns the transport type used by the server
func (s *HTTPServer) Transport() HTTPTransportType {
	return s.transport
}

// Endpoint returns the full endpoint URL for the server
func (s *HTTPServer) Endpoint() string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if !s.running {
		return ""
	}

	switch s.transport {
	case HTTPTransportSSE:
		return fmt.Sprintf("http://localhost:%d/sse", s.port)
	case HTTPTransportStreamableHTTP:
		fallthrough
	default:
		return fmt.Sprintf("http://localhost:%d/mcp", s.port)
	}
}

// AddDynamicTool adds a tool to the running mock server at runtime.
// This triggers a notifications/tools/list_changed notification to connected clients.
func (s *HTTPServer) AddDynamicTool(toolConfig ToolConfig) {
	s.mockServer.AddDynamicTool(toolConfig)
}

// RemoveDynamicTool removes a tool from the running mock server at runtime.
// This triggers a notifications/tools/list_changed notification to connected clients.
func (s *HTTPServer) RemoveDynamicTool(toolName string) {
	s.mockServer.RemoveDynamicTool(toolName)
}

// GetError returns any error that occurred during server operation
func (s *HTTPServer) GetError() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.shutdownError
}

// WaitForReady waits for the server to be ready to accept connections
func (s *HTTPServer) WaitForReady(ctx context.Context) error {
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
