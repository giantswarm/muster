package api

import (
	"context"
	"time"
)

// ArgDefinition defines validation rules and metadata for a single tool/workflow argument.
// It specifies the expected type, whether the argument is required, an optional default
// value, and a human-readable description used for documentation and schema generation.
type ArgDefinition struct {
	// Type specifies the expected data type for this arg.
	// Valid types are "string", "integer", "boolean", and "number".
	Type string `yaml:"type" json:"type"`

	// Required indicates whether this arg must be provided by the caller.
	Required bool `yaml:"required" json:"required"`

	// Default provides a default value to use if the arg is not provided.
	// The default value must match the specified Type.
	Default any `yaml:"default,omitempty" json:"default,omitempty"`

	// Description provides human-readable documentation for this arg.
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
}

// ToolUpdateEvent represents a tool availability change event in the MCP ecosystem.
// These events are published when MCP servers are registered/deregistered or when
// their available tools change, allowing components to react to tool availability changes.
//
// Events are delivered asynchronously through the tool update subscription system,
// enabling real-time reactivity to changes in the tool landscape.
//
// Example event types:
//   - "server_registered": A new MCP server has been registered
//   - "server_deregistered": An MCP server has been removed
//   - "tools_updated": Tools available from a server have changed
type ToolUpdateEvent struct {
	// Type specifies the kind of tool update event.
	// Valid values: "server_registered", "server_deregistered", "tools_updated"
	Type string `json:"type"`

	// ServerName identifies the MCP server that triggered this event
	ServerName string `json:"server_name"`

	// Tools contains the list of tool names affected by this event.
	// For "server_registered": all tools provided by the server
	// For "server_deregistered": all tools that were removed
	// For "tools_updated": the current complete tool list
	Tools []string `json:"tools"`

	// Timestamp records when this event occurred
	Timestamp time.Time `json:"timestamp"`

	// Error contains error information if the event represents a failure condition.
	// Only populated for error events, empty for successful operations.
	Error string `json:"error,omitempty"`
}

// CallToolResult represents the result of a tool execution or capability call.
// This standardized result format is used across all tool calling interfaces
// to provide consistent response handling throughout the muster system.
//
// The result can represent either successful execution (IsError=false) or
// failure conditions (IsError=true), with Content containing the appropriate
// response data or error information.
type CallToolResult struct {
	// Content contains the actual result data from the tool execution.
	// Can be strings, objects, or any other JSON-serializable data.
	//
	// For successful executions: contains the tool's output data
	// For errors: contains error messages and diagnostic information
	Content []any `json:"content"`

	// IsError indicates whether the tool execution resulted in an error.
	// true: The execution failed and Content contains error information
	// false: The execution succeeded and Content contains the result data
	IsError bool `json:"isError,omitempty"`

	// StructuredContent optionally carries a machine-readable representation
	// of the result, mapped to the MCP structuredContent field. It is always
	// returned alongside Content, never instead of it, so text-only consumers
	// keep working.
	StructuredContent any `json:"structuredContent,omitempty"`

	// Meta optionally carries entries for the MCP result's _meta field.
	Meta map[string]any `json:"_meta,omitempty"`
}

// ToolMetadata describes a tool that can be exposed through the MCP protocol.
// This metadata is used for tool discovery, documentation generation, and
// argument validation during tool execution.
//
// Tools are the primary mechanism for exposing functionality through muster,
// allowing workflows, capabilities, and other components to be discoverable
// and executable through the standard MCP protocol.
type ToolMetadata struct {
	// Name is the unique identifier for the tool (e.g., "workflow_list", "auth_login")
	// Must be unique within the scope of the tool provider
	Name string

	// Description provides human-readable documentation about what the tool does
	// and how to use it effectively
	Description string

	// Args defines the input arguments accepted by this tool,
	// including validation rules and documentation
	Args []ArgMetadata

	// Labels carries free-form facets used by the discovery tier (filter_tools)
	// to scope a lookup to a labelled subset of tools. For workflow execution
	// tools these are propagated from the Workflow CRD's metadata.labels. They
	// are not part of the MCP tool schema and do not appear in list_tools /
	// describe_tool output.
	Labels map[string]string

	// Annotations are the MCP tool annotations (readOnlyHint, destructiveHint,
	// idempotentHint, openWorldHint) the provider declares for the tool. They
	// are forwarded verbatim on the exposed tool, so the meta-tools report
	// them like a downstream server's and the built-in read-only toolset
	// preset selects the read-only tools. Nil declares none.
	Annotations *ToolAnnotations

	// StepTools lists, for a workflow execution tool, the tools its steps
	// call (step tools, condition tools, nested workflow_<name> tools). The
	// aggregator derives the workflow's readOnlyHint from the hints of these
	// tools in the caller's catalogue, so a listing needs no further lookup
	// of the workflow definition. Empty for every other tool.
	StepTools []string
}

