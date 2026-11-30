package testing

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"
)

// testReporter implements the TestReporter interface
type testReporter struct {
	verbose         bool
	debug           bool
	reportPath      string
	parallelMode    bool              // NEW: Track if we're in parallel mode
	scenarioBuffers map[string]string // NEW: Buffer scenario start messages for parallel execution
	bufferMutex     sync.RWMutex      // NEW: Protect scenarioBuffers from concurrent access
}

// NewTestReporter creates a new test reporter
func NewTestReporter(verbose, debug bool, reportPath string) TestReporter {
	return &testReporter{
		verbose:         verbose,
		debug:           debug,
		reportPath:      reportPath,
		parallelMode:    false,
		scenarioBuffers: make(map[string]string),
	}
}

// SetParallelMode enables or disables parallel output buffering
func (r *testReporter) SetParallelMode(parallel bool) {
	r.bufferMutex.Lock()
	defer r.bufferMutex.Unlock()

	r.parallelMode = parallel
	if parallel {
		r.scenarioBuffers = make(map[string]string)
	}
}

// ReportStart is called when test execution begins
func (r *testReporter) ReportStart(config TestConfiguration) {
	fmt.Printf("🧪 Starting muster Test Framework\n")
	// GOMAXPROCS vs NumCPU tells apart a right-sized runtime from a container
	// that reports the host's cores (the mechanism behind #1101 CI flakes) —
	// worth one line in every CI log.
	fmt.Printf("🏗️  Using managed muster instances (base port: %d, GOMAXPROCS: %d, NumCPU: %d)\n",
		config.BasePort, runtime.GOMAXPROCS(0), runtime.NumCPU())
	// The ephemeral range vs the port window is the precondition for stolen
	// instance ports ("address already in use" at startup); the guard state
	// says whether the harness is immune to it on this platform.
	fmt.Printf("🔌 Port allocation: %s\n", PortAllocationBanner(config.BasePort))
	if config.ServeBinary != nil {
		fmt.Printf("📦 Serve binary: %s\n", config.ServeBinary)
	}

	if r.verbose {
		fmt.Printf("\n⚙️  Configuration:\n")
		fmt.Printf("   • Category: %s\n", r.stringOrDefault(string(config.Category), "all"))
		fmt.Printf("   • Concept: %s\n", r.stringOrDefault(string(config.Concept), "all"))
		fmt.Printf("   • Scenario: %s\n", r.stringOrDefault(config.Scenario, "all"))
		fmt.Printf("   • Parallel workers: %d\n", config.Parallel)
		fmt.Printf("   • Fail fast: %t\n", config.FailFast)
		fmt.Printf("   • Debug mode: %t\n", r.debug)
		fmt.Printf("   • Verbose mode: %t\n", r.verbose)
		fmt.Printf("   • Timeout: %v\n", config.Timeout)
		fmt.Printf("   • Base port: %d\n", config.BasePort)
		fmt.Printf("   • Config path: %s\n", config.ConfigPath)
		if config.ReportPath != "" {
			fmt.Printf("   • Report path: %s\n", config.ReportPath)
		}
		fmt.Printf("\n")
	}
}

