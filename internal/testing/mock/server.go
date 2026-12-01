package mock

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/template"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"gopkg.in/yaml.v3"
)

// Server represents a mock MCP server for testing
type Server struct {
	name string
	// tools is the tool set served: the configured tools, changed by
	// AddDynamicTool, RemoveDynamicTool and redeploy as they happen, so a
	// rebuilt server serves the set as it is.
	tools     []ToolConfig
	resources []ResourceConfig
	prompts   []PromptConfig
	// events serves the configured MCP event types (events.go); nil when
	// the server declares none, and does not offer the extension.
	events *mockEvents
	// protocolVersion, when set, replaces the revision mcp-go answers
	// initialize with; see buildMCPServer.
	protocolVersion string
	toolHandlers    map[string]*ToolHandler
	templateEngine  *template.Engine
	mcpServer       *server.MCPServer
	debug           bool
	mu              sync.RWMutex

	// clientProtocolVersion and clientName record the initialize request the
	// connecting client sent, which echo_handshake tools report back. mcp-go
	// echoes any revision from mcp.ValidProtocolVersions straight back to the
	// client, so the response alone cannot tell an asked-for revision apart
	// from one the server chose; the request is the only place the caller's
	// own ask is observable.
	clientProtocolVersion string
	clientName            string
}

// NewServerFromFile creates a new mock MCP server from a configuration file
func NewServerFromFile(configPath string, debug bool) (*Server, error) {
	// Read the config file directly
	content, err := os.ReadFile(configPath) //nolint:gosec
	if err != nil {
		return nil, fmt.Errorf("failed to read mock config file %s: %w", configPath, err)
	}

	// Parse the config structure that contains tools directly
	var configData struct {
		Tools           []ToolConfig     `yaml:"tools"`
		Resources       []ResourceConfig `yaml:"resources"`
		Prompts         []PromptConfig   `yaml:"prompts"`
		Events          []EventConfig    `yaml:"events"`
		ProtocolVersion string           `yaml:"protocol_version"`
	}
	if err := yaml.Unmarshal(content, &configData); err != nil {
		return nil, fmt.Errorf("failed to parse mock config file %s: %w", configPath, err)
	}

	// Extract name from file path for the server name
	name := filepath.Base(configPath)
	name = strings.TrimSuffix(name, filepath.Ext(name))

	mockServer := &Server{
		name:            name,
		tools:           configData.Tools,
		resources:       configData.Resources,
		prompts:         configData.Prompts,
		protocolVersion: configData.ProtocolVersion,
		templateEngine:  template.New(),
		debug:           debug,
	}
	if len(configData.Events) > 0 {
		mockServer.events = newMockEvents(configData.Events)
	}
	mockServer.mcpServer = mockServer.buildMCPServer()

	if debug {
		// Ensure debug output goes to stderr to not interfere with MCP protocol on stdout
		fmt.Fprintf(os.Stderr, "🔧 Mock MCP server '%s' initialized with %d tools and %d resources from %s\n", name, len(mockServer.toolHandlers), len(configData.Resources), configPath)
		for toolName := range mockServer.toolHandlers {
			fmt.Fprintf(os.Stderr, "  • %s\n", toolName)
		}
	}

	return mockServer, nil
}