// ToolAnnotations are the MCP tool annotations a tool provider declares for
// one of its tools. A nil hint is not sent, like a server that did not set
// it; the constructors below set every hint so a core tool's classification
// is always explicit.
type ToolAnnotations struct {
	// ReadOnlyHint is true when the tool changes nothing: it lists, gets,
	// validates or probes.
	ReadOnlyHint *bool
	// DestructiveHint is true when a write may change or remove what exists
	// (update, delete, stop); false for purely additive writes (create).
	DestructiveHint *bool
	// IdempotentHint is true when repeating the call with the same arguments
	// has no further effect.
	IdempotentHint *bool
	// OpenWorldHint is true when the tool reaches beyond muster and its
	// cluster (an authorization server, a remote MCP server URL).
	OpenWorldHint *bool
}

// ReadOnlyAnnotations declares a tool that reads without changing anything:
// readOnlyHint true, destructiveHint false, idempotentHint true,
// openWorldHint false.
func ReadOnlyAnnotations() *ToolAnnotations {
	return &ToolAnnotations{
		ReadOnlyHint:    boolPtr(true),
		DestructiveHint: boolPtr(false),
		IdempotentHint:  boolPtr(true),
		OpenWorldHint:   boolPtr(false),
	}
}

// WriteAnnotations declares a tool that changes muster's state: readOnlyHint
// false, destructiveHint and idempotentHint as given, openWorldHint false.
func WriteAnnotations(destructive, idempotent bool) *ToolAnnotations {
	return &ToolAnnotations{
		ReadOnlyHint:    boolPtr(false),
		DestructiveHint: boolPtr(destructive),
		IdempotentHint:  boolPtr(idempotent),
		OpenWorldHint:   boolPtr(false),
	}
}

// OpenWorld returns a copy of the annotations with openWorldHint set.
func (a *ToolAnnotations) OpenWorld(open bool) *ToolAnnotations {
	if a == nil {
		return &ToolAnnotations{OpenWorldHint: boolPtr(open)}
	}
	c := *a
	c.OpenWorldHint = boolPtr(open)
	return &c
}

func boolPtr(b bool) *bool { return &b }

// ArgType is the JSON-Schema-style type of an ArgMetadata. The valid set is
// closed; using any other value is a programmer error.
type ArgType string

const (
	ArgTypeString  ArgType = "string"
	ArgTypeInteger ArgType = "integer"
	ArgTypeNumber  ArgType = "number"
	ArgTypeBoolean ArgType = "boolean"
	ArgTypeObject  ArgType = "object"
	ArgTypeArray   ArgType = "array"
)

// ArgMetadata describes a single argument for a tool.
// This is used for validation, documentation, and UI generation
// for tool arguments in various interfaces.
//
// Argument metadata enables automatic validation of tool calls
// and helps generate helpful error messages when arguments are invalid.
type ArgMetadata struct {
	// Name is the argument identifier used in tool calls
	Name string

	// Type specifies the expected argument type for validation.
	Type ArgType

	// Required indicates whether this argument must be provided in tool calls
	Required bool

	// Description provides human-readable documentation for this argument,
	// explaining its purpose and expected format
	Description string

	// Default specifies the default value used when the argument is not provided.
	// Only used when Required is false. Must match the specified Type.
	Default any

	// Schema provides detailed JSON Schema definition for complex types.
	// When specified, this takes precedence over the basic Type field for
	// generating detailed MCP schemas. This is particularly useful for:
	// - Object types that need property definitions and validation rules
	// - Array types that need item type specifications
	// - Advanced validation constraints (patterns, ranges, etc.)
	//
	// For simple types (string, number, boolean), this field can be omitted
	// and the basic Type field will be used.
	Schema map[string]any `json:"schema,omitempty"`

	// Sensitive marks a write-only argument, such as a secret the tool
	// stores: its schema says writeOnly, and a workflow execution record
	// never holds an input passed into it (SensitiveToolArgs).
	Sensitive bool
}

