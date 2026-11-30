package mock

import (
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
)

// ToolSetChange is what a redeployed backend offers differently from the
// process it replaces: the tools its new image adds (one of a name already
// served replaces it) and the names it no longer serves. The zero value is a
// redeploy that keeps the tool set.
type ToolSetChange struct {
	Add    []ToolConfig
	Remove []string
}

// apply returns tools with the change made: the removed names gone, every
// added tool present once.
func (c ToolSetChange) apply(tools []ToolConfig) []ToolConfig {
	gone := make(map[string]bool, len(c.Remove)+len(c.Add))
	for _, name := range c.Remove {
		gone[name] = true
	}
	for _, tool := range c.Add {
		gone[tool.Name] = true
	}
	out := make([]ToolConfig, 0, len(tools)+len(c.Add))
	for _, tool := range tools {
		if !gone[tool.Name] {
			out = append(out, tool)
		}
	}
	return append(out, c.Add...)
}

// Summary describes the change for a message: "tools kept", or the added
// and removed names as "tools changed: +report -probe".
func (c ToolSetChange) Summary() string {
	if len(c.Add) == 0 && len(c.Remove) == 0 {
		return "tools kept"
	}
	parts := make([]string, 0, len(c.Add)+len(c.Remove))
	for _, tool := range c.Add {
		parts = append(parts, "+"+tool.Name)
	}
	for _, name := range c.Remove {
		parts = append(parts, "-"+name)
	}
	return "tools changed: " + strings.Join(parts, " ")
}

// ToolConfig defines configuration for a mock tool
type ToolConfig struct {
	// Name is the unique identifier for the tool
	Name string `yaml:"name"`
	// Description describes what the tool does
	Description string `yaml:"description"`
	// InputSchema defines the expected input schema (JSON Schema)
	InputSchema map[string]interface{} `yaml:"input_schema"`
	// Responses defines possible responses for this tool
	Responses []ToolResponse `yaml:"responses"`
	// EchoToken makes the tool return the bearer token it was invoked with and
	// its decoded claims (sub, act, groups, aud, iss). Used to assert that a
	// downstream backend accepts a broker-minted token end-to-end.
	EchoToken bool `yaml:"echo_token,omitempty"`
	// EchoAuthorization reports the verified identity without the bearer token.
	EchoAuthorization bool `yaml:"echo_authorization,omitempty"`
	// EchoHandshake makes the tool return the protocolVersion and client name
	// the connecting MCP client sent in its initialize request, alongside the
	// configured response. Used to assert the protocol revision muster's
	// outbound client negotiates with a downstream server.
	EchoHandshake bool `yaml:"echo_handshake,omitempty"`

	// EchoHeaders names request headers the tool reports back, as
	// `received_headers` next to its response: what the backend saw on the
	// HTTP request that carried the call, so a scenario can assert the
	// definition's spec.headers reach it on a session's connection. A header
	// that carries a JWT is also reported decoded, as
	// `received_header_claims.<name>` (sub, iss, aud; signature unchecked).
	EchoHeaders []string `yaml:"echo_headers,omitempty"`
	// Rendezvous makes every call of the tool wait until this many calls are
	// in flight at once, and adds max_in_flight -- the most calls of the tool
	// seen in flight at once -- to an object response. A call that finds no
	// partners fails, so a scenario proves calls run concurrently and bounds
	// how many do.
	Rendezvous int `yaml:"rendezvous,omitempty"`
	// RendezvousTimeout is how long a call waits for its partners, e.g.
	// "3s" (default 20s). A short one lets a scenario expect the rendezvous
	// to fail: one more partner than a loop's parallelism never arrives
	// while the bound holds.
	RendezvousTimeout string `yaml:"rendezvous_timeout,omitempty"`
	// Annotations are the MCP tool annotations the mock declares, so scenarios
	// can exercise what muster does with a downstream server's read-only /
	// destructive hints (annotation forwarding, the read-only toolset preset).
	Annotations *ToolAnnotationsConfig `yaml:"annotations,omitempty"`
}

// ToolAnnotationsConfig mirrors mcp.ToolAnnotation with the hints a mock tool
// may declare. A hint that is not set is not sent, like a real server.
type ToolAnnotationsConfig struct {
	ReadOnlyHint    *bool `yaml:"read_only_hint,omitempty"`
	DestructiveHint *bool `yaml:"destructive_hint,omitempty"`
	IdempotentHint  *bool `yaml:"idempotent_hint,omitempty"`
	OpenWorldHint   *bool `yaml:"open_world_hint,omitempty"`
}

// Apply sets the configured hints on tool.
func (a *ToolAnnotationsConfig) Apply(tool *mcp.Tool) {
	if a == nil {
		return
	}
	tool.Annotations.ReadOnlyHint = a.ReadOnlyHint
	tool.Annotations.DestructiveHint = a.DestructiveHint
	tool.Annotations.IdempotentHint = a.IdempotentHint
	tool.Annotations.OpenWorldHint = a.OpenWorldHint
}

// ResourceConfig defines a static MCP resource served by the mock server.
//
// Resources exist in the mock so scenarios can exercise the aggregator's
// resource paths -- notably that a URI carrying a scheme is exposed unprefixed,
// which lets two servers advertise the same URI.
type ResourceConfig struct {
	// URI is the resource identifier, e.g. "board://schema"
	URI string `yaml:"uri"`
	// Name is the human-readable resource name
	Name string `yaml:"name"`
	// Description describes what the resource holds
	Description string `yaml:"description"`
	// MIMEType of the resource contents, defaulting to text/plain
	MIMEType string `yaml:"mime_type"`
	// Text is the resource body returned on read
	Text string `yaml:"text"`
}

// PromptConfig defines a static MCP prompt served by the mock server.
//
// Prompts exist in the mock so scenarios can exercise the aggregator's prompt
// paths -- notably that an exposed prompt name carries the server's configured
// tool prefix rather than its name, so attribution cannot be derived from the
// name alone.
type PromptConfig struct {
	// Name is the prompt name as the backend server exposes it
	Name string `yaml:"name"`
	// Description describes what the prompt does
	Description string `yaml:"description"`
	// Text is the message body returned when the prompt is fetched
	Text string `yaml:"text"`
}

// ToolResponse defines a conditional response for a mock tool
type ToolResponse struct {
	// Condition defines arg matching for this response (optional)
	// If empty, this response is used as a fallback
	Condition map[string]interface{} `yaml:"condition,omitempty"`
	// Response is the response data to return
	Response interface{} `yaml:"response,omitempty"`
	// Error is the error message to return instead of response
	Error string `yaml:"error,omitempty"`
	// Delay simulates response latency (e.g., "2s", "500ms")
	Delay string `yaml:"delay,omitempty"`
	// Meta is returned as the result's `_meta` (e.g. {nextPollMs: 60000}), so
	// a scenario scripts what a backend tells its caller next to the answer
	// itself, such as when to ask again. Rendered with the call's arguments,
	// like Response.
	Meta map[string]interface{} `yaml:"meta,omitempty"`
}

// TestScenario is needed for loadServerConfig function - importing from parent would cause circular dependency
// This is a minimal copy of the required fields
type TestScenario struct {
	PreConfiguration *PreConfiguration `yaml:"pre_configuration,omitempty"`
}

// PreConfiguration is a minimal copy needed for the mock server
type PreConfiguration struct {
	MCPServers []MCPServerConfig `yaml:"mcp_servers,omitempty"`
}

// MCPServerConfig is a minimal copy needed for the mock server
type MCPServerConfig struct {
	Name   string                 `yaml:"name"`
	Config map[string]interface{} `yaml:"config"`
}
