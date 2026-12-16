package cmd

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/cli"

	"github.com/spf13/cobra"
)

var getFlags cli.CommandFlags

// getServer picks the server of a resource URI several servers expose.
var getServer string

var getResourceContents bool

// Available resource types for autocompletion
var getResourceTypes = []string{
	api.ResourceTypeService,
	api.ResourceTypeMCPServer,
	api.ResourceTypeWorkflow,
	api.ResourceTypeWorkflowRun,
	api.MCPPrimitiveTool,
	api.MCPPrimitiveResource,
	api.MCPPrimitivePrompt,
}

var getMCPResourceTypes = mcpPrimitiveTypes

// Resource type mappings for get operations
var getResourceMappings = map[string]string{
	api.ResourceTypeService:     "core_service_status",
	api.ResourceTypeMCPServer:   "core_mcpserver_get",
	api.ResourceTypeWorkflow:    "core_workflow_get",
	api.ResourceTypeWorkflowRun: "core_workflow_run_get",
}

// availableGetResourceTypes returns a comma-separated list of available resource types
func availableGetResourceTypes() string {
	types := make([]string, 0, len(getResourceMappings)+len(getMCPResourceTypes))
	for t := range getResourceMappings {
		types = append(types, t)
	}
	for t := range getMCPResourceTypes {
		types = append(types, t)
	}
	sort.Strings(types)
	return strings.Join(types, ", ")
}

