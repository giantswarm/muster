package mock

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sync"
	"time"

	"github.com/giantswarm/muster/v5/internal/template"

	"github.com/mark3labs/mcp-go/mcp"
)

// ToolHandler handles mock tool calls with configurable responses
type ToolHandler struct {
	config         ToolConfig
	templateEngine *template.Engine
	debug          bool
	rendezvous     *rendezvous // nil unless the tool declares one
	// mu guards config.Responses, which setResponses replaces while calls
	// are answered.
	mu sync.RWMutex
}

// NewToolHandler creates a new mock tool handler
func NewToolHandler(config ToolConfig, templateEngine *template.Engine, debug bool) *ToolHandler {
	h := &ToolHandler{
		config:         config,
		templateEngine: templateEngine,
		debug:          debug,
	}
	if config.Rendezvous > 0 {
		h.rendezvous = newRendezvous(config.Rendezvous)
	}
	return h
}

// HandleCall processes a tool call and returns the configured response
func (h *ToolHandler) HandleCall(args map[string]interface{}) (interface{}, error) {
	result, _, err := h.answer(args)
	return result, err
}

// setResponses replaces the tool's responses: the calls after it are
// answered from responses, and the tool list does not change.
func (h *ToolHandler) setResponses(responses []ToolResponse) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.config.Responses = responses
}

// responses returns the responses the tool answers from.
func (h *ToolHandler) responses() []ToolResponse {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.config.Responses
}

// answer processes a tool call and returns the configured response and the
// `_meta` that goes with it, nil when the response sets none.
func (h *ToolHandler) answer(args map[string]interface{}) (interface{}, map[string]interface{}, error) {
	if h.debug {
		fmt.Fprintf(os.Stderr, "🔧 Mock tool '%s' called with args: %v\n", h.config.Name, args)
	}

	if h.rendezvous != nil {
		defer h.rendezvous.enter()()
		timeout := rendezvousTimeout
		if d, err := time.ParseDuration(h.config.RendezvousTimeout); err == nil && d > 0 {
			timeout = d
		}
		if err := h.rendezvous.wait(timeout); err != nil {
			return nil, nil, err
		}
	}

	// Merge args with default values from input schema
	mergedArgs := h.mergeWithDefaults(args)

	if h.debug && len(mergedArgs) != len(args) {
		fmt.Fprintf(os.Stderr, "🔧 Mock tool '%s' merged with defaults: %v\n", h.config.Name, mergedArgs)
	}

	// Find the first matching response
	responses := h.responses()
	var selectedResponse *ToolResponse
	for _, response := range responses {
		if h.matchesCondition(response.Condition, mergedArgs) {
			selectedResponse = &response
			break
		}
	}

	// If no specific response matched, use the first one as fallback
	if selectedResponse == nil && len(responses) > 0 {
		selectedResponse = &responses[0]
	}

	if selectedResponse == nil {
		return nil, nil, fmt.Errorf("no response configured for tool %s", h.config.Name)
	}

	// Handle delay if specified
	if selectedResponse.Delay != "" {
		if duration, err := time.ParseDuration(selectedResponse.Delay); err == nil {
			if h.debug {
				fmt.Fprintf(os.Stderr, "⏳ Simulating delay of %s for tool '%s'\n", selectedResponse.Delay, h.config.Name)
			}
			time.Sleep(duration)
		}
	}

	// Handle error response
	if selectedResponse.Error != "" {
		errorMessage, err := h.templateEngine.Replace(selectedResponse.Error, mergedArgs)
		if err != nil {
			if h.debug {
				fmt.Fprintf(os.Stderr, "❌ Failed to render error message for tool '%s': %v\n", h.config.Name, err)
			}
			return nil, nil, fmt.Errorf("failed to render error message: %w", err)
		}
		errorStr, ok := errorMessage.(string)
		if !ok {
			errorStr = fmt.Sprintf("%v", errorMessage)
		}
		if h.debug {
			fmt.Fprintf(os.Stderr, "❌ Mock tool '%s' returning error: %s\n", h.config.Name, errorStr)
		}
		return nil, nil, fmt.Errorf("%s", errorStr)
	}

	// Render the response using the template engine with merged args
	renderedResponse, err := h.templateEngine.Replace(selectedResponse.Response, mergedArgs)
	if err != nil {
		if h.debug {
			fmt.Fprintf(os.Stderr, "❌ Failed to render response for tool '%s': %v\n", h.config.Name, err)
		}
		return nil, nil, fmt.Errorf("failed to render response: %w", err)
	}
	meta, err := h.renderMeta(selectedResponse.Meta, mergedArgs)
	if err != nil {
		return nil, nil, err
	}

	if obj, ok := renderedResponse.(map[string]interface{}); ok && h.rendezvous != nil {
		obj["max_in_flight"] = h.rendezvous.max()
	}

	if h.debug {
		fmt.Fprintf(os.Stderr, "✅ Mock tool '%s' returning response: %v\n", h.config.Name, renderedResponse)
	}

	return renderedResponse, meta, nil
}

// renderMeta renders a response's `_meta` with the call's arguments, as the
// response itself is rendered.
func (h *ToolHandler) renderMeta(meta, args map[string]interface{}) (map[string]interface{}, error) {
	if len(meta) == 0 {
		return nil, nil
	}
	rendered, err := h.templateEngine.Replace(meta, args)
	if err != nil {
		return nil, fmt.Errorf("failed to render meta of tool %s: %w", h.config.Name, err)
	}
	renderedMeta, ok := rendered.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("meta of tool %s rendered to %T, not an object", h.config.Name, rendered)
	}
	return renderedMeta, nil
}

