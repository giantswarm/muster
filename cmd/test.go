package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/giantswarm/muster/v5/internal/agent"
	"github.com/giantswarm/muster/v5/internal/cli"
	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/testing"
	"github.com/giantswarm/muster/v5/internal/testing/mock"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/spf13/cobra"
)

var (
	testTimeout          time.Duration
	testReadinessTimeout time.Duration

	testVerbose         bool
	testDebug           bool
	testCategory        string
	testConcept         string
	testScenario        string
	testIncludePending  bool
	testMode            string
	testPostgresOnly    bool
	testPostgresDSN     string
	testUpgradeFrom     string
	testConfigPath      string
	testReportPath      string
	testFailFast        bool
	testParallel        int
	testStartupParallel int
	testMCPServer       bool
	testBasePort        int
	// New flags for mock MCP server
	testMockMCPServer bool
	testConfigName    string
	testMockConfig    string
	// New flag for schema generation
	testGenerateSchema bool
	testSchemaOutput   string
	// New flag for scenario validation
	testValidateScenarios bool
	testSchemaInput       string
	// muster configuration path flag
	testMusterConfigPath string
	// Flag to keep temporary config for debugging
	testKeepTempConfig bool
)

// completeCategoryFlag provides shell completion for the category flag
func completeCategoryFlag(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	return []string{"behavioral", "integration"}, cobra.ShellCompDirectiveDefault
}

// validTestConcepts is the canonical set of --concept values; consumed by
// completion, validation, and the error message.
var validTestConcepts = []testing.TestConcept{
	testing.ConceptWorkflow,
	testing.ConceptMCPServer,
	testing.ConceptService,
}

// completeConceptFlag provides shell completion for the concept flag
func completeConceptFlag(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	out := make([]string, len(validTestConcepts))
	for i, c := range validTestConcepts {
		out[i] = string(c)
	}
	return out, cobra.ShellCompDirectiveDefault
}

// validTestModes is the canonical set of --mode values: the definition source
// a scenario's instance runs on (pre_configuration.mode).
var validTestModes = []string{testing.ModeFilesystem, testing.ModeKubernetes}

// completeModeFlag provides shell completion for the mode flag
func completeModeFlag(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	return validTestModes, cobra.ShellCompDirectiveDefault
}

// completeScenarioFlag provides shell completion for the scenario flag by loading available scenarios
func completeScenarioFlag(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	// Load scenarios using unified approach for completion
	scenarios, err := testing.LoadScenariosForCompletion(testConfigPath)
	if err != nil {
		// Return empty completion on error
		return []string{}, cobra.ShellCompDirectiveDefault
	}

	// Extract scenario names
	var scenarioNames []string
	for _, scenario := range scenarios {
		scenarioNames = append(scenarioNames, scenario.Name)
	}

	return scenarioNames, cobra.ShellCompDirectiveDefault
}