// Dynamic completion function for resource names
func getResourceNameCompletion(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) != 1 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	resourceType := args[0]

	// Try to get available resources from the server
	executor, err := cli.NewToolExecutor(getFlags.CompletionOptions())
	if err != nil {
		// Fallback if server not available
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	ctx := context.Background()
	err = executor.Connect(ctx)
	if err != nil {
		// Fallback if server not available
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	defer func() { _ = executor.Close() }()

	// Check if this is an MCP primitive type
	if _, isMCP := getMCPResourceTypes[resourceType]; isMCP {
		return getMCPPrimitiveCompletion(ctx, executor, resourceType, toComplete)
	}

	// Map resource types to tools
	toolMap := map[string]string{
		"service":      "core_service_list",
		"mcpserver":    "core_mcpserver_list",
		"workflow":     "core_workflow_list",
		"workflow-run": "core_workflow_run_list",
	}

	toolName, exists := toolMap[resourceType]
	if !exists {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	// Get the list and extract names
	names, err := getResourceNames(ctx, executor, toolName, resourceType)
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	return completeNames(names, toComplete), cobra.ShellCompDirectiveNoFileComp
}

// completeNames returns the names starting with what the user has typed so
// far, case-insensitively, sorted and each once: the resource listing carries
// a URI several servers expose once per server.
func completeNames(names []string, toComplete string) []string {
	seen := make(map[string]bool, len(names))
	var completions []string
	for _, name := range names {
		if seen[name] || !strings.HasPrefix(strings.ToLower(name), strings.ToLower(toComplete)) {
			continue
		}
		seen[name] = true
		completions = append(completions, name)
	}
	sort.Strings(completions)
	return completions
}

// getMCPPrimitiveCompletion provides tab completion for MCP primitives (tools, resources, prompts)
func getMCPPrimitiveCompletion(ctx context.Context, executor *cli.ToolExecutor, resourceType, toComplete string) ([]string, cobra.ShellCompDirective) {
	var names []string

	switch resourceType {
	case api.MCPPrimitiveTool:
		tools, err := executor.ListMCPTools(ctx)
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		for _, tool := range tools {
			names = append(names, tool.Name)
		}
	case api.MCPPrimitiveResource:
		resources, err := executor.ListMCPResourcesWithServer(ctx)
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		for _, resource := range resources {
			// For resources, we complete on URI
			names = append(names, resource.URI)
		}
	case api.MCPPrimitivePrompt:
		prompts, err := executor.ListMCPPromptsWithServer(ctx, false)
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		for _, prompt := range prompts {
			names = append(names, prompt.Name)
		}
	default:
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	return completeNames(names, toComplete), cobra.ShellCompDirectiveNoFileComp
}

// Helper function to extract resource names from server response
func getResourceNames(ctx context.Context, executor *cli.ToolExecutor, toolName, resourceType string) ([]string, error) {
	result, err := executor.ExecuteJSON(ctx, toolName, map[string]interface{}{})
	if err != nil {
		return nil, err
	}

	// Parse the response to extract names
	var names []string

	// Handle different response structures
	switch data := result.(type) {
	case map[string]interface{}:
		// Look for array in wrapped response
		for _, value := range data {
			if arr, ok := value.([]interface{}); ok {
				names = extractNamesFromArray(arr, resourceType)
				break
			}
		}
	case []interface{}:
		names = extractNamesFromArray(data, resourceType)
	}

	sort.Strings(names)
	return names, nil
}

// Extract names from an array of resources
func extractNamesFromArray(arr []interface{}, resourceType string) []string {
	var names []string

	for _, item := range arr {
		if itemMap, ok := item.(map[string]interface{}); ok {
			key := "name"
			if resourceType == api.ResourceTypeWorkflowRun {
				key = api.FieldRunID
			}
			if name, exists := itemMap[key]; exists {
				if nameStr, ok := name.(string); ok && nameStr != "" {
					names = append(names, nameStr)
				}
			}
		}
	}

	return names
}

// getCmd represents the get command
var getCmd = &cobra.Command{
	Use:   "get <type> <name|uri|id>",
	Short: "Get detailed information about a resource",
	Long: `Get detailed information about a specific resource.

Available resource types:
  service             - Get detailed status of a service (by name)
  mcpserver           - Get MCP server details and configuration (by name)
  workflow            - Get workflow definition and details (by name)
  workflow-run        - Get a workflow run with its steps (by run ID)
  tool                - Get MCP tool details including input schema (by name)
  resource            - Get MCP resource metadata or read its contents with --read
  prompt              - Get MCP prompt details including arguments (by name)

Examples:
  muster get service prometheus
  muster get workflow auth-flow
  muster get workflow-run 0b5c3c4e-8d0a-4f43-9a52-3f1d3e5b7c21
  muster get mcpserver kubernetes --output yaml
  muster get tool core_service_list
  muster get resource auth://status
  muster get resource file:///readme --server files
  muster get resource file:///readme --server files --read
  muster get prompt code_review

A resource or prompt of an aggregated server is shown with that server.
Use --server to select the server of a URI that several servers expose.
Use --read to retrieve contents. The default output is resource metadata.

Note: The aggregator server must be running (use 'muster serve') before using these commands.`,
	Args: cobra.ExactArgs(2),
	ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		if len(args) == 0 {
			return getResourceTypes, cobra.ShellCompDirectiveNoFileComp
		}
		if len(args) == 1 {
			return getResourceNameCompletion(cmd, args, toComplete)
		}
		return nil, cobra.ShellCompDirectiveNoFileComp
	},
	DisableFlagsInUseLine: true,
	RunE:                  runGet,
}

func init() {
	rootCmd.AddCommand(getCmd)
	cli.RegisterCommonFlags(getCmd, &getFlags)
	getCmd.Flags().StringVar(&getServer, "server", "", "Select the server of a resource (for resource only)")
	getCmd.Flags().BoolVar(&getResourceContents, "read", false, "Read resource contents (for resource only)")
}

func runGet(cmd *cobra.Command, args []string) error {
	resourceType := args[0]
	resourceName := args[1]

	if getServer != "" && getMCPResourceTypes[resourceType] != api.MCPPrimitiveResource {
		return fmt.Errorf("--server applies to get resource only")
	}
	if getResourceContents && getMCPResourceTypes[resourceType] != api.MCPPrimitiveResource {
		return fmt.Errorf("--read applies to get resource only")
	}

	// Check if this is an MCP primitive type
	if mcpType, isMCP := getMCPResourceTypes[resourceType]; isMCP {
		return runGetMCP(cmd, mcpType, resourceName)
	}

	// Validate resource type
	toolName, exists := getResourceMappings[resourceType]
	if !exists {
		return fmt.Errorf("unknown resource type '%s'. Available types: %s", resourceType, availableGetResourceTypes())
	}

	opts, err := getFlags.ToExecutorOptions()
	if err != nil {
		return err
	}

	executor, err := cli.NewToolExecutor(opts)
	if err != nil {
		return err
	}
	defer func() { _ = executor.Close() }()

	ctx := cmd.Context()
	if err := executor.Connect(ctx); err != nil {
		return err
	}

	// Prepare arguments based on resource type
	var toolArgs map[string]interface{}
	if resourceType == api.ResourceTypeWorkflowRun {
		// workflow-run takes the run's ID instead of a name
		toolArgs = map[string]interface{}{
			api.FieldRunID: resourceName,
		}
	} else {
		toolArgs = map[string]interface{}{
			"name": resourceName,
		}
	}

	return executor.Execute(ctx, toolName, toolArgs)
}

// runGetMCP handles getting MCP primitives (tools, resources, prompts)
func runGetMCP(cmd *cobra.Command, mcpType, name string) error {
	opts, err := getFlags.ToExecutorOptions()
	if err != nil {
		return err
	}

	executor, err := cli.NewToolExecutor(opts)
	if err != nil {
		return err
	}
	defer func() { _ = executor.Close() }()

	ctx := cmd.Context()
	if err := executor.Connect(ctx); err != nil {
		return err
	}

	switch mcpType {
	case api.MCPPrimitiveTool:
		return runGetMCPTool(cmd, executor, name)
	case api.MCPPrimitiveResource:
		return runGetMCPResource(cmd, executor, name)
	case api.MCPPrimitivePrompt:
		return runGetMCPPrompt(cmd, executor, name)
	default:
		return fmt.Errorf("unknown MCP type: %s", mcpType)
	}
}

// runGetMCPTool gets details of a specific MCP tool
func runGetMCPTool(cmd *cobra.Command, executor *cli.ToolExecutor, name string) error {
	tool, err := executor.GetMCPTool(cmd.Context(), name)
	if err != nil {
		return fmt.Errorf("failed to get tool: %w", err)
	}

	if tool == nil {
		return fmt.Errorf("tool not found: %s", name)
	}

	return cli.FormatMCPToolDetail(*tool, executor.GetOptions().Format)
}

// runGetMCPResource describes a resource or reads its contents from the selected server.
func runGetMCPResource(cmd *cobra.Command, executor *cli.ToolExecutor, uri string) error {
	ctx := cmd.Context()
	if getResourceContents {
		read, err := executor.ReadMCPResource(ctx, uri, getServer)
		if err != nil {
			return fmt.Errorf("failed to read resource: %w", err)
		}
		return cli.FormatMCPResourceRead(read, executor.GetOptions().Format)
	}
	resource, err := executor.GetMCPResource(ctx, uri, getServer)
	if err != nil {
		return fmt.Errorf("failed to get resource: %w", err)
	}

	if resource == nil {
		return fmt.Errorf("resource not found: %s", uri)
	}

	return cli.FormatMCPResourceDetail(*resource, executor.GetOptions().Format)
}

// runGetMCPPrompt gets details of a specific MCP prompt
func runGetMCPPrompt(cmd *cobra.Command, executor *cli.ToolExecutor, name string) error {
	prompt, err := executor.GetMCPPrompt(cmd.Context(), name)
	if err != nil {
		return fmt.Errorf("failed to get prompt: %w", err)
	}

	if prompt == nil {
		return fmt.Errorf("prompt not found: %s", name)
	}

	return cli.FormatMCPPromptDetail(*prompt, executor.GetOptions().Format)
}