// ToolRefuser is a ToolProvider that refuses some of its tools whoever calls
// them and with any arguments, so the aggregator refuses such a call before it
// asks anybody to approve it.
type ToolRefuser interface {
	// RefusedTool returns the answer to a call of toolName (as the provider
	// names it, without the core_ prefix) when the tool is refused, nil when
	// it is served.
	RefusedTool(toolName string) *CallToolResult
}

// ToolProvider interface defines the contract for components that can provide tools
// to the MCP ecosystem. This interface is implemented by workflow and other
// tool-providing packages.
//
// Components implementing this interface can expose their functionality as MCP tools
// that can be discovered and executed through the aggregator, making them available
// to external clients and internal orchestration.
//
// All tool providers must implement both tool discovery (GetTools) and execution
// (ExecuteTool) to participate in the tool ecosystem.
type ToolProvider interface {
	// GetTools returns metadata for all tools this provider offers.
	// This is used for tool discovery and documentation generation.
	//
	// The returned metadata should be stable and consistent across calls,
	// as it's used for caching and tool registration purposes.
	//
	// Returns:
	//   - []ToolMetadata: List of all tools provided by this component
	//
	// Example:
	//
	//	func (p *MyProvider) GetTools() []ToolMetadata {
	//	    return []ToolMetadata{
	//	        {
	//	            Name:        "my_operation",
	//	            Description: "Performs my custom operation",
	//	            Args: []ArgMetadata{
	//	                {
	//	                    Name:        "input",
	//	                    Type:        "string",
	//	                    Required:    true,
	//	                    Description: "Input data for processing",
	//	                },
	//	            },
	//	        },
	//	    }
	//	}
	GetTools() []ToolMetadata

	// ExecuteTool executes a specific tool by name with the provided arguments.
	// This is the main entry point for tool execution and must handle
	// arg validation, execution logic, and result formatting.
	//
	// Args:
	//   - ctx: Context for the operation, including cancellation and timeout
	//   - toolName: The name of the tool to execute (must match a tool from GetTools)
	//   - args: Arguments for the tool execution, should be validated against tool metadata
	//
	// Returns:
	//   - *CallToolResult: The result of the tool execution
	//   - error: Error if the tool doesn't exist or execution fails
	//
	// Example:
	//
	//	func (p *MyProvider) ExecuteTool(ctx context.Context, toolName string, args map[string]any) (*CallToolResult, error) {
	//	    switch toolName {
	//	    case "my_operation":
	//	        input, ok := args["input"].(string)
	//	        if !ok {
	//	            return &CallToolResult{
	//	                Content: []any{"input arg must be a string"},
	//	                IsError: true,
	//	            }, nil
	//	        }
	//	        // Perform operation
	//	        result := processInput(input)
	//	        return &CallToolResult{
	//	            Content: []any{result},
	//	            IsError: false,
	//	        }, nil
	//	    default:
	//	        return nil, fmt.Errorf("unknown tool: %s", toolName)
	//	    }
	//	}
	ExecuteTool(ctx context.Context, toolName string, args map[string]any) (*CallToolResult, error)
}