// ReportScenarioStart is called when a scenario begins
func (r *testReporter) ReportScenarioStart(scenario TestScenario) {
	if r.verbose {
		fmt.Printf("🎯 Starting scenario: %s (%s/%s)\n",
			scenario.Name, scenario.Category, scenario.Concept)
		if scenario.Description != "" {
			fmt.Printf("   📝 Description: %s\n", scenario.Description)
		}
		if len(scenario.Tags) > 0 {
			fmt.Printf("   🏷️  Tags: %s\n", strings.Join(scenario.Tags, ", "))
		}
		fmt.Printf("   📋 Steps: %d\n", len(scenario.Steps))
		if len(scenario.Cleanup) > 0 {
			fmt.Printf("   🧹 Cleanup steps: %d\n", len(scenario.Cleanup))
		}
		if scenario.Timeout > 0 {
			fmt.Printf("   ⏱️  Timeout: %v\n", scenario.Timeout)
		}

		// Show pre-configuration details
		if scenario.PreConfiguration != nil {
			fmt.Printf("   🔧 Pre-configuration:\n")

			if len(scenario.PreConfiguration.MCPServers) > 0 {
				fmt.Printf("      📡 MCP Servers (%d):\n", len(scenario.PreConfiguration.MCPServers))
				for _, server := range scenario.PreConfiguration.MCPServers {
					fmt.Printf("         • %s\n", server.Name)
					// Check for tools in config map (for mock servers)
					if server.Config != nil {
						if tools, exists := server.Config["tools"]; exists {
							if toolsList, ok := tools.([]interface{}); ok {
								fmt.Printf("           🔧 Tools (%d): ", len(toolsList))
								var toolNames []string
								for _, tool := range toolsList {
									if toolMap, ok := tool.(map[string]interface{}); ok {
										if name, exists := toolMap["name"]; exists {
											if nameStr, ok := name.(string); ok {
												toolNames = append(toolNames, nameStr)
											}
										}
									}
								}
								fmt.Printf("%s\n", strings.Join(toolNames, ", "))
							}
						}
					}
				}
			}

			if len(scenario.PreConfiguration.Workflows) > 0 {
				fmt.Printf("      🔄 Workflows (%d):\n", len(scenario.PreConfiguration.Workflows))
				for _, wf := range scenario.PreConfiguration.Workflows {
					fmt.Printf("         • %s\n", wf.Name)
				}
			}

			if len(scenario.PreConfiguration.Services) > 0 {
				fmt.Printf("      📦 Services (%d):\n", len(scenario.PreConfiguration.Services))
				for _, svc := range scenario.PreConfiguration.Services {
					fmt.Printf("         • %s\n", svc.Name)
				}
			}
		}

		fmt.Printf("\n")
	} else {
		// In parallel mode, buffer the start message instead of printing immediately
		if r.parallelMode {
			r.bufferMutex.Lock()
			r.scenarioBuffers[scenario.Name] = fmt.Sprintf("🎯 %s... ", scenario.Name)
			r.bufferMutex.Unlock()
		} else {
			fmt.Printf("🎯 %s... ", scenario.Name)
		}
	}
}

// ReportStepResult is called when a step completes
func (r *testReporter) ReportStepResult(stepResult TestStepResult) {
	if r.verbose {
		symbol := r.getResultSymbol(stepResult.Result)
		fmt.Printf("   %s Step: %s (%v)\n",
			symbol, stepResult.Step.ID, stepResult.Duration)

		// Show step description if available
		if stepResult.Step.Description != "" {
			fmt.Printf("      📝 Description: %s\n", stepResult.Step.Description)
		}

		// Show tool call details
		fmt.Printf("      🔧 Tool: %s\n", stepResult.Step.Tool)

		// Show arguments if provided
		if stepResult.Step.Args != nil && len(stepResult.Step.Args) > 0 { //nolint:staticcheck
			fmt.Printf("      📥 Arguments:\n")
			for key, value := range stepResult.Step.Args {
				// Pretty print complex values
				if valueStr := r.formatValue(value); valueStr != "" {
					fmt.Printf("         • %s: %s\n", key, valueStr)
				}
			}
		}

		// Show timeout if set
		if stepResult.Step.Timeout > 0 {
			fmt.Printf("      ⏱️  Timeout: %v\n", stepResult.Step.Timeout)
		}

		// Show response details
		if stepResult.Response != nil {
			fmt.Printf("      📤 Response:\n")
			responseStr := r.formatResponse(stepResult.Response)
			if responseStr != "" {
				// Indent the response
				indentedResponse := r.indentText(responseStr, "         ")
				fmt.Printf("%s\n", indentedResponse)
			}
		}

		// Show expectations
		if r.hasExpectations(stepResult.Step.Expected) {
			fmt.Printf("      🎯 Expectations:\n")
			fmt.Printf("         • Success: %t\n", stepResult.Step.Expected.Success)
			if len(stepResult.Step.Expected.Contains) > 0 {
				fmt.Printf("         • Contains: %s\n", strings.Join(stepResult.Step.Expected.Contains, ", "))
			}
			if len(stepResult.Step.Expected.ErrorContains) > 0 {
				fmt.Printf("         • Error contains: %s\n", strings.Join(stepResult.Step.Expected.ErrorContains, ", "))
			}
			if len(stepResult.Step.Expected.NotContains) > 0 {
				fmt.Printf("         • Not contains: %s\n", strings.Join(stepResult.Step.Expected.NotContains, ", "))
			}
			if stepResult.Step.Expected.StatusCode > 0 {
				fmt.Printf("         • Status code: %d\n", stepResult.Step.Expected.StatusCode)
			}
			if len(stepResult.Step.Expected.JSONPath) > 0 {
				fmt.Printf("         • JSON path checks: %d\n", len(stepResult.Step.Expected.JSONPath))
			}
		}

		// Show error details
		if stepResult.Error != "" {
			fmt.Printf("      ❌ Error: %s\n", stepResult.Error)
		}

		fmt.Printf("\n")
	}
}