// buildMCPServer builds the mcp-go server that serves s.tools, s.resources
// and s.prompts, and registers a handler for every tool. Called once at
// construction and again by redeploy, where the fresh instance stands for
// the process that took over: it knows no session and notifies nobody. The
// caller holds s.mu for writing when the server is already serving.
func (s *Server) buildMCPServer() *server.MCPServer {
	hooks := &server.Hooks{}
	hooks.AddBeforeInitialize(func(_ context.Context, _ any, req *mcp.InitializeRequest) {
		s.mu.Lock()
		s.clientProtocolVersion = req.Params.ProtocolVersion
		s.clientName = req.Params.ClientInfo.Name
		s.mu.Unlock()
	})
	if s.protocolVersion != "" {
		// protocol_version replaces the revision mcp-go would answer initialize
		// with, so the mock can stand in for a backend that supports only an
		// older revision. mcp-go otherwise echoes whatever the client asked for,
		// which no down-negotiating backend does. mcp-go builds the result, runs
		// this hook, then serialises it, so the overwrite here is what the
		// client sees.
		addRevisionHooks(hooks, s.protocolVersion)
	}

	options := []server.ServerOption{
		server.WithToolCapabilities(true),
		server.WithResourceCapabilities(false, len(s.resources) > 0),
		server.WithPromptCapabilities(len(s.prompts) > 0),
		server.WithHooks(hooks),
		server.WithToolHandlerMiddleware(answerToolFaults),
	}
	if s.events != nil {
		// Served by the Streamable HTTP handler in front of mcp-go.
		options = append(options, server.WithExtensions(map[string]any{api.MCPEventsExtension: map[string]any{}}))
	}
	mcpServer := server.NewMCPServer(fmt.Sprintf("mock-%s", s.name), "1.0.0", options...)

	// Initialize tool handlers and register tools
	s.toolHandlers = make(map[string]*ToolHandler, len(s.tools))
	for _, toolConfig := range s.tools {
		s.toolHandlers[toolConfig.Name] = NewToolHandler(toolConfig, s.templateEngine, s.debug)

		// Register the tool with the MCP server, propagating any input_schema
		// from the YAML config so downstream consumers (e.g. the aggregator's
		// family-grouping collision check) see the same schema operators
		// declared in pre_configuration.
		mcpServer.AddTool(toolWithSchema(toolConfig), s.createToolHandler(toolConfig.Name))
	}

	// Register static resources. Unlike tools these have no handler config --
	// a read returns the configured text verbatim.
	for _, resourceConfig := range s.resources {
		mimeType := resourceConfig.MIMEType
		if mimeType == "" {
			mimeType = "text/plain"
		}
		resource := mcp.NewResource(
			resourceConfig.URI,
			resourceConfig.Name,
			mcp.WithResourceDescription(resourceConfig.Description),
			mcp.WithMIMEType(mimeType),
		)
		uri, text := resourceConfig.URI, resourceConfig.Text
		mcpServer.AddResource(resource, func(_ context.Context, _ mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			return []mcp.ResourceContents{mcp.TextResourceContents{
				URI:      uri,
				MIMEType: mimeType,
				Text:     text,
			}}, nil
		})
	}

	// Register static prompts. As with resources these have no handler config --
	// a fetch returns the configured text verbatim.
	for _, promptConfig := range s.prompts {
		prompt := mcp.NewPrompt(
			promptConfig.Name,
			mcp.WithPromptDescription(promptConfig.Description),
		)
		description, text := promptConfig.Description, promptConfig.Text
		mcpServer.AddPrompt(prompt, func(_ context.Context, _ mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			return mcp.NewGetPromptResult(description, []mcp.PromptMessage{
				mcp.NewPromptMessage(mcp.RoleUser, mcp.NewTextContent(text)),
			}), nil
		})
	}

	return mcpServer
}

// mcp returns the mcp-go server currently serving: the fresh one after a
// redeploy.
func (s *Server) mcp() *server.MCPServer {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.mcpServer
}

// redeploy replaces the mcp-go server with a fresh one serving the tool set
// with change applied. The old instance and every session it knew are left
// behind, as a replaced process leaves its sessions behind; the new one has
// no session to notify, so a changed tool set announces itself to nobody.
func (s *Server) redeploy(change ToolSetChange) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tools = change.apply(s.tools)
	s.mcpServer = s.buildMCPServer()
}

// toolWithSchema builds an mcp.Tool from a ToolConfig, attaching the raw
// JSON-Schema declared in the YAML config when present. Without this, the
// mock server publishes tools with no input schema and downstream consumers
// (notably the aggregator's family-grouping logic) cannot see the schema
// operators wrote in the scenario fixture.
//
// mcp.NewToolWithRawSchema and mcp.NewTool produce mutually exclusive Tool
// shapes (the former is documented as incompatible with ToolOption); we
// pick one or the other based on whether a schema was declared.
func toolWithSchema(toolConfig ToolConfig) mcp.Tool {
	var tool mcp.Tool
	if len(toolConfig.InputSchema) > 0 {
		if raw, err := json.Marshal(toolConfig.InputSchema); err == nil {
			tool = mcp.NewToolWithRawSchema(toolConfig.Name, toolConfig.Description, raw)
		}
	}
	if tool.Name == "" {
		tool = mcp.NewTool(toolConfig.Name, mcp.WithDescription(toolConfig.Description))
	}
	// Annotations are set on the struct directly: ToolOptions are incompatible
	// with the raw-schema constructor, and this works for both shapes.
	toolConfig.Annotations.Apply(&tool)
	return tool
}

// createToolHandler creates an MCP tool handler function for the given tool name
func (s *Server) createToolHandler(toolName string) func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		s.mu.RLock()
		handler, exists := s.toolHandlers[toolName]
		s.mu.RUnlock()
		if !exists {
			return mcp.NewToolResultError(fmt.Sprintf("tool %s not found", toolName)), nil
		}

		// Convert MCP arguments to the format expected by our mock tool handler
		args := request.GetArguments()

		// Handle the tool call
		result, meta, err := handler.answer(args)
		if err != nil {
			return nil, err
		}

		// echo_handshake tools report the protocol version and client name
		// muster's outbound client declared: on the call itself from
		// 2026-07-28, at its initialize request before.
		if handler.config.EchoHandshake {
			s.mu.RLock()
			version, clientName := s.clientProtocolVersion, s.clientName
			s.mu.RUnlock()
			if info := server.RequestProtocolInfoFromContext(ctx); info != nil && info.Modern {
				version, clientName = info.ProtocolVersion, ""
				if info.ClientInfo != nil {
					clientName = info.ClientInfo.Name
				}
			}
			echo := map[string]interface{}{
				"response":                result,
				"client_protocol_version": version,
				"client_name":             clientName,
			}
			jsonBytes, mErr := json.Marshal(echo)
			if mErr != nil {
				return nil, fmt.Errorf("failed to marshal echo_handshake result for tool %s: %w", toolName, mErr)
			}
			return withMeta(mcp.NewToolResultText(string(jsonBytes)), meta), nil
		}

		return withMeta(resultText(result), meta), nil
	}
}