// ToolUpdateSubscriber interface defines the contract for components that want to
// receive notifications about tool availability changes.
//
// Components implementing this interface can react to changes in the tool landscape,
// such as updating their own availability status, refreshing cached tool lists,
// or triggering recalculation of dependent functionality.
//
// Subscribers are called asynchronously and should implement non-blocking operations
// to prevent affecting the overall system performance.
type ToolUpdateSubscriber interface {
	// OnToolsUpdated is called when tool availability changes in the system.
	// Implementations should be non-blocking as this is called from goroutines.
	//
	// This method will be called for various tool availability events:
	// - MCP server registration/deregistration
	// - Changes in available tools from existing servers
	// - Tool configuration updates
	//
	// Args:
	//   - event: ToolUpdateEvent containing details about what changed
	//
	// Note: This method is called asynchronously and should not block.
	// Panics in this method are recovered and logged as errors.
	//
	// Example:
	//
	//	func (s *MySubscriber) OnToolsUpdated(event api.ToolUpdateEvent) {
	//	    switch event.Type {
	//	    case "server_registered":
	//	        log.Printf("New server %s registered with %d tools",
	//	            event.ServerName, len(event.Tools))
	//	        s.refreshCapabilities()
	//	    case "server_deregistered":
	//	        log.Printf("Server %s deregistered", event.ServerName)
	//	        s.markToolsUnavailable(event.Tools)
	//	    case "tools_updated":
	//	        log.Printf("Tools updated for server %s", event.ServerName)
	//	        s.updateToolCache(event.ServerName, event.Tools)
	//	    }
	//	}
	OnToolsUpdated(event ToolUpdateEvent)
}

// HealthStatus represents the health status of a service, capability, or other component.
// This standardized status is used across all muster components for consistent health reporting.
//
// Health status provides a unified way to represent component operational state,
// enabling consistent monitoring and alerting across the entire system.
type HealthStatus string

const (
	// HealthUnknown indicates the health status cannot be determined.
	// This is the default state when no health check has been performed.
	HealthUnknown HealthStatus = "unknown"

	// HealthHealthy indicates the component is operating normally.
	// All health checks are passing and the component is fully functional.
	HealthHealthy HealthStatus = "healthy"

	// HealthDegraded indicates the component has some issues but is still functional.
	// Some non-critical features may be impaired but core functionality works.
	HealthDegraded HealthStatus = "degraded"

	// HealthUnhealthy indicates the component has significant issues.
	// Core functionality may be impaired and manual intervention may be required.
	HealthUnhealthy HealthStatus = "unhealthy"

	// HealthChecking indicates a health check is currently in progress.
	// This is a transient state during health check execution.
	HealthChecking HealthStatus = "checking"
)

// SchemaProperty defines a single property in a JSON schema.
// This is used for input validation and documentation in workflows and capabilities,
// providing structured arg definition and validation rules.
//
// Schema properties enable automatic validation of inputs and help generate
// helpful error messages and documentation for users.
type SchemaProperty struct {
	// Type specifies the JSON schema type for validation.
	// Valid values: "string", "number", "boolean", "object", "array"
	Type string `yaml:"type" json:"type"`

	// Description provides human-readable documentation for this property,
	// explaining its purpose and expected format
	Description string `yaml:"description" json:"description"`

	// Default specifies the default value used when the property is not provided.
	// Must be compatible with the specified Type.
	Default any `yaml:"default,omitempty" json:"default,omitempty"`
}

// WorkflowExecutionStatus represents the status of a workflow execution
type WorkflowExecutionStatus string

const (
	// WorkflowExecutionInProgress indicates the execution is currently running
	WorkflowExecutionInProgress WorkflowExecutionStatus = "inprogress"

	// WorkflowExecutionCompleted indicates the execution finished successfully
	WorkflowExecutionCompleted WorkflowExecutionStatus = "completed"

	// WorkflowExecutionFailed indicates the execution failed with an error
	WorkflowExecutionFailed WorkflowExecutionStatus = "failed"
)

// WorkflowExecution represents a complete workflow execution record.
// This provides comprehensive information about a workflow execution including
// timing, results, errors, and detailed step-by-step execution information.
//
// Workflow executions are automatically tracked when workflows are executed
// via the workflow_<name> tools, enabling debugging, auditing, and monitoring.
type WorkflowExecution struct {
	// ExecutionID is the unique identifier for this execution (UUID v4)
	ExecutionID string `json:"execution_id"`

	// WorkflowName is the name of the workflow that was executed
	WorkflowName string `json:"workflow_name"`

	// Status indicates the current state of the execution
	Status WorkflowExecutionStatus `json:"status"`

	// StartedAt is the timestamp when the execution began
	StartedAt time.Time `json:"started_at"`

	// CompletedAt is the timestamp when the execution finished (nil if still running)
	CompletedAt *time.Time `json:"completed_at,omitempty"`

	// DurationMs is the total execution duration in milliseconds
	DurationMs int64 `json:"duration_ms"`

	// Input contains the original arguments passed to the workflow
	Input map[string]any `json:"input"`

	// Result contains the final result of the workflow execution (nil if failed or in progress)
	Result any `json:"result,omitempty"`

	// Error contains error information if the execution failed (nil if successful)
	Error *string `json:"error,omitempty"`

	// Steps contains detailed information about each step execution
	Steps []WorkflowExecutionStep `json:"steps"`

	// Truncated indicates that oversized payloads (the workflow/step Input
	// and/or Result fields) were bounded before the record was persisted, so the
	// stored record stays well within the backend's per-object size limit (e.g.
	// etcd in Kubernetes mode). When true, the omitted payloads were replaced
	// with a marker.
	Truncated bool `json:"truncated,omitempty"`
}