// ReportScenarioResult is called when a scenario completes
func (r *testReporter) ReportScenarioResult(scenarioResult TestScenarioResult) {
	symbol := r.getResultSymbol(scenarioResult.Result)

	// Generate prefix for parallel mode to help identify which scenario the output belongs to
	prefix := ""
	if r.parallelMode {
		prefix = GenerateScenarioPrefix(scenarioResult.Scenario.Name) + " "
	}

	if r.verbose {
		fmt.Printf("%s%s Scenario completed: %s (%v)\n",
			prefix, symbol, scenarioResult.Scenario.Name, scenarioResult.Duration)

		if scenarioResult.Result == ResultSkipped {
			fmt.Printf("%s   ⏭️  Skipped: %s\n", prefix, scenarioResult.Error)
		} else if scenarioResult.Result == ResultPending {
			fmt.Printf("%s   ⏳ Pending: %s\n", prefix, scenarioResult.Error)
		} else if scenarioResult.Error != "" {
			fmt.Printf("%s   ❌ Scenario Error: %s\n", prefix, scenarioResult.Error)
		}

		// Show detailed step summary
		passed := 0
		failed := 0
		errors := 0
		totalSteps := len(scenarioResult.StepResults)

		for _, stepResult := range scenarioResult.StepResults {
			switch stepResult.Result {
			case ResultPassed:
				passed++
			case ResultFailed:
				failed++
			case ResultError:
				errors++
			}
		}

		fmt.Printf("%s   📊 Step Summary: %d total", prefix, totalSteps)
		if passed > 0 {
			fmt.Printf(", %d ✅ passed", passed)
		}
		if failed > 0 {
			fmt.Printf(", %d ❌ failed", failed)
		}
		if errors > 0 {
			fmt.Printf(", %d 💥 errors", errors)
		}
		fmt.Printf("\n")

		// Show failed steps details
		if failed > 0 || errors > 0 {
			fmt.Printf("%s      🔍 Failed Steps:\n", prefix)
			for _, stepResult := range scenarioResult.StepResults {
				if stepResult.Result == ResultFailed || stepResult.Result == ResultError {
					stepSymbol := r.getResultSymbol(stepResult.Result)
					fmt.Printf("%s      %s %s: %s\n", prefix, stepSymbol, stepResult.Step.ID, stepResult.Error)
				}
			}
		}

		// Show instance logs if available and there were failures
		if r.debug && scenarioResult.InstanceLogs != nil {
			// Show logs in debug mode even for successful scenarios
			fmt.Printf("%s   📄 Instance Logs (debug mode):\n", prefix)
			if scenarioResult.InstanceLogs.Stdout != "" {
				stdout := scenarioResult.InstanceLogs.Stdout
				fmt.Printf("%s   📤 STDOUT:\n%s\n", prefix, r.indentText(stdout, prefix+"      "))
			}
			if scenarioResult.InstanceLogs.Stderr != "" {
				stderr := scenarioResult.InstanceLogs.Stderr
				fmt.Printf("%s   📥 STDERR:\n%s\n", prefix, r.indentText(stderr, prefix+"      "))
			}
		} else if (failed > 0 || errors > 0) && scenarioResult.InstanceLogs != nil {
			fmt.Printf("%s   📄 Instance Logs (last execution):\n", prefix)
			if scenarioResult.InstanceLogs.Stdout != "" {
				fmt.Printf("%s   📤 STDOUT (tail):\n", prefix)
				stdout := tailLogs(scenarioResult.InstanceLogs.Stdout, 1500)
				fmt.Printf("%s\n", r.indentText(stdout, prefix+"      "))
			}
			if scenarioResult.InstanceLogs.Stderr != "" {
				fmt.Printf("%s   📥 STDERR (tail):\n", prefix)
				stderr := tailLogs(scenarioResult.InstanceLogs.Stderr, 1500)
				fmt.Printf("%s\n", r.indentText(stderr, prefix+"      "))
			}
		}

		fmt.Printf("\n")
	} else {
		// In parallel mode, print the complete buffered line
		if r.parallelMode {
			r.bufferMutex.Lock()
			bufferedStart, exists := r.scenarioBuffers[scenarioResult.Scenario.Name]
			if exists {
				// Clean up the buffer entry
				delete(r.scenarioBuffers, scenarioResult.Scenario.Name)
			}
			r.bufferMutex.Unlock()

			line := fmt.Sprintf("🎯 %s... %s (%v)", scenarioResult.Scenario.Name, symbol, scenarioResult.Duration)
			if exists {
				line = fmt.Sprintf("%s%s (%v)", bufferedStart, symbol, scenarioResult.Duration)
			}
			// On failure, append the failing step and error so CI logs are
			// diagnosable without re-running with --verbose.
			line += r.failureSummary(scenarioResult)
			fmt.Printf("%s\n", line)
		} else {
			// Sequential mode - just print the result (start was already printed)
			fmt.Printf("%s (%v)%s\n", symbol, scenarioResult.Duration, r.skipSummary(scenarioResult))
		}
	}
}