// withMeta sets a response's `_meta` on the result that answers the call.
func withMeta(result *mcp.CallToolResult, meta map[string]interface{}) *mcp.CallToolResult {
	if result != nil && len(meta) > 0 {
		result.Meta = mcp.NewMetaFromMap(meta)
	}
	return result
}

// mergeWithDefaults merges provided args with default values from input schema
func (h *ToolHandler) mergeWithDefaults(args map[string]interface{}) map[string]interface{} {
	merged := make(map[string]interface{})

	// First, add default values from input schema
	if h.config.InputSchema != nil {
		if properties, ok := h.config.InputSchema["properties"].(map[string]interface{}); ok {
			for propName, propDef := range properties {
				if propDefMap, ok := propDef.(map[string]interface{}); ok {
					if defaultValue, hasDefault := propDefMap["default"]; hasDefault {
						merged[propName] = defaultValue
					}
				}
			}
		}
	}

	// Then, override with provided args
	for key, value := range args {
		merged[key] = value
	}

	return merged
}

// matchesCondition checks if the given args match the response condition
func (h *ToolHandler) matchesCondition(condition map[string]interface{}, args map[string]interface{}) bool {
	if len(condition) == 0 {
		return true // No condition means it matches everything
	}

	for key, expectedValue := range condition {
		actualValue, exists := args[key]
		if !exists || !h.valuesEqual(expectedValue, actualValue) {
			return false
		}
	}

	return true
}

// valuesEqual compares two values for equality, handling type conversions
func (h *ToolHandler) valuesEqual(expected, actual interface{}) bool {
	// Direct equality check first
	if reflect.DeepEqual(expected, actual) {
		return true
	}

	// Handle string comparisons
	expectedStr := fmt.Sprintf("%v", expected)
	actualStr := fmt.Sprintf("%v", actual)
	if expectedStr == actualStr { //nolint:staticcheck
		return true
	}

	return false
}

// createMCPTool creates an MCP tool definition from the tool configuration,
// with the input schema the configuration declares (toolWithSchema), like
// the plain mock server's.
func (h *ToolHandler) createMCPTool() mcp.Tool {
	return toolWithSchema(h.config)
}

// createMCPHandler creates an MCP tool handler function
func (h *ToolHandler) createMCPHandler() func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// Convert MCP arguments to the format expected by our mock tool handler
		args := request.GetArguments()

		// Handle the tool call
		result, meta, err := h.answer(args)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return withMeta(h.echoOrResult(ctx, result), meta), nil
	}
}

// echoOrResult is the result answering a call of the protected mock's tool
// with result: the echo of what the call carried for an echo_token or
// echo_headers tool, else result itself (resultText).
//
// echo_token tools return the bearer token they were called with and its
// decoded claims, so scenarios can assert a backend accepted a broker-minted
// token end-to-end; echo_headers tools return the named request headers the
// backend saw, so scenarios can assert a definition's spec.headers reach it
// on a session's connection, and the claims of those that carry a JWT (whose
// token a header held).
func (h *ToolHandler) echoOrResult(ctx context.Context, result interface{}) *mcp.CallToolResult {
	if !h.config.EchoToken && !h.config.EchoAuthorization && len(h.config.EchoHeaders) == 0 {
		return resultText(result)
	}
	echo := map[string]interface{}{"response": result}
	if h.config.EchoAuthorization {
		if received := receivedTokenFrom(ctx); received != nil {
			echo["authorization"] = received.Authorization
		}
	}
	if h.config.EchoToken {
		if tok := receivedTokenFrom(ctx); tok != nil {
			echo["received_token"] = tok.Raw
			if tok.Claims != nil {
				echo["claims"] = tok.Claims
			}
		}
	}
	if len(h.config.EchoHeaders) > 0 {
		received := map[string]string{}
		claims := map[string]*tokenClaims{}
		if headers := requestHeadersFrom(ctx); headers != nil {
			for _, name := range h.config.EchoHeaders {
				if value := headers.Get(name); value != "" {
					received[name] = value
					if c := unverifiedClaims(value); c != nil {
						claims[name] = c
					}
				}
			}
		}
		echo["received_headers"] = received
		if len(claims) > 0 {
			echo["received_header_claims"] = claims
		}
	}
	if jsonBytes, err := json.Marshal(echo); err == nil {
		return mcp.NewToolResultText(string(jsonBytes))
	}
	return resultText(result)
}

// resultText is the result answering a call with a mock tool's rendered
// response: an object or a list as its JSON, anything else as its text.
func resultText(result interface{}) *mcp.CallToolResult {
	switch result.(type) {
	case nil:
		return mcp.NewToolResultText("")
	case map[string]interface{}, []interface{}, map[interface{}]interface{}:
		if jsonBytes, err := json.Marshal(result); err == nil {
			return mcp.NewToolResultText(string(jsonBytes))
		}
	}
	return mcp.NewToolResultText(fmt.Sprintf("%v", result))
}

// GetName returns the tool name
func (h *ToolHandler) GetName() string {
	return h.config.Name
}

// GetDescription returns the tool description
func (h *ToolHandler) GetDescription() string {
	return h.config.Description
}