// testCmd represents the test command
var testCmd = &cobra.Command{
	Use:   "test",
	Short: "Execute comprehensive behavioral and integration tests for muster",
	Long: `The test command executes comprehensive behavioral and integration tests
for muster by creating clean, isolated instances of muster serve for each test scenario.

This command validates all core muster concepts including:
- Workflow execution and arg resolution
- MCPServer registration and tool aggregation

- Service lifecycle management and dependencies

Test execution modes:
1. Full Test Suite (default): Runs all behavioral and integration tests
2. Category-based: Run specific test categories (--category)
3. Concept-based: Run tests for specific concepts (--concept)
4. Scenario-based: Run individual test scenarios (--scenario)
   Mode-based: Run the scenarios of one definition source (--mode filesystem|kubernetes);
   mode kubernetes needs the envtest binaries (KUBEBUILDER_ASSETS) and is skipped without them
5. MCP Server mode (--mcp-server): Runs an MCP server that exposes test functionality via stdio
6. Schema Generation (--generate-schema): Generate API schema from muster serve instance
7. Scenario Validation (--validate-scenarios): Validate test scenarios against API schema

Test Categories:
- behavioral: BDD-style scenarios validating expected behavior
- integration: Component interaction and end-to-end validation

Core Concepts:
- workflow: Workflow execution and arg templating
- mcpserver: MCP server registration and tool aggregation

- service: Service lifecycle and dependency management

Schema Generation and Validation:
The test command can generate JSON schemas from live muster serve instances and validate
existing test scenarios against these schemas. This ensures test scenarios stay in sync
with the actual API as it evolves.

Example usage:
  muster test                              # Run all tests
  muster test --category=behavioral        # Run behavioral tests only
  muster test --concept=workflow          # Run Workflow tests
  muster test --scenario=basic-create     # Run specific scenario
  muster test --mode=kubernetes           # Run the Kubernetes-mode (envtest) scenarios only
  muster test --verbose --debug           # Detailed output and debugging
  muster test --fail-fast                 # Stop on first failure
  muster test --parallel=50               # Run with 50 parallel workers
  muster test --base-port=19000           # Use port 19000+ for test instances
  muster test --readiness-timeout=60s     # Allow slow instance startup (e.g. CI)
  muster test --mcp-server                # Run as MCP server (stdio transport)
  muster test --generate-schema           # Generate API schema from muster serve
  muster test --validate-scenarios        # Validate scenarios against schema

Schema Generation Examples:
  muster test --generate-schema --verbose --schema-output=api-v2.json
  muster test --validate-scenarios --schema-input=api-v2.json --verbose

In MCP Server mode:
- The test command acts as an MCP server using stdio transport
- It exposes all test functionality as MCP tools
- It's designed for integration with AI assistants like Claude or Cursor
- Configure it in your AI assistant's MCP settings

The test framework uses YAML-based test scenario definitions and automatically
creates clean, isolated muster serve instances for each test scenario.
Each scenario can specify pre-configuration including mock MCP servers,
MCPServer definitions and workflows.

Test results are reported with structured output suitable for CI/CD integration.`,
	RunE: runTest,
}