// WorkflowExecutionStep represents a single step execution within a workflow.
// This provides detailed information about individual step execution including
// timing, arguments, results, and any errors that occurred.
//
// Step execution information enables granular debugging and understanding
// of workflow execution flow and data transformation.
type WorkflowExecutionStep struct {
	// StepID is the unique identifier for this step within the workflow
	StepID string `json:"step_id"`

	// Tool is the name of the tool that was executed for this step
	Tool string `json:"tool"`

	// Status indicates the current state of the step execution
	Status WorkflowExecutionStatus `json:"status"`

	// StartedAt is the timestamp when the step execution began
	StartedAt time.Time `json:"started_at"`

	// CompletedAt is the timestamp when the step execution finished (nil if still running)
	CompletedAt *time.Time `json:"completed_at,omitempty"`

	// DurationMs is the step execution duration in milliseconds
	DurationMs int64 `json:"duration_ms"`

	// Input contains the resolved arguments passed to the tool for this step
	Input map[string]any `json:"input"`

	// Result contains the result returned by the tool execution (nil if failed or in progress)
	Result any `json:"result,omitempty"`

	// Error contains error information if the step failed (nil if successful)
	Error *string `json:"error,omitempty"`

	// StoredAs is the variable name where the step result was stored (from workflow definition)
	StoredAs string `json:"stored_as,omitempty"`
}

// ListWorkflowExecutionsRequest represents a request to list workflow executions
// with optional filtering and pagination args.
//
// This request structure enables efficient querying of execution history
// with support for filtering by workflow name and status, plus pagination
// for handling large execution datasets.
type ListWorkflowExecutionsRequest struct {
	// WorkflowName filters executions to only those from the specified workflow (optional)
	WorkflowName string `json:"workflow_name,omitempty"`

	// Status filters executions to only those with the specified status (optional)
	Status WorkflowExecutionStatus `json:"status,omitempty"`

	// Limit is the maximum number of executions to return (default: 50, max: 1000)
	Limit int `json:"limit,omitempty"`

	// Offset is the number of executions to skip for pagination (default: 0)
	Offset int `json:"offset,omitempty"`
}

// ListWorkflowExecutionsResponse represents the response from listing workflow executions.
// This provides paginated execution results with metadata for navigation.
//
// The response includes both the execution data and pagination metadata
// to enable efficient client-side handling of large execution datasets.
type ListWorkflowExecutionsResponse struct {
	// Executions contains the list of execution records (summary information only)
	Executions []WorkflowExecutionSummary `json:"executions"`

	// Total is the total number of executions matching the filter criteria
	Total int `json:"total"`

	// Limit is the maximum number of executions returned in this response
	Limit int `json:"limit"`

	// Offset is the number of executions skipped in this response
	Offset int `json:"offset"`

	// HasMore indicates whether there are more executions available
	HasMore bool `json:"has_more"`
}

// WorkflowExecutionSummary represents a summary of a workflow execution
// for use in list responses. This contains essential information without
// the detailed step execution data to optimize performance.
//
// Summary information is sufficient for most listing and overview use cases,
// with detailed information available via GetWorkflowExecution.
type WorkflowExecutionSummary struct {
	// ExecutionID is the unique identifier for this execution
	ExecutionID string `json:"execution_id"`

	// WorkflowName is the name of the workflow that was executed
	WorkflowName string `json:"workflow_name"`

	// Status indicates the current state of the execution
	Status WorkflowExecutionStatus `json:"status"`

	// StartedAt is the timestamp when the execution began
	StartedAt time.Time `json:"started_at"`

	// CompletedAt is the timestamp when the execution finished (nil if still running)
	CompletedAt *time.Time `json:"completed_at,omitempty"`

	// DurationMs is the total execution duration in milliseconds
	DurationMs int64 `json:"duration_ms"`

	// StepCount is the total number of steps in the workflow
	StepCount int `json:"step_count"`

	// Error contains error information if the execution failed (nil if successful)
	Error *string `json:"error,omitempty"`
}

