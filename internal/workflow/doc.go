// Package workflow provides workflow management and execution capabilities for muster.
//
// This package manages workflow definitions that can be stored as YAML files and executed
// as multi-step operations. Workflows are automatically registered as MCP tools when loaded,
// enabling programmatic access through the aggregator API with the "action_" prefix.
//
// # Workflow Definition Structure
//
// Workflows are defined in YAML format with the following structure:
//
//	name: "my-workflow"
//	description: "A sample workflow that demonstrates multi-step operations"
//	args:
//	  environment:
//	    type: string
//	    description: "Target environment"
//	    default: "development"
//	    required: false
//	steps:
//	- id: "step1"
//	  tool: "some_tool"
//	  args:
//	    key: "value"
//	    env: "{{.environment}}"
//	- id: "step2"
//	  tool: "another_tool"
//	  args:
//	    input: "{{step1.result}}"
//	    environment: "{{.environment}}"
//
// # Tool Integration
//
// Each workflow is automatically registered as an MCP tool with the name pattern:
// **"action_{workflow_name}"**
//
// This allows workflows to be executed through:
//   - MCP aggregator API
//   - Other MCP clients
//   - AI assistants via MCP protocol
//   - Direct API calls through the workflow handler
//
// The tool registration happens immediately when workflows are loaded.
//
// # Workflow Execution
//
// Workflows are executed step by step in the defined order. Each step:
//   - Calls the specified tool with the provided arguments
//   - Can reference outputs from previous steps using {{stepId.field}} syntax
//   - Can reference input args using {{.argumentName}} syntax
//   - Has access to the workflow's execution context
//   - Supports arg templating for dynamic argument construction
//
// # Runs
//
// Every run of a workflow is a run in the run store (package runstore),
// driven the same way whoever starts it. A workflow_<name> call creates the
// run with this replica's lease and drives it inline, so a workflow without
// waits ends inside the call and returns what it always returned. After each
// top-level step the driver commits the step's rows and the run's state
// (what the steps produced and the position of the next step, marked in
// flight) before the next step starts.
//
// A worker on every replica claims the runs that are due: queued runs, runs
// whose wake time passed, and running runs whose replica stopped (their lease
// expired). It resumes them as whoever started them: an organization
// principal from its own credentials, a person from their muster session
// (api.WorkflowRunIdentity). A step a crash interrupted is repeated only when
// every tool it calls declares readOnlyHint or idempotentHint; otherwise the
// run fails as interrupted. Every call a run makes carries the idempotency
// key "<run>/<step>/<attempt>" in _meta (api.IdempotencyKeyRequestMetaKey).
//
// A run is cancelled before its next step (core_workflow_run_cancel) and a
// failed run is retried from the step that failed as its next attempt
// (core_workflow_run_retry).
//
// # Steps that wait
//
// A wait, a repeat whose body waits and a workflow step that starts a child
// run make a run wait (executor_long.go, executor_repeat.go): the driver keeps
// it as waiting, with a wake time (its next check or deadline) or none while
// only a signal, its child's end or a cancel can wake it, and gives up its
// lease (driver_long.go); a worker claims it when it is due again. Child runs
// are created queued through enqueue (driver_enqueue.go). Signals are run
// events, read by the run as .signals.<name>. Cancelling a run, by the cancel
// tool or cancelWhen, cancels its open children and runs its onCancel steps
// first (driver_cancel.go). A task-augmented call's run goes on in the
// background (driver_task.go), and the aggregator serves its MCP task from
// the run store.
//
// # Dry runs
//
// A dry run (spec.dryRun, the reserved _dryRun argument, a dry parent) is
// driven like any run; only its writes are held (dry_run.go). Each call of a
// tool whose readOnlyHint is not true, as the run's starter sees it, is not
// made: its step is kept as held, with what the call would have sent, and
// its dryRun answer is its result. Without an answer the run ends there as
// completed. A dry Workflow's subscriptions subscribe apart from a live
// one's.
//
// ## Arg Templating
//
// Workflows support Go template syntax for dynamic arg substitution:
//   - **Input arguments**: {{.argumentName}}
//   - **Step outputs**: {{stepId.result}} or {{stepId.specificField}}
//   - **Default values**: Via input schema default properties
//
// # Workflow Adapter
//
// The Workflow Adapter provides comprehensive workflow lifecycle management through
// the unified client interface with automatic backend selection (Kubernetes CRDs or filesystem):
//
//   - **Backend Selection**: Automatic choice between Kubernetes CRDs and filesystem storage
//   - **Definition Management**: Load workflows from CRDs or YAML files
//   - **Validation**: Comprehensive validation of workflow definitions
//   - **CRUD Operations**: Create, read, update, and delete workflows
//   - **Execution**: Run workflows with arg validation, every run kept in the run store
//   - **Tool Integration**: Automatic registration as MCP tools via API layer
//   - **Availability Checking**: Dynamic tool availability validation
//
// # Input Argument Support
//
// Workflows can define input arguments for validation:
//
//	args:
//	  environment:
//	    type: string
//	    description: "Deployment environment"
//	    default: "development"
//	    required: false
//	  version:
//	    type: string
//	    description: "Application version"
//	    required: true
//	  replicas:
//	    type: number
//	    description: "Number of replicas"
//	    default: 3
//
// This enables:
//   - **Arg validation** before execution
//   - **Default value** assignment for optional arguments
//   - **Type checking** for input arguments
//   - **Documentation** for workflow consumers
//
// # Error Handling
//
// The workflow adapter provides comprehensive error handling:
//   - Invalid workflow files are logged but don't prevent other workflows from loading
//   - Missing tools are detected and reported during validation
//   - Execution errors can be configured to stop or continue the workflow
//   - Arg validation errors prevent workflow execution
//   - Tool execution errors are propagated with context
//
// # Dynamic Tool Availability
//
// Workflows use dynamic tool availability checking:
//   - Tools are validated against the aggregator at execution time
//   - Workflows automatically become available when all required tools are present
//   - No caching of tool availability to ensure real-time accuracy
//   - Integration with tool update events for logging
//
// # Usage Examples
//
// ## Creating Workflows
//
// Workflow spec mutations must carry the calling session's identity so
// Kubernetes-mode installations write them with the caller's own credentials
// (issue #1069). They are therefore only reachable through the tool dispatch,
// never as direct handler methods:
//
//	workflowHandler := api.GetWorkflow()
//	provider := workflowHandler.(api.ToolProvider)
//	result, err := provider.ExecuteTool(ctx, "workflow_create", map[string]interface{}{
//	    "name":        "deploy-app",
//	    "description": "Deploy application to environment",
//	    "steps": []interface{}{
//	        map[string]interface{}{
//	            "id":   "deploy",
//	            "tool": "deploy_application",
//	            "args": map[string]interface{}{"environment": "{{.environment}}"},
//	        },
//	    },
//	})
//
// ## Executing Workflows
//
//	// Execute through API handler
//	workflowHandler := api.GetWorkflow()
//	result, err := workflowHandler.ExecuteWorkflow(ctx, "deploy-app", map[string]interface{}{
//	    "environment": "production",
//	    "version":     "v1.2.3",
//	})
//	if err != nil {
//	    log.Fatal(err)
//	}
//
//	// Execute as MCP tool (through aggregator)
//	// Tool name: "action_deploy-app"
//	result, err := toolCaller.CallTool(ctx, "action_deploy-app", map[string]interface{}{
//	    "environment": "production",
//	    "version":     "v1.2.3",
//	})
//
// ## Querying Workflows
//
//	// List all workflows
//	workflowHandler := api.GetWorkflow()
//	workflows := workflowHandler.GetWorkflows()
//	for _, wf := range workflows {
//	    fmt.Printf("Workflow: %s - %s\n", wf.Name, wf.Description)
//	}
//
//	// Get specific workflow
//	workflow, err := workflowHandler.GetWorkflow("deploy-app")
//	if err != nil {
//	    log.Fatal(err)
//	}
//
//	// Get workflows as MCP tools (through tool provider interface)
//	if provider, ok := workflowHandler.(api.ToolProvider); ok {
//	    tools := provider.GetTools()
//	    for _, tool := range tools {
//	        fmt.Printf("MCP Tool: %s - %s\n", tool.Name, tool.Description)
//	    }
//	}
//
// # File Management
//
// Workflows can be created, updated, and deleted at runtime through the unified client interface:
//   - **Create**: Save workflow as CRD (Kubernetes) or YAML file (filesystem)
//   - **Update**: Modify existing workflow CRDs or files
//   - **Delete**: Remove workflow CRDs or files
//
// The adapter automatically detects changes through the client interface and updates the available tools
// accordingly. Storage backend is automatically selected based on environment (Kubernetes vs filesystem).
//
// # API Integration
//
// The workflow package integrates with muster's API layer:
//   - **WorkflowHandler**: API interface for workflow management
//   - **Tool provider**: Exposes workflows as MCP tools
//   - **Event integration**: Subscribes to tool update events
//   - **Registration pattern**: Proper API layer registration
//
// # Thread Safety
//
// All workflow operations are thread-safe:
//   - Concurrent workflow execution
//   - Thread-safe definition management
//   - Protected access to workflow registry
//   - Safe tool availability checking
//
// # Validation
//
// Comprehensive validation ensures workflow quality:
//   - **Name validation**: Unique and valid workflow names
//   - **Step validation**: Required fields and step ID uniqueness
//   - **Tool validation**: Tool names cannot be empty
//   - **Schema validation**: Input schema structure and types
//   - **Arg validation**: Required and optional arg checking
//
// # Performance Characteristics
//
//   - **Dynamic checking**: Tool availability checked at execution time
//   - **No caching**: Ensures real-time tool availability
//   - **Efficient loading**: Workflows loaded only when needed
//   - **Template caching**: Template compilation cached for performance
//
// This package enables powerful workflow orchestration capabilities within muster,
// allowing users to define complex multi-step operations that can be executed
// programmatically or through AI assistant interactions.
package workflow