func init() {
	rootCmd.AddCommand(testCmd)

	// Test execution configuration
	testCmd.Flags().DurationVar(&testTimeout, "timeout", 10*time.Minute, "Overall test execution timeout")
	testCmd.Flags().DurationVar(&testReadinessTimeout, "readiness-timeout", 15*time.Second, "Per-instance deadline for expected resources (tools, workflows, MCP servers) to become available after startup; raise on slow or contended machines such as CI")
	testCmd.Flags().IntVar(&testBasePort, "base-port", testing.DefaultBasePort, "Starting port of the 100-port window for test muster instances; the window must stay outside the Kubernetes NodePort range 30000-32767")

	// Output and debugging
	testCmd.Flags().BoolVar(&testVerbose, "verbose", false, "Enable verbose test output")
	testCmd.Flags().BoolVar(&testDebug, "debug", false, "Enable debug logging and MCP protocol tracing")

	// Test selection and filtering
	testCmd.Flags().StringVar(&testCategory, "category", "", "Run tests for specific category (behavioral, integration)")
	testCmd.Flags().StringVar(&testConcept, "concept", "", "Run tests for specific concept (workflow, mcpserver, service)")
	testCmd.Flags().StringVar(&testScenario, "scenario", "", "Run specific test scenario by name")
	testCmd.Flags().BoolVar(&testIncludePending, "include-pending", false, "Also run the scenarios marked pending; one that passes fails the run until its marker is removed (a pending scenario named by --scenario runs without this)")
	testCmd.Flags().StringVar(&testMode, "mode", "", "Run only the scenarios of one definition source (filesystem, kubernetes); default: both")
	testCmd.Flags().BoolVar(&testPostgresOnly, "postgres-only", false, "Run only the scenarios with pre_configuration.postgres: true")

	// The run's Postgres server, for the scenarios with pre_configuration.postgres
	testCmd.Flags().StringVar(&testUpgradeFrom, "upgrade-from", "", "The previous release's muster binary, which scenarios with pre_configuration.upgrade_from: previous start on before test_upgrade_instance rolls them onto this build (without it those scenarios are skipped)")
	testCmd.Flags().StringVar(&testPostgresDSN, "postgres-dsn", "", "Admin DSN of a running Postgres server (a superuser, Postgres 13 or later) the scenarios get their databases on (default: $"+testing.PostgresDSNEnv+"; without either, the harness starts initdb and postgres from $"+testing.PostgresBinEnv+" or PATH)")

	// Test configuration and reporting
	testCmd.Flags().StringVar(&testConfigPath, "config", "", "Path to test configuration directory (default: internal test scenarios)")
	testCmd.Flags().StringVar(&testReportPath, "report", "", "Path to save detailed test report (default: stdout only)")

	// Test execution control
	testCmd.Flags().BoolVar(&testFailFast, "fail-fast", false, "Stop test execution on first failure")
	testCmd.Flags().IntVar(&testParallel, "parallel", 1, "Number of parallel test workers (1-20)")
	testCmd.Flags().IntVar(&testStartupParallel, "startup-parallel", 0, "Max scenarios in their instance-startup phase at once (0 = default of 8, negative = unlimited); bounds the t=0 cold-start herd on small CI machines without limiting steady-state parallelism")

	// MCP Server mode
	testCmd.Flags().BoolVar(&testMCPServer, "mcp-server", false, "Run as MCP server (stdio transport)")

	// New flags for mock MCP server
	testCmd.Flags().BoolVar(&testMockMCPServer, "mock-mcp-server", false, "Run as mock MCP server")
	testCmd.Flags().StringVar(&testConfigName, "config-name", "", "Name of the mock MCP server configuration")
	testCmd.Flags().StringVar(&testMockConfig, "mock-config", "", "Path to mock MCP server configuration file")

	// Schema generation flags
	testCmd.Flags().BoolVar(&testGenerateSchema, "generate-schema", false, "Generate API schema from muster serve instance")
	testCmd.Flags().StringVar(&testSchemaOutput, "schema-output", "schema.json", "Output file for generated schema")

	// Schema validation flags
	testCmd.Flags().BoolVar(&testValidateScenarios, "validate-scenarios", false, "Validate test scenarios against API schema")
	testCmd.Flags().StringVar(&testSchemaInput, "schema-input", "schema.json", "Input schema file for validation")

	// muster configuration path flag
	testCmd.Flags().StringVar(&testMusterConfigPath, "config-path", config.DefaultConfigPathFlag(), "Configuration directory")

	// Flag to keep temporary config for debugging
	testCmd.Flags().BoolVar(&testKeepTempConfig, "keep-temp-config", false, "Keep temporary config directory after test execution for debugging")

	// Shell completion for test flags
	_ = testCmd.RegisterFlagCompletionFunc("category", completeCategoryFlag)
	_ = testCmd.RegisterFlagCompletionFunc("concept", completeConceptFlag)
	_ = testCmd.RegisterFlagCompletionFunc("scenario", completeScenarioFlag)
	_ = testCmd.RegisterFlagCompletionFunc("mode", completeModeFlag)

	// Mark flags as mutually exclusive with MCP server mode
	testCmd.MarkFlagsMutuallyExclusive("mcp-server", "category")
	testCmd.MarkFlagsMutuallyExclusive("mcp-server", "concept")
	testCmd.MarkFlagsMutuallyExclusive("mcp-server", "scenario")
	testCmd.MarkFlagsMutuallyExclusive("mcp-server", "mode")
	testCmd.MarkFlagsMutuallyExclusive("mcp-server", "postgres-only")
	testCmd.MarkFlagsMutuallyExclusive("mcp-server", "fail-fast")
	testCmd.MarkFlagsMutuallyExclusive("mcp-server", "parallel")
	testCmd.MarkFlagsMutuallyExclusive("mcp-server", "generate-schema")
	testCmd.MarkFlagsMutuallyExclusive("mcp-server", "keep-temp-config")

	// Mark flags as mutually exclusive with mock MCP server mode
	testCmd.MarkFlagsMutuallyExclusive("mock-mcp-server", "category")
	testCmd.MarkFlagsMutuallyExclusive("mock-mcp-server", "concept")
	testCmd.MarkFlagsMutuallyExclusive("mock-mcp-server", "scenario")
	testCmd.MarkFlagsMutuallyExclusive("mock-mcp-server", "mode")
	testCmd.MarkFlagsMutuallyExclusive("mock-mcp-server", "postgres-only")
	testCmd.MarkFlagsMutuallyExclusive("mock-mcp-server", "fail-fast")
	testCmd.MarkFlagsMutuallyExclusive("mock-mcp-server", "mcp-server")
	testCmd.MarkFlagsMutuallyExclusive("mock-mcp-server", "generate-schema")
	testCmd.MarkFlagsMutuallyExclusive("mock-mcp-server", "keep-temp-config")

	// Mark flags as mutually exclusive with schema generation mode
	testCmd.MarkFlagsMutuallyExclusive("generate-schema", "category")
	testCmd.MarkFlagsMutuallyExclusive("generate-schema", "concept")
	testCmd.MarkFlagsMutuallyExclusive("generate-schema", "scenario")
	testCmd.MarkFlagsMutuallyExclusive("generate-schema", "mode")
	testCmd.MarkFlagsMutuallyExclusive("generate-schema", "postgres-only")
	testCmd.MarkFlagsMutuallyExclusive("generate-schema", "fail-fast")
	testCmd.MarkFlagsMutuallyExclusive("generate-schema", "parallel")
	testCmd.MarkFlagsMutuallyExclusive("generate-schema", "keep-temp-config")

	// Mark flags as mutually exclusive with scenario validation mode
	testCmd.MarkFlagsMutuallyExclusive("validate-scenarios", "category")
	testCmd.MarkFlagsMutuallyExclusive("validate-scenarios", "concept")
	testCmd.MarkFlagsMutuallyExclusive("validate-scenarios", "scenario")
	testCmd.MarkFlagsMutuallyExclusive("validate-scenarios", "mode")
	testCmd.MarkFlagsMutuallyExclusive("validate-scenarios", "postgres-only")
	testCmd.MarkFlagsMutuallyExclusive("validate-scenarios", "fail-fast")
	testCmd.MarkFlagsMutuallyExclusive("validate-scenarios", "parallel")
	testCmd.MarkFlagsMutuallyExclusive("validate-scenarios", "generate-schema")
	testCmd.MarkFlagsMutuallyExclusive("validate-scenarios", "keep-temp-config")

	// Validate parallel flag
	testCmd.PreRunE = func(cmd *cobra.Command, args []string) error {
		if !testMCPServer && !testMockMCPServer && !testGenerateSchema && !testValidateScenarios && (testParallel < 1 || testParallel > 50) {
			return fmt.Errorf("parallel workers must be between 1 and 50, got %d", testParallel)
		}
		if testMockMCPServer && testMockConfig == "" {
			return fmt.Errorf("--mock-config is required when using --mock-mcp-server")
		}
		// No additional validation needed for --validate-scenarios since schema-input has a default value
		return nil
	}
}