// skipSummary names the reason a scenario was skipped, so a run where the
// Kubernetes-mode scenarios did not execute says why on the scenario's line.
func (r *testReporter) skipSummary(scenarioResult TestScenarioResult) string {
	if scenarioResult.Result != ResultSkipped || scenarioResult.Error == "" {
		return ""
	}
	return fmt.Sprintf(" -- skipped: %s", scenarioResult.Error)
}

// failureSummary renders a compact multi-line diagnosis of a failed scenario
// for the parallel-mode one-liner: the failing step (id, tool, error), the
// scenario error, and the tail of the instance's own log. Returns "" for
// passing scenarios. Error strings are trimmed generously — a readiness
// timeout carries its diagnosis (missing resources, reason history) at the
// END of the message, and CI logs are the only place this ever surfaces.
func (r *testReporter) failureSummary(scenarioResult TestScenarioResult) string {
	if scenarioResult.Result == ResultPassed {
		return ""
	}
	if scenarioResult.Result == ResultSkipped {
		return r.skipSummary(scenarioResult)
	}
	if scenarioResult.Result == ResultPending && len(scenarioResult.StepResults) == 0 {
		return fmt.Sprintf(" -- pending: %s", scenarioResult.Error)
	}
	var b strings.Builder
	for _, sr := range scenarioResult.StepResults {
		if sr.Result == ResultFailed || sr.Result == ResultError {
			fmt.Fprintf(&b, "\n   ↳ failed step: %s (tool: %s)", sr.Step.ID, sr.Step.Tool)
			if sr.Error != "" {
				fmt.Fprintf(&b, ": %s", r.trimLogs(sr.Error, 1500))
			}
			break
		}
	}
	if scenarioResult.Error != "" {
		fmt.Fprintf(&b, "\n   ↳ scenario error: %s", r.trimLogs(scenarioResult.Error, 1500))
	}
	// The instance's own (timestamped) log tail shows WHERE startup time went
	// — without it a readiness timeout in CI is unattributable, since parallel
	// mode never rendered instance logs at all and the head of a log is just
	// the boot banner. After a stalled call the stderr ends with the goroutine
	// dump SIGQUIT produced; the tail shown is the log before it, the dump is
	// pointed at.
	if logs := scenarioResult.InstanceLogs; logs != nil {
		stderr, dump := splitGoroutineDump(logs.Stderr)
		if tail := tailLogs(stderr, 1500); tail != "" {
			fmt.Fprintf(&b, "\n   ↳ instance stderr tail:\n%s", r.indentText(tail, "      "))
		} else if tail := tailLogs(logs.Stdout, 1500); tail != "" {
			fmt.Fprintf(&b, "\n   ↳ instance stdout tail:\n%s", r.indentText(tail, "      "))
		}
		if dump != "" {
			fmt.Fprintf(&b, "\n   ↳ muster serve goroutine dump: %d goroutines at the end of instance_logs.stderr in the report", strings.Count(dump, "\ngoroutine "))
		}
	}
	if scenarioResult.HarnessGoroutines != "" {
		fmt.Fprintf(&b, "\n   ↳ harness goroutine dump: %d goroutines in harness_goroutines in the report", strings.Count(scenarioResult.HarnessGoroutines, "\ngoroutine ")+1)
	}
	if scenarioResult.HarnessGoroutinesAtOverrun != "" {
		fmt.Fprintf(&b, "\n   ↳ a call outlived its deadline by %s: the harness goroutines while it was blocked are in harness_goroutines_at_overrun in the report", callOverrunGrace)
	}
	return b.String()
}