// hasTool reports whether the server serves a tool of that name.
func (s *Server) hasTool(name string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.toolHandlers[name]
	return ok
}

// setToolResponses replaces the responses of a served tool, in the tool set
// too, so a redeploy keeps them. Nobody is notified: the tool list is the
// same.
func (s *Server) setToolResponses(name string, responses []ToolResponse) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	handler, ok := s.toolHandlers[name]
	if !ok {
		return fmt.Errorf("mock server %s serves no tool %q", s.name, name)
	}
	handler.setResponses(responses)
	for i := range s.tools {
		if s.tools[i].Name == name {
			s.tools[i].Responses = responses
		}
	}
	return nil
}

// AddDynamicTool adds a tool to the running MCP server at runtime.
// The mcp-go library automatically sends a notifications/tools/list_changed
// notification to all connected clients.
func (s *Server) AddDynamicTool(toolConfig ToolConfig) {
	handler := NewToolHandler(toolConfig, s.templateEngine, s.debug)

	s.mu.Lock()
	s.toolHandlers[toolConfig.Name] = handler
	// Kept in the tool set too, so a redeploy serves the tool as it is.
	s.tools = ToolSetChange{Add: []ToolConfig{toolConfig}}.apply(s.tools)
	mcpServer := s.mcpServer
	s.mu.Unlock()

	mcpServer.AddTool(toolWithSchema(toolConfig), s.createToolHandler(toolConfig.Name))

	if s.debug {
		fmt.Fprintf(os.Stderr, "Dynamically added tool '%s' to mock server '%s'\n", toolConfig.Name, s.name)
	}
}

// RemoveDynamicTool removes a tool from the running MCP server at runtime.
// The mcp-go library automatically sends a notifications/tools/list_changed
// notification to all connected clients.
func (s *Server) RemoveDynamicTool(toolName string) {
	s.mu.Lock()
	delete(s.toolHandlers, toolName)
	s.tools = ToolSetChange{Remove: []string{toolName}}.apply(s.tools)
	mcpServer := s.mcpServer
	s.mu.Unlock()

	mcpServer.DeleteTools(toolName)

	if s.debug {
		fmt.Fprintf(os.Stderr, "Dynamically removed tool '%s' from mock server '%s'\n", toolName, s.name)
	}
}

// Start starts the mock MCP server using stdio transport
func (s *Server) Start(ctx context.Context) error {
	if s.debug {
		fmt.Fprintf(os.Stderr, "🚀 Starting mock MCP server '%s' on stdio transport\n", s.name)
	}

	// The MCP events extension is served by the Streamable HTTP handler
	// alone (http_server.go): a stdio mock cannot serve the event types it
	// would declare.
	if s.events != nil {
		return fmt.Errorf("mock MCP server '%s' declares events: they are served on type: streamable-http only", s.name)
	}

	// Use the proper MCP library to serve stdio
	// This handles all the protocol details correctly
	return server.ServeStdio(s.mcpServer)
}

// addRevisionHooks makes a mock server stand for a backend on the protocol
// revision version: its initialize answer carries version, and a revision
// before 2026-07-28 does not know server/discover, so a client falls back to
// initialize.
func addRevisionHooks(hooks *server.Hooks, version string) {
	hooks.AddAfterInitialize(func(_ context.Context, _ any, _ *mcp.InitializeRequest, result *mcp.InitializeResult) {
		result.ProtocolVersion = version
	})
	if mcp.IsModernProtocol(version) {
		return
	}
	hooks.AddOnRequestInitialization(func(_ context.Context, _ any, message any) error {
		if requestMethod(message) == string(mcp.MethodServerDiscover) {
			return fmt.Errorf("unknown method %s: this server speaks %s", mcp.MethodServerDiscover, version)
		}
		return nil
	})
}

// isHandshake reports whether a message, as the request hooks receive it,
// opens a connection: initialize, or server/discover from 2026-07-28.
func isHandshake(message any) bool {
	method := requestMethod(message)
	return method == string(mcp.MethodInitialize) || method == string(mcp.MethodServerDiscover)
}

// requestMethod returns the JSON-RPC method of a message as the request hooks
// receive it, or "".
func requestMethod(message any) string {
	raw, ok := message.(json.RawMessage)
	if !ok {
		return ""
	}
	var request struct {
		Method string `json:"method"`
	}
	if json.Unmarshal(raw, &request) != nil {
		return ""
	}
	return request.Method
}