// GetWorkflowExecutionRequest represents a request to get detailed information
// about a specific workflow execution.
//
// This request structure enables flexible querying of execution details
// with options to include/exclude step information and retrieve specific step results.
type GetWorkflowExecutionRequest struct {
	// ExecutionID is the unique identifier of the execution to retrieve
	ExecutionID string `json:"execution_id"`

	// IncludeSteps controls whether detailed step information is included (default: true)
	IncludeSteps bool `json:"include_steps,omitempty"`

	// StepID specifies a specific step to retrieve (optional, returns only that step)
	StepID string `json:"step_id,omitempty"`
}

// AuthChallengeParams carries the per-flow values an authentication challenge
// is built from. The fields are grouped in a struct because they are all
// strings: a transposed pair, such as resource and scope, would fail only at
// the authorization server.
type AuthChallengeParams struct {
	// SessionID links the OAuth flow to the caller's login session.
	SessionID string

	// UserID is the authenticated user's identity (sub claim).
	UserID string

	// ServerName is the MCP server that requires authentication.
	ServerName string

	// Issuer is the authorization server the flow runs against.
	Issuer string

	// Resource is the canonical URI of the MCP server the token is for. It
	// goes on the authorization request and on the token request (RFC 8707).
	Resource string

	// Scope is the space-separated scope list to request.
	Scope string

	// ResetClientRegistration discards muster's stored RFC 7591 client
	// registration with the issuer before the flow starts, forcing a fresh
	// registration. For authorization servers that refuse muster's stored
	// client_id in a way the automatic checks cannot see.
	ResetClientRegistration bool
}

// AuthChallenge represents an authentication challenge returned when
// a remote MCP server requires OAuth authentication.
type AuthChallenge struct {
	// Status indicates this is an auth required response.
	Status string `json:"status"` // "auth_required"

	// AuthURL is the OAuth authorization URL the user should visit.
	AuthURL string `json:"auth_url"`

	// ServerName is the name of the MCP server requiring authentication.
	ServerName string `json:"server_name,omitempty"`

	// Message is a human-readable description of why auth is needed.
	Message string `json:"message,omitempty"`

	// ClientIDMethod reports how muster identifies itself to the
	// authorization server for this flow: "cimd" (AS advertises CIMD
	// support), "dcr" (RFC 7591 registered credentials), "cimd-fallback"
	// (neither advertised — the AS may reject the sign-in), or "dcr-failed"
	// (the AS rejected muster's registration; the CIMD URL is sent anyway).
	ClientIDMethod string `json:"client_id_method,omitempty"`
}

// OAuthToken represents an OAuth access token for use by handlers.
type OAuthToken struct {
	// AccessToken is the bearer token used for authorization.
	AccessToken string `json:"access_token"`

	// TokenType is typically "Bearer".
	TokenType string `json:"token_type"`

	// RefreshToken is used to obtain new access tokens.
	// Required by mcp-go's transport layer for automatic token refresh.
	RefreshToken string `json:"refresh_token,omitempty"`

	// ExpiresAt is the calculated expiration timestamp.
	// Required by mcp-go's transport layer to decide when to refresh.
	ExpiresAt time.Time `json:"expires_at,omitempty"`

	// Scope is the granted scope(s).
	Scope string `json:"scope,omitempty"`

	// IDToken is the OIDC ID token (if available).
	// Used for SSO token forwarding to downstream MCP servers.
	IDToken string `json:"id_token,omitempty"`

	// Issuer is the token issuer (Identity Provider URL).
	// Used for SSO detection and token forwarding.
	Issuer string `json:"issuer,omitempty"`

	// Resource is the RFC 8707 resource the grant was requested for (the
	// MCP server it is bound to); empty when none was recorded.
	Resource string `json:"resource,omitempty"`

	// ClientID is the OAuth client the grant was issued to; empty when
	// unknown. A refresh token is bound to that client
	// (RFC 6749 §10.4).
	ClientID string `json:"client_id,omitempty"`
}