func runTest(cmd *cobra.Command, args []string) error {
	// Create context with signal handling
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()

	// Handle interrupts gracefully
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigChan
		if !testMCPServer && !testMockMCPServer && !testGenerateSchema && !testValidateScenarios {
			fmt.Println("\nReceived interrupt signal, stopping tests gracefully...")
		}
		cancel()
	}()

	// Run in schema generation mode if requested
	if testGenerateSchema {
		return runSchemaGeneration(ctx, cmd, args)
	}

	// Run in scenario validation mode if requested
	if testValidateScenarios {
		return runScenarioValidation(ctx, cmd, args)
	}

	// Run in MCP Server mode if requested
	if testMCPServer {
		// Create logger for MCP server
		logger := agent.NewLogger(testVerbose, true, testDebug)

		// For MCP server mode, we still need an endpoint for existing functionality
		config, err := config.LoadConfig(testMusterConfigPath)
		endpoint := cli.GetAggregatorEndpoint(&config)
		if err != nil {
			logger.Info("Warning: Could not detect endpoint (%v), using default: %s\n", err, endpoint)
		}

		// Create test MCP server
		server, err := agent.NewTestMCPServer(endpoint, logger, testConfigPath, testDebug)
		if err != nil {
			return fmt.Errorf("failed to create test MCP server: %w", err)
		}

		logger.Info("Starting muster test MCP server (stdio transport)...")
		logger.Info("Connecting to aggregator at: %s", endpoint)

		if err := server.Start(ctx); err != nil {
			return fmt.Errorf("test MCP server error: %w", err)
		}
		return nil
	}

	// Run in Mock MCP Server mode if requested
	if testMockMCPServer {
		// Create mock MCP server using the provided config file
		mockServer, err := mock.NewServerFromFile(testMockConfig, testDebug)
		if err != nil {
			return fmt.Errorf("failed to create mock MCP server: %w", err)
		}

		if testDebug {
			fmt.Printf("🔧 Starting mock MCP server with config '%s' (stdio transport)...\n", testMockConfig)
		}

		if err := mockServer.Start(ctx); err != nil {
			return fmt.Errorf("mock MCP server error: %w", err)
		}
		return nil
	}

	// Terminate the instances an earlier run left behind (a crashed or killed
	// harness) so their ports do not collide with ours. Instances of a `muster
	// test` that is still running -- another terminal, another CI job in the
	// same pid namespace -- belong to that run and are left alone.
	cleanupLogger := testing.NewStdoutLogger(testVerbose, testDebug)
	testing.CleanupStaleMusterTestProcesses(cleanupLogger, testDebug)

	// Create timeout context for normal test execution
	timeoutCtx, timeoutCancel := context.WithTimeout(ctx, testTimeout)
	defer timeoutCancel()

	// Create test configuration
	testConfig := testing.TestConfiguration{
		Timeout:         testTimeout,
		Parallel:        testParallel,
		StartupParallel: testStartupParallel,
		FailFast:        testFailFast,
		Verbose:         testVerbose,
		Debug:           testDebug,
		ConfigPath:      testConfigPath,
		ReportPath:      testReportPath,
		BasePort:        testBasePort,
		KeepTempConfig:  testKeepTempConfig,
	}

	// Parse category filter
	if testCategory != "" {
		switch testCategory {
		case "behavioral":
			testConfig.Category = testing.CategoryBehavioral
		case "integration":
			testConfig.Category = testing.CategoryIntegration
		default:
			return fmt.Errorf("invalid category '%s', must be 'behavioral' or 'integration'", testCategory)
		}
	}

	// Parse concept filter
	if testConcept != "" {
		matched := false
		for _, c := range validTestConcepts {
			if testing.TestConcept(testConcept) == c {
				testConfig.Concept = c
				matched = true
				break
			}
		}
		if !matched {
			names := make([]string, len(validTestConcepts))
			for i, c := range validTestConcepts {
				names[i] = string(c)
			}
			return fmt.Errorf("invalid concept %q, must be one of: %s", testConcept, strings.Join(names, ", "))
		}
	}

	// Set scenario filter
	testConfig.Scenario = testScenario
	testConfig.IncludePending = testIncludePending

	// Parse mode filter
	if testMode != "" {
		if !slices.Contains(validTestModes, testMode) {
			return fmt.Errorf("invalid mode %q, must be one of: %s", testMode, strings.Join(validTestModes, ", "))
		}
		testConfig.Mode = testMode
	}
	testConfig.PostgresOnly = testPostgresOnly

	// Create test framework with proper verbose and debug flags
	framework, err := testing.NewTestFrameworkWithConfig(testVerbose, testDebug, testBasePort, testReportPath, testKeepTempConfig, testReadinessTimeout)
	if err != nil {
		return fmt.Errorf("failed to create test framework: %w", err)
	}
	defer func() { _ = framework.Cleanup() }()
	if testUpgradeFrom != "" {
		framework.UseUpgradeFromBinary(testUpgradeFrom)
	}
	if testPostgresDSN != "" {
		framework.UsePostgresDSN(testPostgresDSN)
	}

	// Load test scenarios using unified path determination
	scenarioPath := testing.GetScenarioPath(testConfigPath)
	scenarios, err := framework.Loader.LoadScenarios(scenarioPath)
	if err != nil {
		return fmt.Errorf("failed to load test scenarios: %w", err)
	}

	if len(scenarios) == 0 {
		fmt.Printf("No test scenarios found in %s\n", scenarioPath)
		fmt.Printf("Available test scenario files:\n")
		fmt.Printf("   • internal/testing/scenarios/workflow_basic.yaml\n")
		fmt.Printf("\n")
		fmt.Printf("📚 For more information, see:\n")
		fmt.Printf("   • docs/behavioral-scenarios/\n")
		return nil
	}

	// Execute test suite
	result, err := framework.Runner.Run(timeoutCtx, testConfig, scenarios)
	if err != nil {
		return fmt.Errorf("test execution failed: %w", err)
	}

	// Set exit code based on results
	if result.FailedScenarios > 0 || result.ErrorScenarios > 0 {
		// os.Exit skips the deferred cleanup, which stops the control plane
		// and the Postgres server the run started.
		_ = framework.Cleanup()
		os.Exit(1)
	}

	return nil
}