// goroutineDumpMarker opens the goroutine dump the Go runtime prints to
// stderr on SIGQUIT.
const goroutineDumpMarker = "SIGQUIT: quit"

// splitGoroutineDump separates an instance's stderr into the log and the
// goroutine dump a SIGQUIT appended to it; dump is "" when there is none.
func splitGoroutineDump(stderr string) (log, dump string) {
	idx := strings.Index(stderr, goroutineDumpMarker)
	if idx < 0 {
		return stderr, ""
	}
	return stderr[:idx], stderr[idx:]
}

// tailLogs keeps the LAST maxChars of logs, breaking at a line boundary —
// the end of a log is what explains a stall or crash.
func tailLogs(logs string, maxChars int) string {
	logs = strings.TrimSpace(logs)
	if len(logs) <= maxChars {
		return logs
	}
	tail := logs[len(logs)-maxChars:]
	if idx := strings.Index(tail, "\n"); idx >= 0 && idx < maxChars/2 {
		tail = tail[idx+1:]
	}
	return "... (earlier log truncated)\n" + tail
}

// trimLogs trims logs to a reasonable length for display
func (r *testReporter) trimLogs(logs string, maxChars int) string {
	if len(logs) <= maxChars {
		return logs
	}

	// Try to break at a reasonable line boundary
	truncated := logs[:maxChars]
	lastNewline := strings.LastIndex(truncated, "\n")
	if lastNewline > maxChars/2 {
		truncated = logs[:lastNewline]
	}

	return truncated + "\n... (truncated, see full report for complete logs)"
}

// indentText adds indentation to each line of text
func (r *testReporter) indentText(text string, indent string) string {
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	var indented []string
	for _, line := range lines {
		indented = append(indented, indent+line)
	}
	return strings.Join(indented, "\n")
}

// formatValue formats a value for display in arguments
func (r *testReporter) formatValue(value interface{}) string {
	if value == nil {
		return "null"
	}

	switch v := value.(type) {
	case string:
		return fmt.Sprintf("\"%s\"", v)
	case bool, int, int64, float64:
		return fmt.Sprintf("%v", v)
	case map[string]interface{}, []interface{}:
		if jsonBytes, err := json.Marshal(v); err == nil {
			return string(jsonBytes)
		}
		return fmt.Sprintf("%v", v)
	default:
		return fmt.Sprintf("%v", v)
	}
}

// hasExpectations checks if a TestExpectation has any meaningful values set
func (r *testReporter) hasExpectations(expected TestExpectation) bool {
	return len(expected.Contains) > 0 ||
		len(expected.ErrorContains) > 0 ||
		len(expected.NotContains) > 0 ||
		len(expected.JSONPath) > 0 ||
		expected.StatusCode > 0 ||
		!expected.Success // Show if expecting failure
}

