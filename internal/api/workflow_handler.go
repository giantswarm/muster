package api

import "context"

// WorkflowHandler defines the interface for workflow operations within the Service Locator Pattern.
// This handler provides the primary interface for workflow management, execution, and discovery.
//
// The handler abstracts workflow complexity behind a simple interface, allowing components
// to execute multi-step processes without knowing the underlying orchestration details.
// It integrates with the ToolProvider interface to expose workflows as discoverable MCP tools.
type WorkflowHandler interface {
	// Workflow execution

	// ExecuteWorkflow executes a workflow with the provided arguments.
	// This is the primary method for invoking workflow functionality.
	//
	// Args:
	//   - ctx: Context for the operation, including cancellation and timeout
	//   - workflowName: The name of the workflow to execute
	//   - args: Arguments for the workflow execution, validated against input schema
	//
	// Returns:
	//   - *CallToolResult: The result of the workflow execution
	//   - error: Error if the workflow doesn't exist or execution fails
	//
	// Example:
	//
	//	result, err := handler.ExecuteWorkflow(ctx, "deploy-service", map[string]interface{}{
	//	    "service_name": "my-api",
	//	    "environment": "production",
	//	    "replicas": 3,
	//	})
	ExecuteWorkflow(ctx context.Context, workflowName string, args map[string]interface{}) (*CallToolResult, error)

	// Workflow runs: every run of a workflow is kept in the run store,
	// whoever started it. The caller of ctx sees the runs it started and the
	// runs in the namespaces whose Workflows it sees.

	// ListWorkflowRuns returns a page of the runs the caller sees, newest
	// first.
	ListWorkflowRuns(ctx context.Context, req *ListWorkflowRunsRequest) (*ListWorkflowRunsResponse, error)

	// GetWorkflowRun returns a run the caller sees, with its steps.
	GetWorkflowRun(ctx context.Context, req *GetWorkflowRunRequest) (*WorkflowRun, error)

	// CancelWorkflowRun cancels a run the caller sees: a queued or waiting
	// run at once, a running one before its next step.
	CancelWorkflowRun(ctx context.Context, runID string) (*WorkflowRun, error)

	// RetryWorkflowRun queues a failed run the caller sees again, from the
	// step that failed, as a new attempt of that step.
	RetryWorkflowRun(ctx context.Context, runID string) (*WorkflowRun, error)

	// SignalWorkflowRun sends a signal to an open run the caller sees: the
	// run keeps it as .signals.<name>, and a waiting run wakes at once.
	SignalWorkflowRun(ctx context.Context, req *SignalWorkflowRunRequest) (*WorkflowRun, error)

	// AwaitWorkflowRun returns a run the caller sees once it ended, or the
	// error of ctx.
	AwaitWorkflowRun(ctx context.Context, runID string) (*WorkflowRun, error)

	// Workflow information and discovery

	// GetWorkflows returns information about all available workflows in the system.
	// This includes both static workflow definitions and runtime availability status.
	//
	// Returns:
	//   - []Workflow: List of all workflow definitions with runtime information
	GetWorkflows() []Workflow

	// GetWorkflow returns detailed information about a specific workflow.
	// This provides comprehensive information including steps, input schema, and metadata.
	//
	// Args:
	//   - name: The name of the workflow to retrieve
	//
	// Returns:
	//   - *Workflow: Detailed workflow information including definition and runtime state
	//   - error: Error if the workflow doesn't exist
	GetWorkflow(name string) (*Workflow, error)

	// GetWorkflowIn returns a workflow of namespace: muster's when empty,
	// else one with an organization principal.
	GetWorkflowIn(namespace, name string) (*Workflow, error)

	// IsOrganizationNamespace reports whether muster reads the Workflows of
	// namespace as an organization's: it has an organization principal,
	// which a Workflow's subscriptions subscribe as.
	IsOrganizationNamespace(namespace string) bool

	// WorkflowsChanged tells the handler that a Workflow was created,
	// changed or deleted: its subscriptions follow at once.
	WorkflowsChanged()

	// Workflow lifecycle management
	//
	// Workflow spec mutations (create/update/delete) are deliberately NOT part
	// of this interface: they must carry the calling session's identity so the
	// write happens with the caller's own credentials in Kubernetes mode
	// (issue #1069). They are reachable only through the ToolProvider's
	// ExecuteTool (workflow_create / workflow_update / workflow_delete), which
	// threads the request context into the caller-identity write gate.

	// ValidateWorkflowFromStructured validates a workflow definition without creating it.
	// This is useful for validation during workflow development and testing.
	//
	// Args:
	//   - args: Workflow definition args to validate
	//
	// Returns:
	//   - error: Error if the workflow definition is invalid
	ValidateWorkflowFromStructured(args map[string]interface{}) error

	// ToolProvider integration for exposing workflows as discoverable MCP tools.
	// This allows workflows to be discovered and executed through the standard
	// tool discovery and execution mechanisms.
	ToolProvider
}