func runSchemaGeneration(ctx context.Context, cmd *cobra.Command, args []string) error {
	if testVerbose || testDebug {
		fmt.Printf("🔧 Starting API schema generation for muster serve...\n")
	}

	// Create timeout context for schema generation
	timeoutCtx, timeoutCancel := context.WithTimeout(ctx, testTimeout)
	defer timeoutCancel()

	// Create logger for this operation
	logger := testing.NewStdoutLogger(testVerbose, testDebug)

	// Create an muster instance manager
	manager, err := testing.NewMusterInstanceManagerWithLogger(testDebug, testBasePort, logger)
	if err != nil {
		return fmt.Errorf("failed to create muster instance manager: %w", err)
	}

	if testVerbose || testDebug {
		fmt.Printf("🚀 Creating muster serve instance for schema generation...\n")
	}

	// Create the muster serve instance
	instance, err := manager.CreateInstance(timeoutCtx, "schema-generation", nil, logger)
	if err != nil {
		return fmt.Errorf("failed to create muster instance: %w", err)
	}
	defer func() { _ = manager.DestroyInstance(timeoutCtx, instance, logger) }()

	// Wait for the instance to be ready
	if err := manager.WaitForReady(timeoutCtx, instance, logger); err != nil {
		return fmt.Errorf("muster instance not ready: %w", err)
	}

	if testVerbose || testDebug {
		fmt.Printf("✅ muster serve instance ready at %s\n", instance.Endpoint)
	}

	// Create MCP client to connect to the instance
	mcpClient := testing.NewMCPTestClientWithLogger(testDebug, testing.NewStdoutLogger(testVerbose, testDebug))
	defer func() { _ = mcpClient.Close() }()

	// Connect to the instance
	if err := mcpClient.Connect(timeoutCtx, instance.Endpoint); err != nil {
		return fmt.Errorf("failed to connect to muster instance: %w", err)
	}

	if testVerbose || testDebug {
		fmt.Printf("🔗 Connected to muster serve instance\n")
	}

	// Generate the schema
	schema, err := generateAPISchema(timeoutCtx, mcpClient, testVerbose, testDebug)
	if err != nil {
		return fmt.Errorf("failed to generate API schema: %w", err)
	}

	// Write schema to file
	if err := writeSchemaToFile(schema, testSchemaOutput); err != nil {
		return fmt.Errorf("failed to write schema to file: %w", err)
	}

	if testVerbose || testDebug {
		fmt.Printf("✅ API schema generated successfully and saved to: %s\n", testSchemaOutput)
	} else {
		fmt.Printf("Schema generated: %s\n", testSchemaOutput)
	}

	return nil
}