// ReportSuiteResult is called when all tests complete
func (r *testReporter) ReportSuiteResult(suiteResult TestSuiteResult) {
	fmt.Printf("\n🏁 Test Suite Complete\n")
	fmt.Printf("⏱️  Duration: %v\n", suiteResult.Duration)
	fmt.Printf("📊 Results:\n")
	fmt.Printf("   ✅ Passed: %d\n", suiteResult.PassedScenarios)

	if suiteResult.FailedScenarios > 0 {
		fmt.Printf("   ❌ Failed: %d\n", suiteResult.FailedScenarios)
	}

	if suiteResult.ErrorScenarios > 0 {
		fmt.Printf("   💥 Errors: %d\n", suiteResult.ErrorScenarios)
	}

	if suiteResult.SkippedScenarios > 0 {
		fmt.Printf("   ⏭️  Skipped: %d\n", suiteResult.SkippedScenarios)
	}

	if suiteResult.PendingScenarios > 0 {
		fmt.Printf("   ⏳ Pending: %d\n", suiteResult.PendingScenarios)
	}

	fmt.Printf("   📈 Total: %d\n", suiteResult.TotalScenarios)

	// Calculate success rate
	// Over the scenarios that ran to a verdict: a skipped or pending one is
	// neither a success nor a failure.
	successRate := 0.0
	if judged := suiteResult.PassedScenarios + suiteResult.FailedScenarios + suiteResult.ErrorScenarios; judged > 0 {
		successRate = float64(suiteResult.PassedScenarios) / float64(judged) * 100
	}
	fmt.Printf("   📏 Success Rate: %.1f%%\n", successRate)

	// Overall result
	if suiteResult.FailedScenarios == 0 && suiteResult.ErrorScenarios == 0 {
		fmt.Printf("\n🎉 All tests passed!\n")
	} else {
		fmt.Printf("\n💔 Some tests failed\n")
	}

	// Save detailed report if requested
	if r.reportPath != "" {
		if err := r.saveDetailedReport(suiteResult); err != nil {
			fmt.Printf("⚠️  Failed to save detailed report: %v\n", err)
		} else {
			fmt.Printf("📄 Detailed report saved to: %s\n", r.reportPath)
		}
	}
}

// saveDetailedReport saves a detailed JSON report to file
func (r *testReporter) saveDetailedReport(suiteResult TestSuiteResult) error {
	// Create report directory if it doesn't exist
	if err := os.MkdirAll(r.reportPath, 0755); err != nil { //nolint:gosec
		return fmt.Errorf("failed to create report directory: %w", err)
	}

	// Generate filename with timestamp
	timestamp := time.Now().Format("20060102-150405")
	filename := fmt.Sprintf("muster-test-report-%s.json", timestamp)
	fullPath := fmt.Sprintf("%s/%s", r.reportPath, filename)

	// Convert to JSON
	jsonData, err := json.MarshalIndent(suiteResult, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal report to JSON: %w", err)
	}

	// Write to file
	if err := os.WriteFile(fullPath, jsonData, 0644); err != nil { //nolint:gosec
		return fmt.Errorf("failed to write report file: %w", err)
	}

	return nil
}

// getResultSymbol returns an appropriate symbol for the test result
func (r *testReporter) getResultSymbol(result TestResult) string {
	switch result {
	case ResultPassed:
		return "✅"
	case ResultFailed:
		return "❌"
	case ResultSkipped:
		return "⏭️"
	case ResultPending:
		return "⏳"
	case ResultError:
		return "💥"
	default:
		return "❓"
	}
}

// formatResponse formats response data for display
func (r *testReporter) formatResponse(response interface{}) string {
	if response == nil {
		return ""
	}

	// Try to extract meaningful content from MCP response structures
	if extractedContent := r.extractMCPContent(response); extractedContent != "" {
		return extractedContent
	}

	// Try to format as JSON if it's a map or slice
	switch v := response.(type) {
	case map[string]interface{}, []interface{}:
		if jsonBytes, err := json.MarshalIndent(v, "", "  "); err == nil {
			return string(jsonBytes)
		}
	}

	// Fallback to string representation
	responseStr := fmt.Sprintf("%v", response)

	// Truncate very long responses
	const maxLength = 200
	if len(responseStr) > maxLength {
		return responseStr[:maxLength] + "..."
	}

	return responseStr
}