// AuthInfo contains OAuth authentication information extracted from
// a 401 response during MCP server initialization.
type AuthInfo struct {
	// Issuer is the OAuth issuer URL (from WWW-Authenticate realm)
	Issuer string `json:"issuer,omitempty"`

	// Scope is the OAuth scope required by the server
	Scope string `json:"scope,omitempty"`

	// ResourceMetadataURL is the URL to fetch OAuth metadata (MCP-specific)
	ResourceMetadataURL string `json:"resource_metadata_url,omitempty"`

	// Resource is the canonical URI the server declares for itself in its
	// RFC 9728 metadata. It is the RFC 8707 `resource` value muster sends on
	// authorization and token requests for this server.
	Resource string `json:"resource,omitempty"`
}

// ReconcileManagerHandler provides access to reconciliation status and control.
// This handler enables monitoring and manual triggering of reconciliation operations
// for resources managed by the reconciliation system.
//
// The reconciliation system ensures that resource definitions (CRDs or YAML files)
// are automatically synchronized with running services.
type ReconcileManagerHandler interface {
	// IsRunning returns whether the reconciliation manager is active.
	IsRunning() bool

	// GetQueueLength returns the current number of items in the reconciliation queue.
	GetQueueLength() int

	// GetStatus returns the reconciliation status for a specific resource.
	GetStatus(resourceType, name, namespace string) (*ReconcileStatusInfo, bool)

	// GetAllStatuses returns all reconciliation statuses.
	GetAllStatuses() []ReconcileStatusInfo

	// GetWatchMode returns the current watch mode (kubernetes/filesystem).
	GetWatchMode() string

	// GetEnabledResourceTypes returns the list of resource types with reconciliation enabled.
	GetEnabledResourceTypes() []string
}

// ReconcileStatusInfo represents the reconciliation status for a resource.
// This is exposed via the API for observability.
type ReconcileStatusInfo struct {
	// ResourceType is the type of the resource (MCPServer, Workflow).
	ResourceType string `json:"resource_type"`

	// Name is the name of the resource.
	Name string `json:"name"`

	// Namespace is the Kubernetes namespace (empty for filesystem mode).
	Namespace string `json:"namespace,omitempty"`

	// LastReconcileTime is when the resource was last successfully reconciled.
	LastReconcileTime *string `json:"last_reconcile_time,omitempty"`

	// LastError is the most recent error, if any.
	LastError string `json:"last_error,omitempty"`

	// RetryCount is the number of retry attempts.
	RetryCount int `json:"retry_count"`

	// State describes the current reconciliation state (Pending, Reconciling, Synced, Error, Failed).
	State string `json:"state"`
}

// ReconcileOverview provides a summary of the reconciliation system status.
type ReconcileOverview struct {
	// Running indicates whether the reconciliation system is active.
	Running bool `json:"running"`

	// WatchMode is the current mode (kubernetes or filesystem).
	WatchMode string `json:"watch_mode"`

	// QueueLength is the current number of items awaiting reconciliation.
	QueueLength int `json:"queue_length"`

	// EnabledResourceTypes lists the resource types being watched.
	EnabledResourceTypes []string `json:"enabled_resource_types"`

	// StatusSummary provides counts by state.
	StatusSummary ReconcileStatusSummary `json:"status_summary"`
}

// ReconcileStatusSummary provides aggregate counts of reconciliation states.
type ReconcileStatusSummary struct {
	// Total is the total number of tracked resources.
	Total int `json:"total"`

	// Synced is the count of successfully synced resources.
	Synced int `json:"synced"`

	// Pending is the count of resources awaiting reconciliation.
	Pending int `json:"pending"`

	// Reconciling is the count of resources currently being reconciled.
	Reconciling int `json:"reconciling"`

	// Error is the count of resources that failed but may be retried.
	Error int `json:"error"`

	// Failed is the count of resources that failed permanently.
	Failed int `json:"failed"`
}