// generateAPISchema generates a JSON schema for the core API tools
func generateAPISchema(ctx context.Context, client testing.MCPTestClient, verbose, debug bool) (map[string]interface{}, error) {
	if verbose || debug {
		fmt.Printf("🔍 Discovering available tools with schemas...\n")
	}

	coreTools, err := client.ListCoreToolsWithSchemas(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list core tools with schemas: %w", err)
	}
	if len(coreTools) == 0 {
		return nil, fmt.Errorf("muster serve reported no core tools")
	}

	coreToolSchemas := make(map[string]interface{})
	for _, tool := range coreTools {
		if verbose || debug {
			fmt.Printf("🔧 Processing tool: %s\n", tool.Name)
		}
		coreToolSchemas[tool.Name] = convertMCPToolToSchema(tool, verbose, debug)
	}

	if verbose || debug {
		fmt.Printf("✅ Generated schema for %d core tools\n", len(coreToolSchemas))
	}

	// Create the overall schema structure
	apiSchema := map[string]interface{}{
		"$schema":     "http://json-schema.org/draft-07/schema#",
		"title":       "muster Core API Schema",
		"description": "Generated schema for muster core API tools for test scenario validation",
		"type":        "object",
		"properties": map[string]interface{}{
			"tools": map[string]interface{}{
				"type":        "object",
				"description": "Core API tools available in muster serve",
				"properties":  coreToolSchemas,
			},
		},
		"version": "1.0.0",
	}

	return apiSchema, nil
}