// extractMCPContent tries to extract meaningful content from MCP response structures
func (r *testReporter) extractMCPContent(response interface{}) string {
	// Convert to string to analyze the structure
	responseStr := fmt.Sprintf("%+v", response)

	// Try to extract JSON content from MCP text responses
	// Look for patterns like: text {"key":"value"}
	if strings.Contains(responseStr, "text ") {
		// Find all JSON-like content after "text "
		var jsonContents []string

		// Split by "text " and process each part
		parts := strings.Split(responseStr, "text ")
		for i := 1; i < len(parts); i++ { // Skip first part before "text "
			part := parts[i]

			// Find potential JSON content
			if jsonStart := strings.Index(part, "{"); jsonStart != -1 {
				// Find the matching closing brace
				braceCount := 0
				var jsonEnd int
				for j, char := range part[jsonStart:] {
					if char == '{' {
						braceCount++
					} else if char == '}' {
						braceCount--
						if braceCount == 0 {
							jsonEnd = jsonStart + j + 1
							break
						}
					}
				}

				if jsonEnd > jsonStart {
					jsonCandidate := part[jsonStart:jsonEnd]
					// Try to parse as JSON to validate
					var jsonData interface{}
					if err := json.Unmarshal([]byte(jsonCandidate), &jsonData); err == nil {
						// Pretty print the JSON
						if prettyJson, err := json.MarshalIndent(jsonData, "", "  "); err == nil {
							jsonContents = append(jsonContents, string(prettyJson))
						} else {
							jsonContents = append(jsonContents, jsonCandidate)
						}
					}
				}
			}
		}

		if len(jsonContents) > 0 {
			if len(jsonContents) == 1 {
				return jsonContents[0]
			}
			return strings.Join(jsonContents, "\n---\n")
		}
	}

	// Try to extract other structured content
	if strings.Contains(responseStr, "IsError:true") || strings.Contains(responseStr, "isError:true") {
		// This is an error response, try to extract error text
		if errorText := r.extractErrorText(responseStr); errorText != "" {
			return "❌ Error: " + errorText
		}
	}

	// Look for simple text content patterns
	if textContent := r.extractSimpleText(responseStr); textContent != "" {
		return textContent
	}

	return ""
}

// extractErrorText extracts error messages from response strings
func (r *testReporter) extractErrorText(responseStr string) string {
	// Look for common error patterns
	patterns := []string{
		"text ",
		"error:",
		"Error:",
		"message:",
		"Message:",
	}

	for _, pattern := range patterns {
		if idx := strings.Index(responseStr, pattern); idx != -1 {
			afterPattern := responseStr[idx+len(pattern):]
			// Extract until next structural element
			endPatterns := []string{"}", "]", "IsError:", "Content:"}
			endIdx := len(afterPattern)
			for _, endPattern := range endPatterns {
				if pos := strings.Index(afterPattern, endPattern); pos != -1 && pos < endIdx {
					endIdx = pos
				}
			}

			extracted := strings.TrimSpace(afterPattern[:endIdx])
			if extracted != "" {
				return extracted
			}
		}
	}

	return ""
}

// extractSimpleText extracts simple text content from structured responses
func (r *testReporter) extractSimpleText(responseStr string) string {
	// Look for text content that's not JSON
	if idx := strings.Index(responseStr, "text "); idx != -1 {
		afterText := responseStr[idx+5:] // Skip "text "

		// If it doesn't start with {, it might be simple text
		if !strings.HasPrefix(strings.TrimSpace(afterText), "{") {
			// Extract until next structural element
			endPatterns := []string{"}", "]", " IsError:", " Content:"}
			endIdx := len(afterText)
			for _, endPattern := range endPatterns {
				if pos := strings.Index(afterText, endPattern); pos != -1 && pos < endIdx {
					endIdx = pos
				}
			}

			extracted := strings.TrimSpace(afterText[:endIdx])
			if extracted != "" && !strings.HasPrefix(extracted, "&") {
				return extracted
			}
		}
	}

	return ""
}

// stringOrDefault returns the string if not empty, otherwise returns the default
func (r *testReporter) stringOrDefault(s, defaultValue string) string {
	if s == "" {
		return defaultValue
	}
	return s
}