// convertMCPToolToSchema converts an MCP tool to our schema format
func convertMCPToolToSchema(tool mcp.Tool, verbose, debug bool) map[string]interface{} {
	schema := map[string]interface{}{
		"type":        "object",
		"description": fmt.Sprintf("Arguments for %s tool", tool.Name),
		"properties":  make(map[string]interface{}),
	}

	// Handle both old InputSchema format and new args format
	if tool.InputSchema.Properties != nil {
		// Copy properties from the tool's input schema
		schema["properties"] = tool.InputSchema.Properties
	}

	if len(tool.InputSchema.Required) > 0 {
		schema["required"] = tool.InputSchema.Required
	}

	if verbose || debug {
		var propertiesCount int
		if tool.InputSchema.Properties != nil {
			propertiesCount = len(tool.InputSchema.Properties)
		}
		fmt.Printf("  📝 Tool %s has %d properties\n", tool.Name, propertiesCount)
	}

	return schema
}

// writeSchemaToFile writes the generated schema to a JSON file
func writeSchemaToFile(schema map[string]interface{}, filename string) error {
	// Convert schema to pretty-printed JSON
	jsonData, err := json.MarshalIndent(schema, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal schema to JSON: %w", err)
	}

	// Write to file, newline-terminated as the committed schema.json is
	if err := os.WriteFile(filename, append(jsonData, '\n'), 0o600); err != nil {
		return fmt.Errorf("failed to write schema file: %w", err)
	}

	return nil
}

// runScenarioValidation validates test scenarios against the API schema
func runScenarioValidation(ctx context.Context, cmd *cobra.Command, args []string) error {
	if testVerbose || testDebug {
		fmt.Printf("🔍 Starting test scenario validation against API schema...\n")
	}

	// Load the schema first to validate it exists
	schema, err := testing.LoadSchemaFromFile(testSchemaInput)
	if err != nil {
		return fmt.Errorf("failed to load schema from %s: %w", testSchemaInput, err)
	}

	if testVerbose || testDebug {
		fmt.Printf("✅ Loaded schema from: %s\n", testSchemaInput)
	}

	// Use the existing unified loading approach for scenarios
	testConfig := testing.TestConfiguration{
		ConfigPath: testConfigPath,
		Verbose:    testVerbose,
		Debug:      testDebug,
	}

	scenarios, err := testing.LoadAndFilterScenarios(testConfigPath, testConfig, testing.NewStdoutLogger(testVerbose, testDebug))
	if err != nil {
		return fmt.Errorf("failed to load test scenarios: %w", err)
	}

	if len(scenarios) == 0 {
		fmt.Printf("⚠️  No test scenarios found in %s\n", testing.GetScenarioPath(testConfigPath))
		return nil
	}

	if testVerbose || testDebug {
		fmt.Printf("📋 Found %d test scenarios to validate\n", len(scenarios))
	}

	// Perform detailed validation using shared logic
	results := testing.ValidateScenariosAgainstSchema(scenarios, schema, testVerbose, testDebug)

	// Format and display results
	output := testing.FormatValidationResults(results, testVerbose)
	fmt.Print(output)

	// Exit with error code if validation failed
	if results.TotalErrors > 0 {
		fmt.Printf("\n❌ Validation failed with %d errors\n", results.TotalErrors)
		return fmt.Errorf("validation failed")
	}

	fmt.Printf("\n✅ All scenarios passed validation!\n")
	return nil
}
