package testing

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv" // Added for strconv.Atoi
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

// testRunner implements the TestRunner interface
// defaultStartupParallel bounds how many scenarios may be in their
// instance-startup phase (CreateInstance + WaitForReady) at the same time.
// Starting all --parallel instances at t=0 is the measured mechanism behind
// the intermittent CI readiness timeouts of giantswarm/muster#1101: a herd of
// 50 cold-starting Go processes is fine on >=4 dedicated cores (suite in ~4s)
// but produces 15s+ readiness stragglers and scenario-timeout kills at the
// 1-2 effective cores a contended CI container actually delivers. Eight is
// measured to hold 10/10 clean at 2 effective cores (half a CI large's
// nominal 4 vCPUs) where sixteen still failed 1 run in 8; the cost is ~4s of
// startup serialization on an unconstrained 24-core box (pass a negative
// --startup-parallel to disable). A fixed constant is deliberate: containers
// on shares-based CI report the HOST's core count, so any NumCPU-derived
// bound would silently disable itself exactly where it matters. Steady-state
// scenario parallelism is unaffected.
const defaultStartupParallel = 8

type testRunner struct {
	client          MCPTestClient
	loader          TestScenarioLoader
	reporter        TestReporter
	instanceManager MusterInstanceManager
	debug           bool
	logger          TestLogger

	// startupSem, when non-nil, is the counting semaphore implementing the
	// startup bound above. Sized once per Run from the configuration.
	startupSem chan struct{}
}

// NewTestRunnerWithLogger creates a new test runner with custom logger
func NewTestRunnerWithLogger(client MCPTestClient, loader TestScenarioLoader, reporter TestReporter, instanceManager MusterInstanceManager, debug bool, logger TestLogger) TestRunner {
	return &testRunner{
		client:          client,
		loader:          loader,
		reporter:        reporter,
		instanceManager: instanceManager,
		debug:           debug,
		logger:          logger,
	}
}

// Run executes test scenarios according to the configuration
func (r *testRunner) Run(ctx context.Context, config TestConfiguration, scenarios []TestScenario) (*TestSuiteResult, error) {
	// Create the test suite result
	result := &TestSuiteResult{
		StartTime:       time.Now(),
		TotalScenarios:  len(scenarios),
		ScenarioResults: make([]TestScenarioResult, 0, len(scenarios)),
		Configuration:   config,
	}

	// Name the serve binary in the run header: a run served by another muster
	// than the one under test fails in ways nothing else explains.
	if serveBinary, err := r.instanceManager.ServeBinary(); err == nil {
		config.ServeBinary = &serveBinary
		result.Configuration = config
	}

	// Report test start
	r.reporter.ReportStart(config)

	// Filter scenarios based on configuration
	filteredScenarios := r.loader.FilterScenarios(scenarios, config)
	result.TotalScenarios = len(filteredScenarios)

	// Check if a specific scenario was requested but not found
	if len(filteredScenarios) == 0 && config.Scenario != "" {
		// Get available scenario names for helpful error message
		var availableScenarios []string
		for _, scenario := range scenarios {
			availableScenarios = append(availableScenarios, scenario.Name)
		}

		// Check if the user accidentally added .yaml extension
		scenarioWithoutExt := strings.TrimSuffix(config.Scenario, ".yaml")
		scenarioWithoutExt = strings.TrimSuffix(scenarioWithoutExt, ".yml")

		// Check if the scenario exists without the extension
		var suggestions []string
		for _, name := range availableScenarios {
			if name == scenarioWithoutExt {
				suggestions = append(suggestions, fmt.Sprintf("Did you mean '%s' instead of '%s'?", name, config.Scenario))
			}
		}

		// If no direct match, look for similar names
		if len(suggestions) == 0 {
			for _, name := range availableScenarios {
				if strings.Contains(name, scenarioWithoutExt) || strings.Contains(scenarioWithoutExt, name) {
					suggestions = append(suggestions, name)
				}
			}
		}

		errorMsg := fmt.Sprintf("scenario '%s' not found", config.Scenario)
		if len(suggestions) > 0 {
			if len(suggestions) == 1 && strings.HasPrefix(suggestions[0], "Did you mean") {
				errorMsg += fmt.Sprintf("\n%s", suggestions[0])
			} else {
				errorMsg += "\n\nSimilar scenarios found:\n"
				for _, suggestion := range suggestions {
					errorMsg += fmt.Sprintf("  • %s\n", suggestion)
				}
			}
		} else {
			errorMsg += "\n\nAvailable scenarios:\n"
			for _, name := range availableScenarios {
				errorMsg += fmt.Sprintf("  • %s\n", name)
			}
		}

		return result, fmt.Errorf("%s", errorMsg)
	}

	if len(filteredScenarios) == 0 {
		r.reporter.ReportSuiteResult(*result)
		return result, nil
	}

	// Bound concurrent instance startups (see defaultStartupParallel). Zero
	// means "use the default"; a negative value disables the bound.
	startupParallel := config.StartupParallel
	if startupParallel == 0 {
		startupParallel = defaultStartupParallel
	}
	r.startupSem = nil
	if startupParallel > 0 && config.Parallel > startupParallel {
		r.startupSem = make(chan struct{}, startupParallel)
	}

	// Execute scenarios based on parallel configuration
	// Each scenario now manages its own muster instance
	if config.Parallel <= 1 {
		// Sequential execution
		r.reporter.SetParallelMode(false)
		for _, scenario := range filteredScenarios {
			scenarioResult := r.runScenario(ctx, scenario, config)
			result.ScenarioResults = append(result.ScenarioResults, scenarioResult)

			// Update counters
			r.updateCounters(result, scenarioResult)

			// Report individual scenario result
			r.reporter.ReportScenarioResult(scenarioResult)

			// Check fail-fast
			if config.FailFast && scenarioResult.Result == ResultFailed {
				break
			}
		}
	} else {
		// Parallel execution
		r.reporter.SetParallelMode(true)
		results := r.runScenariosParallel(ctx, filteredScenarios, config, result)
		result.ScenarioResults = results
	}

	// Finalize result
	result.EndTime = time.Now()
	result.Duration = result.EndTime.Sub(result.StartTime)

	// Report final suite result
	r.reporter.ReportSuiteResult(*result)

	return result, nil
}

// runScenariosParallel executes scenarios in parallel with a worker pool
// Each scenario gets its own muster instance
func (r *testRunner) runScenariosParallel(ctx context.Context, scenarios []TestScenario, config TestConfiguration, suiteResult *TestSuiteResult) []TestScenarioResult {
	// Create channels
	scenarioChan := make(chan TestScenario, len(scenarios))
	resultChan := make(chan TestScenarioResult, len(scenarios))

	// Send scenarios to channel
	for _, scenario := range scenarios {
		scenarioChan <- scenario
	}
	close(scenarioChan)

	// Create worker pool
	var wg sync.WaitGroup
	numWorkers := config.Parallel
	if numWorkers > len(scenarios) {
		numWorkers = len(scenarios)
	}

	// Start workers
	for i := 0; i < numWorkers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()

			for scenario := range scenarioChan {
				if r.debug {
					r.logger.Debug("🔄 Worker %d executing scenario: %s\n", workerID, scenario.Name)
				}

				// Each worker runs scenario with its own muster instance
				scenarioResult := r.runScenario(ctx, scenario, config)
				resultChan <- scenarioResult
			}
		}(i)
	}

	// Wait for all workers to complete
	go func() {
		wg.Wait()
		close(resultChan)
	}()

	// Collect results and handle fail-fast in main thread
	var results []TestScenarioResult
	expectedResults := len(scenarios)

	for result := range resultChan {
		results = append(results, result)

		// 🚀 REAL-TIME: Report result immediately as it comes in
		r.updateCounters(suiteResult, result)
		r.reporter.ReportScenarioResult(result)

		// Handle fail-fast by breaking out of collection loop
		// This allows workers to finish naturally without deadlocking
		if config.FailFast && result.Result == ResultFailed {
			if r.debug {
				r.logger.Debug("🛑 Fail-fast triggered by scenario: %s\n", result.Scenario.Name)
			}
			break
		}
	}

	// If we broke early due to fail-fast, continue collecting remaining results
	// but don't process them (just let workers finish cleanly)
	if len(results) < expectedResults {
		for result := range resultChan {
			// Collect remaining results but don't report them in fail-fast mode
			results = append(results, result)
			if r.debug {
				r.logger.Debug("📋 Collected remaining result: %s (not reported due to fail-fast)\n", result.Scenario.Name)
			}
		}
	}

	return results
}

// collectInstanceLogs collects logs from an muster instance and stores them in the result
func (r *testRunner) collectInstanceLogs(instance *MusterInstance, result *TestScenarioResult) {
	if instance == nil {
		return
	}

	// Get the managed process to collect logs
	if manager, ok := r.instanceManager.(*musterInstanceManager); ok {
		// Every replica's logs so far, without closing the captures yet
		// (DestroyInstance does that).
		if logs := manager.InstanceLogsNow(instance); logs != nil {
			instance.Logs = logs
			result.InstanceLogs = instance.Logs
			if r.debug {
				r.logger.Debug("📋 Collected instance logs for result: stdout=%d chars, stderr=%d chars\n",
					len(instance.Logs.Stdout), len(instance.Logs.Stderr))
			}
		}
	}
}

// executeScenario executes a single test scenario with template variable
// support; runScenario decides first whether a pending scenario runs.
func (r *testRunner) executeScenario(ctx context.Context, scenario TestScenario, config TestConfiguration) TestScenarioResult {
	result := TestScenarioResult{
		Scenario:    scenario,
		StartTime:   time.Now(),
		StepResults: make([]TestStepResult, 0, len(scenario.Steps)),
		Result:      ResultPassed,
	}

	// Report scenario start
	r.reporter.ReportScenarioStart(scenario)

	// Create a prefixed logger for this scenario when running in parallel with verbose/debug
	// This helps distinguish which log messages belong to which scenario
	logger := r.logger
	if config.Parallel > 1 && (r.debug || logger.IsVerboseEnabled()) {
		prefix := GenerateScenarioPrefix(scenario.Name)
		logger = NewPrefixedLogger(r.logger, prefix)
	}

	// A scenario whose mode this process cannot provide is reported as
	// skipped with the reason -- never as passed, and not as an error either:
	// the Kubernetes-mode scenarios run where the k8senv binaries are
	// (the test-envtest CI job) and are skipped everywhere else. The same
	// goes for the scenarios that need Postgres.
	reason := modeUnavailableReason(scenario)
	if reason == "" {
		reason = r.postgresUnavailableReason(scenario)
	}
	if manager, ok := r.instanceManager.(*musterInstanceManager); ok && reason == "" {
		reason = manager.upgradeUnavailableReason(scenario.PreConfiguration)
	}
	if reason != "" {
		result.Result = ResultSkipped
		result.Error = reason
		result.EndTime = time.Now()
		result.Duration = result.EndTime.Sub(result.StartTime)
		return result
	}

	// Create scenario context for template variable support
	scenarioContext := NewScenarioContext()

	// Take a startup slot BEFORE the scenario timeout starts ticking: a
	// scenario queued behind other startups must not burn its step budget
	// waiting, or slow startups get killed mid-boot by their own timeout.
	releaseStartup := func() {}
	if r.startupSem != nil {
		select {
		case r.startupSem <- struct{}{}:
			var once sync.Once
			releaseStartup = func() { once.Do(func() { <-r.startupSem }) }
		case <-ctx.Done():
			result.Result = ResultError
			result.Error = "test run canceled while waiting for an instance startup slot"
			result.EndTime = time.Now()
			result.Duration = result.EndTime.Sub(result.StartTime)
			return result
		}
	}
	defer releaseStartup()

	// Apply scenario timeout if specified
	scenarioCtx := ctx
	if scenario.Timeout > 0 {
		var cancel context.CancelFunc
		scenarioCtx, cancel = context.WithTimeout(ctx, scenario.Timeout)
		defer cancel()
	}
	// Every client the scenario connects asks for its protocol version.
	scenarioCtx = WithClientProtocolVersion(scenarioCtx, scenario.ProtocolVersion)

	// Create and start muster instance for this scenario
	var instance *MusterInstance
	var err error

	if r.debug {
		logger.Debug("🏗️  Creating muster instance for scenario: %s\n", scenario.Name)
	}

	instance, err = r.instanceManager.CreateInstance(scenarioCtx, scenario.Name, scenario.PreConfiguration, logger)
	if err != nil {
		result.Result = ResultError
		result.Error = fmt.Sprintf("failed to create muster instance: %v", err)
		result.EndTime = time.Now()
		result.Duration = result.EndTime.Sub(result.StartTime)

		r.collectInstanceLogs(instance, &result)

		return result
	}

	if r.debug {
		logger.Debug("✅ Created muster instance %s (port: %d)\n", instance.ID, instance.Port)
	}
	// The names of the scenario's database and roles, for {{ .postgres.* }}.
	r.storePostgresNames(scenarioContext, instance)

	// Ensure cleanup of instance
	defer func() {
		if instance != nil {
			overrunDumps.Delete(instance.Endpoint)
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			if err := r.instanceManager.DestroyInstance(cleanupCtx, instance, logger); err != nil {
				if r.debug {
					logger.Debug("⚠️  Failed to destroy muster instance %s: %v\n", instance.ID, err)
				}
			} else {
				// Final log storage - may have been updated during destruction
				if instance.Logs != nil && result.InstanceLogs == nil {
					result.InstanceLogs = instance.Logs
				}
				if r.debug {
					logger.Debug("✅ Cleanup complete for muster instance %s\n", instance.ID)
				}
			}
		}
	}()

	// Wait for instance to be ready
	if err := r.instanceManager.WaitForReady(scenarioCtx, instance, logger); err != nil {
		result.Result = ResultError
		result.Error = fmt.Sprintf("muster instance not ready: %v", err)
		result.EndTime = time.Now()
		result.Duration = result.EndTime.Sub(result.StartTime)

		r.collectInstanceLogs(instance, &result)

		return result
	}

	// Startup is done — hand the slot to the next queued scenario. Step
	// execution runs at full --parallel width.
	releaseStartup()

	// Create isolated MCP client for this scenario
	// This ensures each parallel scenario has its own client and context
	scenarioClient := NewMCPTestClientWithLogger(r.debug, logger)

	// Connect the isolated MCP client to this specific instance
	// Use authenticated connection if muster's OAuth server is enabled
	var connectErr error
	if instance.MusterOAuthAccessToken != "" {
		if r.debug {
			logger.Debug("🔐 Connecting with OAuth token (muster OAuth server enabled)\n")
		}
		connectErr = scenarioClient.ConnectWithAuth(scenarioCtx, instance.Endpoint, instance.MusterOAuthAccessToken)
	} else {
		connectErr = scenarioClient.Connect(scenarioCtx, instance.Endpoint)
	}
	if connectErr != nil {
		result.Result = ResultError
		result.Error = fmt.Sprintf("failed to connect to muster instance: %v", connectErr)
		result.EndTime = time.Now()
		result.Duration = result.EndTime.Sub(result.StartTime)

		r.collectInstanceLogs(instance, &result)

		return result
	}

	// Ensure isolated MCP client is closed properly
	defer func() {
		if r.debug {
			logger.Debug("🔌 Closing isolated MCP client connection to %s\n", instance.Endpoint)
		}

		// Close with timeout to avoid hanging
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer closeCancel()

		done := make(chan struct{})
		go func() {
			_ = scenarioClient.Close()
			close(done)
		}()

		// Waiting on done is the actual synchronization: scenarioClient.Close()
		// closes the connection synchronously, so once done is signaled the
		// teardown is complete. No blind delay is needed afterwards.
		select {
		case <-done:
			if r.debug {
				logger.Debug("✅ Isolated MCP client closed successfully\n")
			}
		case <-closeCtx.Done():
			if r.debug {
				logger.Debug("⏰ Isolated MCP client close timeout - connection may have been reset\n")
			}
		}
	}()

	if r.debug {
		logger.Debug("✅ Connected isolated MCP client to muster instance %s at %s\n", instance.ID, instance.Endpoint)
	}

	// Create test tools handler for this scenario
	testToolsHandler := NewTestToolsHandler(r.instanceManager, instance, r.debug, logger)

	// Pass the MCP client to the test tools handler so it can call authenticate tools
	testToolsHandler.SetMCPClient(scenarioClient)

	// Ensure cleanup of additional user clients created during multi-user testing
	defer func() {
		if testToolsHandler != nil {
			testToolsHandler.CloseAllUserClients()
		}
	}()

	// Execute steps using the isolated client
	// Set when a stalled step had the instance stopped for its goroutine
	// dump: that exit is the harness's doing, not a death mid-scenario.
	instanceStoppedForDump := false
	for _, step := range scenario.Steps {
		stepResult := r.runStepWithTestTools(scenarioCtx, step, config, scenarioClient, scenarioContext, testToolsHandler, logger)
		result.StepResults = append(result.StepResults, stepResult)

		// Report step result
		r.reporter.ReportStepResult(stepResult)

		// Check if step failed
		if stepResult.Result == ResultFailed || stepResult.Result == ResultError {
			result.Result = stepResult.Result
			result.Error = stepResult.Error
			if stepResult.Stalled {
				instanceStoppedForDump = r.captureStallDiagnostics(instance, &result, logger)
			}
			break
		}
	}

	// Execute cleanup steps regardless of main scenario outcome using the isolated client
	if len(scenario.Cleanup) > 0 {
		for _, cleanupStep := range scenario.Cleanup {
			stepResult := r.runStepWithTestTools(scenarioCtx, cleanupStep, config, scenarioClient, scenarioContext, testToolsHandler, logger)
			result.StepResults = append(result.StepResults, stepResult)
			r.reporter.ReportStepResult(stepResult)

			// Cleanup step failures should also fail the scenario
			if stepResult.Result == ResultFailed || stepResult.Result == ResultError {
				// Only update if the scenario hasn't already failed
				if result.Result == ResultPassed {
					result.Result = stepResult.Result
					result.Error = stepResult.Error
				}
			}
		}
	}

	// Finalize result - collect instance logs before ending
	result.EndTime = time.Now()
	result.Duration = result.EndTime.Sub(result.StartTime)

	// A failing step against a dead instance is a different bug class than a
	// failing step against a live one. Surface an unexpected instance death
	// prominently so CI failures are diagnosable from the summary line alone.
	if result.Result != ResultPassed && !instanceStoppedForDump {
		if exited, waitErr := r.instanceManager.InstanceExitStatus(instance); exited {
			death := fmt.Sprintf("muster instance process died mid-scenario (wait result: %v)", waitErr)
			if result.Error != "" {
				result.Error = death + "; " + result.Error
			} else {
				result.Error = death
			}
		}
	}

	// Collect instance logs by triggering the destroy process early
	// The defer cleanup will handle the actual cleanup, but we need logs now
	r.collectInstanceLogs(instance, &result)

	// Instance-log expectations describe the whole run, so they are evaluated
	// last. A step failure is the more specific diagnosis when both hold, and
	// keeps its place at the front of the error.
	if scenario.InstanceLogs != nil {
		r.awaitInstanceLogs(scenarioCtx, scenario.InstanceLogs, instance, &result)
		if err := validateInstanceLogs(scenario.InstanceLogs, result.InstanceLogs, r.issuedCredentials(scenario.InstanceLogs, instance)); err != nil {
			if result.Result == ResultPassed {
				result.Result = ResultFailed
				result.Error = err.Error()
			} else {
				result.Error += "; " + err.Error()
			}
		}
	}

	return result
}

// modeUnavailableReason reports why the scenario's mode cannot run in this
// process, or "" when it can. Only Kubernetes mode has a precondition: the
// k8senv control plane and its binaries.
func modeUnavailableReason(scenario TestScenario) string {
	if instanceMode(scenario.PreConfiguration) != ModeKubernetes {
		return ""
	}
	return kubernetesModeUnavailableReason()
}

// instanceLogMatchContextLimit caps how much of the line preceding a forbidden
// match validateInstanceLogs quotes back.
const instanceLogMatchContextLimit = 160

// instanceLogsSettle bounds how long awaitInstanceLogs keeps reading a live
// instance's logs; instanceLogsPoll is the pause between two reads.
const (
	instanceLogsSettle = 10 * time.Second
	instanceLogsPoll   = 20 * time.Millisecond
)

// awaitInstanceLogs re-reads the instance's logs into result until no
// instance_logs expectation is pending (see instanceLogsPending), the
// instance_logs settle time passes or ctx ends.
//
// The last step's answer is not the end of what a scenario asserts on: work a
// call started in the background -- the core catalogue's age-triggered
// rebuild -- logs after the call answered, and every line reaches the capture
// through a pipe the harness drains asynchronously. Read at once, such a line
// is missing on a loaded machine. The wait costs nothing when the logs are
// complete and at most the settle time when an expectation fails.
func (r *testRunner) awaitInstanceLogs(ctx context.Context, expected *InstanceLogExpectation, instance *MusterInstance, result *TestScenarioResult) {
	deadline := time.Now().Add(instanceLogsSettle)
	for instanceLogsPending(expected, result.InstanceLogs) && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(instanceLogsPoll):
		}
		r.collectInstanceLogs(instance, result)
	}
}

// instanceLogsPending reports whether an expectation that more output can
// still satisfy is unmet: a contains substring not logged yet, an occurrences
// count not reached yet. A not_contains hit or a count already exceeded is
// final -- logs only grow -- and is left to validateInstanceLogs.
func instanceLogsPending(expected *InstanceLogExpectation, logs *InstanceLogs) bool {
	if expected == nil || logs == nil {
		return false
	}
	out := logs.output()
	for _, want := range expected.Contains {
		if !strings.Contains(out, want) {
			return true
		}
	}
	lines := strings.Split(out, "\n")
	for want, count := range expected.Occurrences {
		if linesContaining(lines, want) < count {
			return true
		}
	}
	return false
}

// validateInstanceLogs evaluates a scenario's instance_logs expectations against
// the captured serve output.
//
// A not_contains or not_matches hit is reported by line number and the text of
// that line up to the match -- never the match itself or what follows it. The typical use is
// asserting that a credential never reached the logs, and a failure report that
// echoed the credential into the CI output would defeat the point.
//
// issued are the credentials not_contains_issued_credentials checks for; a hit
// is reported by line number and the text before it, never by the value.
func validateInstanceLogs(expected *InstanceLogExpectation, logs *InstanceLogs, issued []string) error {
	if expected == nil {
		return nil
	}
	if logs == nil {
		return fmt.Errorf("instance_logs expectations declared but no instance logs were captured")
	}
	out := logs.output()
	lines := strings.Split(out, "\n")

	var problems []string
	for _, want := range expected.Contains {
		if !strings.Contains(out, want) {
			problems = append(problems, fmt.Sprintf("instance logs do not contain %q", want))
		}
	}
	for _, forbidden := range expected.NotContains {
		idx := strings.Index(out, forbidden)
		if idx < 0 {
			continue
		}
		line, prefix := matchContext(out, idx)
		problems = append(problems, fmt.Sprintf("instance logs contain forbidden %q on %d line(s), first at line %d (line starts: %q)", forbidden, linesContaining(lines, forbidden), line, prefix))
	}
	for _, pattern := range expected.NotMatches {
		re, err := regexp.Compile(pattern)
		if err != nil {
			problems = append(problems, fmt.Sprintf("instance_logs.not_matches %q: %v", pattern, err))
			continue
		}
		loc := re.FindStringIndex(out)
		if loc == nil {
			continue
		}
		line, prefix := matchContext(out, loc[0])
		problems = append(problems, fmt.Sprintf("instance logs match forbidden %q on %d line(s), first at line %d (line starts: %q)", pattern, linesMatching(lines, re), line, prefix))
	}
	if expected.NotContainsIssuedCredentials {
		if len(issued) == 0 {
			problems = append(problems, "not_contains_issued_credentials is set but the scenario issued no credential to check for")
		}
		hitLines := map[int]bool{}
		firstIdx := -1
		for _, credential := range issued {
			for offset := 0; ; {
				idx := strings.Index(out[offset:], credential)
				if idx < 0 {
					break
				}
				idx += offset
				line, _ := matchContext(out, idx)
				hitLines[line] = true
				if firstIdx < 0 || idx < firstIdx {
					firstIdx = idx
				}
				offset = idx + len(credential)
			}
		}
		if firstIdx >= 0 {
			line, prefix := matchContext(out, firstIdx)
			problems = append(problems, fmt.Sprintf("instance logs contain an issued credential on %d line(s), first at line %d (line starts: %q)", len(hitLines), line, prefix))
		}
	}
	// Sorted so a report with several misses reads the same on every run.
	for _, want := range slices.Sorted(maps.Keys(expected.Occurrences)) {
		if got := linesContaining(lines, want); got != expected.Occurrences[want] {
			problems = append(problems, fmt.Sprintf("instance logs contain %q on %d line(s), want exactly %d", want, got, expected.Occurrences[want]))
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("%s", strings.Join(problems, "; "))
}

// output is the combined stdout and stderr the instance_logs expectations are
// evaluated against.
func (l *InstanceLogs) output() string {
	return l.Stdout + "\n" + l.Stderr
}

// matchContext returns the line number of the match at idx and the text of
// that line up to the match, cut to instanceLogMatchContextLimit.
func matchContext(out string, idx int) (int, string) {
	line := 1 + strings.Count(out[:idx], "\n")
	lineStart := strings.LastIndex(out[:idx], "\n") + 1
	prefix := out[lineStart:idx]
	if len(prefix) > instanceLogMatchContextLimit {
		prefix = prefix[:instanceLogMatchContextLimit] + "..."
	}
	return line, prefix
}

// linesMatching counts the lines re matches.
func linesMatching(lines []string, re *regexp.Regexp) int {
	n := 0
	for _, l := range lines {
		if re.MatchString(l) {
			n++
		}
	}
	return n
}

// linesContaining counts the lines that contain substring.
func linesContaining(lines []string, substring string) int {
	n := 0
	for _, l := range lines {
		if strings.Contains(l, substring) {
			n++
		}
	}
	return n
}

// runStep executes a single test step using the specified MCP client with template variable support
func (r *testRunner) runStep(ctx context.Context, step TestStep, config TestConfiguration, client MCPTestClient, scenarioContext *ScenarioContext, logger TestLogger) TestStepResult {
	result := TestStepResult{
		Step:      step,
		StartTime: time.Now(),
		Result:    ResultPassed,
	}

	// Apply step timeout if specified
	stepCtx := ctx
	if step.Timeout > 0 {
		var cancel context.CancelFunc
		stepCtx, cancel = context.WithTimeout(ctx, step.Timeout)
		defer cancel()
	}
	// The step's HTTP headers ride in its context; the client's header func
	// sends them on exactly this step's requests (wait_for_state polls
	// included), so per-request evaluation can be proven on one session.
	stepCtx = WithRequestHeaders(stepCtx, step.Headers)
	stepCtx = WithElicitationAnswer(stepCtx, step.Elicitation)

	// Resolve template variables in step arguments if scenario context is available
	resolvedArgs := step.Args
	if scenarioContext != nil {
		processor := NewTemplateProcessor(scenarioContext)

		var err error
		resolvedArgs, err = processor.ResolveArgs(step.Args)
		if err != nil {
			result.Result = ResultError
			result.Error = fmt.Sprintf("template resolution failed: %v", err)
			result.EndTime = time.Now()
			result.Duration = result.EndTime.Sub(result.StartTime)
			return result
		}

		if r.debug {
			logger.Debug("🔧 Step %s: Template resolution completed\n", step.ID)
		}
	}

	// Execute the tool call with resolved arguments
	response, err := client.CallTool(stepCtx, step.Tool, resolvedArgs)

	// Store response (even if there's an error)
	result.Response = response
	result.EndTime = time.Now()
	result.Duration = result.EndTime.Sub(result.StartTime)

	// Validate expectations (always check, even with errors - they might be expected)
	met, stalledPoll := r.validateExpectationsWithClient(stepCtx, step.Expected, response, err, client, step.Tool, resolvedArgs, logger)
	if !met {
		if err != nil {
			result.Result = ResultError
			result.Error = fmt.Sprintf("tool call failed: %v", err)
		} else {
			result.Result = ResultFailed
			result.Error = r.stepFailureReason(step, r.viewOfMCPResponse(response, err, logger))
		}
		result.Stalled = stalledPoll || stalledCall(err)
		if result.Stalled {
			result.Error += stallNote
		}
		return result
	}
	if exceeded := stepExceededMaxDuration(step, result.Duration); exceeded != "" {
		result.Result = ResultFailed
		result.Error = exceeded
		return result
	}

	// Success - expectations met, even if there was an error
	result.Result = ResultPassed

	// Store result in scenario context automatically for template variables
	if scenarioContext != nil {
		storableResult := r.extractStorableResult(response, logger)
		scenarioContext.StoreResult(step.ID, storableResult)
		if r.debug {
			logger.Debug("🔗 Stored result from step %s for template variables: %v\n", step.ID, storableResult)
		}
	}

	return result
}

// runStepWithTestTools executes a single test step, handling test tools specially.
// Test tools (prefixed with "test_") are handled directly by the test runner
// instead of being sent to the muster MCP server.
//
// For multi-user scenarios:
// - If step.AsUser is set, temporarily switch to that user before executing
// - Test tools that manage users (create, switch) update the handler's current user
// - Regular tool calls use the current user's MCP client
func (r *testRunner) runStepWithTestTools(ctx context.Context, step TestStep, config TestConfiguration, client MCPTestClient, scenarioContext *ScenarioContext, testToolsHandler *TestToolsHandler, logger TestLogger) TestStepResult {
	// Handle as_user field - switch to specified user before executing
	if step.AsUser != "" && testToolsHandler != nil {
		previousUser := testToolsHandler.GetCurrentUserName()
		if step.AsUser != previousUser {
			// Check if user exists using encapsulated HasUser method
			if testToolsHandler.HasUser(step.AsUser) {
				testToolsHandler.SwitchToUser(step.AsUser)
				if r.debug {
					logger.Debug("👤 Step '%s': temporarily switching to user '%s' (was '%s')\n",
						step.ID, step.AsUser, previousUser)
				}
				// Use the new user's client for this step
				client = testToolsHandler.GetCurrentClient()
			} else {
				// User doesn't exist - fail the step
				return TestStepResult{
					Step:      step,
					StartTime: time.Now(),
					EndTime:   time.Now(),
					Result:    ResultError,
					Error:     fmt.Sprintf("as_user '%s' not found; use test_create_user first", step.AsUser),
				}
			}
		}
	}

	// Check if this is a test tool that should be handled locally
	if IsTestTool(step.Tool) {
		return r.runTestToolStep(ctx, step, config, scenarioContext, testToolsHandler, logger)
	}

	// For regular tools, use the current user's client from the handler, the
	// one to the replica the step names when it names one -- or the
	// connection of the organization's principal the step calls as.
	if testToolsHandler != nil {
		var err error
		if step.AsPrincipal != "" {
			client, err = testToolsHandler.ClientForPrincipal(ctx, step.AsPrincipal, step.Replica)
		} else {
			client, err = testToolsHandler.ClientForReplica(ctx, step.Replica)
		}
		if err != nil {
			return TestStepResult{
				Step:      step,
				StartTime: time.Now(),
				EndTime:   time.Now(),
				Result:    ResultError,
				Error:     fmt.Sprintf("replica %d: %v", step.Replica, err),
			}
		}
	}

	// Delegate to the standard runStep for regular tools
	return r.runStep(ctx, step, config, client, scenarioContext, logger)
}

// runTestToolStep executes a test helper tool locally in the test runner.
func (r *testRunner) runTestToolStep(ctx context.Context, step TestStep, config TestConfiguration, scenarioContext *ScenarioContext, testToolsHandler *TestToolsHandler, logger TestLogger) TestStepResult {
	result := TestStepResult{
		Step:      step,
		StartTime: time.Now(),
		Result:    ResultPassed,
	}

	if r.debug {
		logger.Debug("🧪 Executing test tool: %s\n", step.Tool)
	}

	// Apply step timeout if specified
	stepCtx := ctx
	if step.Timeout > 0 {
		var cancel context.CancelFunc
		stepCtx, cancel = context.WithTimeout(ctx, step.Timeout)
		defer cancel()
	}
	// The step's HTTP headers ride in its context; the client's header func
	// sends them on exactly this step's requests (wait_for_state polls
	// included), so per-request evaluation can be proven on one session.
	stepCtx = WithRequestHeaders(stepCtx, step.Headers)

	// Resolve template variables in step arguments if scenario context is available
	resolvedArgs := step.Args
	if scenarioContext != nil {
		processor := NewTemplateProcessor(scenarioContext)

		var err error
		resolvedArgs, err = processor.ResolveArgs(step.Args)
		if err != nil {
			result.Result = ResultError
			result.Error = fmt.Sprintf("template resolution failed: %v", err)
			result.EndTime = time.Now()
			result.Duration = result.EndTime.Sub(result.StartTime)
			return result
		}
	}

	// Execute the test tool, re-invoking it until expectations hold when the
	// step declares wait_for_state. Test tools observe eventually-consistent
	// state just like the regular tools do -- an exported metric reflects a
	// reconcile that has already happened, but only from the next collection.
	response, err := r.callTestToolWithWait(stepCtx, testToolsHandler, step, resolvedArgs, logger)

	// Wrap the response in MCP-compatible format
	wrappedResult := WrapTestToolResult(response, err)
	result.Response = wrappedResult
	result.EndTime = time.Now()
	result.Duration = result.EndTime.Sub(result.StartTime)

	// Validate expectations
	if !r.validateTestToolExpectations(step.Expected, response, err, logger) {
		if err != nil {
			result.Result = ResultError
			result.Error = fmt.Sprintf("test tool failed: %v", err)
		} else {
			result.Result = ResultFailed
			result.Error = "step expectations not met: " + r.expectationFailure(step.Expected, r.viewOfTestToolResponse(response, err))
		}
		if result.Stalled = stalledCall(err); result.Stalled {
			result.Error += stallNote
		}
		return result
	}
	if exceeded := stepExceededMaxDuration(step, result.Duration); exceeded != "" {
		result.Result = ResultFailed
		result.Error = exceeded
		return result
	}

	// Success
	result.Result = ResultPassed

	// Store result in scenario context for template variables
	if scenarioContext != nil {
		scenarioContext.StoreResult(step.ID, response)
		if r.debug {
			logger.Debug("🔗 Stored test tool result from step %s\n", step.ID)
		}
	}

	return result
}

// testToolInvoker is the part of TestToolsHandler that executing a test_* step
// depends on. Narrowing the dependency keeps the wait_for_state polling loop
// testable without standing up a full handler and its instance fixtures.
type testToolInvoker interface {
	HandleTestTool(ctx context.Context, toolName string, args map[string]interface{}) (interface{}, error)
}

// testToolPollInterval is how often a wait_for_state test-tool step re-invokes
// its tool. Matches the 1s interval the regular tool path polls at.
const testToolPollInterval = 1 * time.Second

// callTestToolWithWait invokes a test tool once, or repeatedly until its
// expectations hold when the step sets wait_for_state.
//
// Mirrors validateExpectationsWithClient's polling for regular tool steps. The
// last response is returned either way, so a timeout is reported by the normal
// validation path with the actual response attached rather than as a bare
// timeout.
func (r *testRunner) callTestToolWithWait(ctx context.Context, handler testToolInvoker, step TestStep, args map[string]interface{}, logger TestLogger) (interface{}, error) {
	response, err := handler.HandleTestTool(ctx, step.Tool, args)
	if step.Expected.WaitForState <= 0 {
		return response, err
	}
	if err == nil && r.validateTestToolExpectations(step.Expected, response, nil, logger) {
		return response, nil
	}

	waitCtx, cancel := context.WithTimeout(ctx, step.Expected.WaitForState)
	defer cancel()

	ticker := time.NewTicker(testToolPollInterval)
	defer ticker.Stop()

	if r.debug {
		logger.Debug("🔄 Polling test tool %s for up to %v\n", step.Tool, step.Expected.WaitForState)
	}

	for {
		select {
		case <-waitCtx.Done():
			if r.debug {
				logger.Debug("⏰ Test tool %s did not meet expectations within %v\n", step.Tool, step.Expected.WaitForState)
			}
			return response, err
		case <-ticker.C:
			response, err = handler.HandleTestTool(waitCtx, step.Tool, args)
			if err == nil && r.validateTestToolExpectations(step.Expected, response, nil, logger) {
				return response, nil
			}
		}
	}
}

// validateTestToolExpectations checks a test_* step response against its
// expectations, by adapting the test-tool response shape and delegating to the
// shared checkExpectations implementation.
func (r *testRunner) validateTestToolExpectations(expected TestExpectation, response interface{}, err error, logger TestLogger) bool {
	return r.checkExpectations(expected, r.viewOfTestToolResponse(response, err), logger)
}

// mcpToolPollInterval is how often wait_for_state re-invokes an MCP tool step.
const mcpToolPollInterval = 1 * time.Second

// validateExpectationsWithClient checks if the step response meets the
// expected criteria, polling with wait_for_state when the step declares it.
// It reports whether the expectations were met and, when they were not,
// whether the last poll stalled: its call to muster serve never returned
// (stalledCall), so the step failed without a response to judge.
func (r *testRunner) validateExpectationsWithClient(ctx context.Context, expected TestExpectation, response interface{}, err error, client MCPTestClient, stepTool string, stepArgs map[string]interface{}, logger TestLogger) (met bool, stalled bool) {
	// Handle state waiting if configured
	if expected.WaitForState > 0 {
		if r.debug {
			logger.Debug("⏳ State waiting configured - polling for expected state\n")
		}

		// The caller has already invoked the tool once. Judge that response
		// before polling, so a step whose first call already satisfies its
		// expectations passes on it without a second invocation. Otherwise
		// wait_for_state discards a passing result and re-runs the tool: that
		// costs a poll interval on every such step, and for a tool whose
		// invocation IS the assertion under test it can turn a step that
		// succeeded into a failure, reported against the first response so the
		// output shows a passing payload on a failed step.
		//
		// callTestToolWithWait already does this for test_* steps. The two
		// paths have to agree about what wait_for_state means (#1038).
		if err == nil && r.validateExpectations(expected, response, nil, logger) {
			if r.debug {
				logger.Debug("✅ Expectations already met on the first call - not polling\n")
			}
			return true, false
		}

		// Use the configured timeout
		timeout := expected.WaitForState

		// Start polling with timeout
		waitCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		pollTicker := time.NewTicker(mcpToolPollInterval)
		defer pollTicker.Stop()

		if r.debug {
			logger.Debug("🔄 Starting state polling: tool=%s, timeout=%v, interval=%v\n", stepTool, timeout, mcpToolPollInterval)
		}

		// Poll for expected state
		for {
			select {
			case <-waitCtx.Done():
				if r.debug {
					logger.Debug("⏰ State waiting timeout reached\n")
				}
				return false, false // Timeout reached without achieving expected state

			case <-pollTicker.C:
				// Make status call using the polling tool and args
				response, err := client.CallTool(waitCtx, stepTool, stepArgs)

				if r.debug {
					logger.Debug("📊 Status poll result: error=%v\n", err)
				}

				// A poll that never returned is not "state not yet achieved":
				// nothing came back to judge, and the next tick would only
				// queue another call behind it.
				if stalledCall(err) {
					return false, true
				}

				// Check if the status call succeeded and meets JSON path expectations
				if err == nil {
					if r.validateExpectations(expected, response, nil, logger) {
						if r.debug {
							logger.Debug("✅ Expected state achieved!\n")
						}
						return true, false
					} else {
						if r.debug {
							logger.Debug("🔄 State not yet achieved, continuing to poll...\n")
						}
					}
				}
			}
		}
	}

	// Continue with normal validation using original response and error
	return r.validateExpectations(expected, response, err, logger), false
}

// validateExpectations checks an MCP tool step response against its
// expectations, by adapting the MCP response shape and delegating to the
// shared checkExpectations implementation.
func (r *testRunner) validateExpectations(expected TestExpectation, response interface{}, err error, logger TestLogger) bool {
	return r.checkExpectations(expected, r.viewOfMCPResponse(response, err, logger), logger)
}

// stepFailureReason is the error of an MCP tool step whose expectations were
// not met: the reason from the response the step got, or -- for a polled step,
// whose last poll is not the response at hand -- the wait it was given.
func (r *testRunner) stepFailureReason(step TestStep, view responseView) string {
	if step.Expected.WaitForState > 0 {
		return fmt.Sprintf("step expectations not met within wait_for_state %s", step.Expected.WaitForState)
	}
	return "step expectations not met: " + r.expectationFailure(step.Expected, view)
}

// stepExceededMaxDuration reports why a step failed its max_duration, or ""
// when it has none or kept within it. The duration is the step's single
// invocation as the runner measured it, which is what max_duration is about:
// a request answered while background work runs, not a poll that converged.
func stepExceededMaxDuration(step TestStep, took time.Duration) string {
	if step.MaxDuration <= 0 || took <= step.MaxDuration {
		return ""
	}
	return fmt.Sprintf("step took %s, max_duration is %s", took.Round(time.Millisecond), step.MaxDuration)
}

// containsText checks if text contains the expected substring (case-insensitive)
func containsText(text, expected string) bool {
	// Simple case-insensitive contains check
	// In production, this could be more sophisticated
	return len(text) >= len(expected) &&
		containsSubstring(text, expected)
}

// containsSubstring performs case-insensitive substring search
func containsSubstring(text, substr string) bool {
	if len(substr) == 0 {
		return true
	}
	if len(text) < len(substr) {
		return false
	}

	// Convert to lowercase for case-insensitive comparison
	textLower := toLower(text)
	substrLower := toLower(substr)

	for i := 0; i <= len(textLower)-len(substrLower); i++ {
		if textLower[i:i+len(substrLower)] == substrLower {
			return true
		}
	}
	return false
}

// toLower converts string to lowercase
func toLower(s string) string {
	result := make([]byte, len(s))
	for i, b := range []byte(s) {
		if b >= 'A' && b <= 'Z' {
			result[i] = b + 32
		} else {
			result[i] = b
		}
	}
	return string(result)
}

// extractJSONFromMCPResponse attempts to extract JSON from MCP CallToolResult
func (r *testRunner) extractJSONFromMCPResponse(response interface{}, logger TestLogger) map[string]interface{} {
	// Handle MCP CallToolResult structure properly
	if mcpResult, ok := response.(*mcp.CallToolResult); ok {
		// Extract text content from MCP result
		for _, content := range mcpResult.Content {
			if textContent, ok := mcp.AsTextContent(content); ok {
				// Try to parse the text content as JSON
				var result map[string]interface{}
				if err := json.Unmarshal([]byte(textContent.Text), &result); err == nil {
					if r.debug {
						logger.Debug("🔍 Successfully extracted JSON from MCP response: %+v\n", result)
					}
					return result
				} else {
					if r.debug {
						logger.Debug("🔍 Failed to parse MCP text content as JSON: %v\n", err)
						logger.Debug("🔍 Text content was: %s\n", textContent.Text)
					}
				}
			}
		}
	}

	// Try to handle other response types
	if respMap, ok := response.(map[string]interface{}); ok {
		return respMap
	}

	if r.debug {
		logger.Debug("🔍 Could not extract JSON from response type %T\n", response)
	}
	return nil
}

// updateCounters updates the result counters based on a scenario result
func (r *testRunner) updateCounters(suiteResult *TestSuiteResult, scenarioResult TestScenarioResult) {
	switch scenarioResult.Result {
	case ResultPassed:
		suiteResult.PassedScenarios++
	case ResultFailed:
		suiteResult.FailedScenarios++
	case ResultSkipped:
		suiteResult.SkippedScenarios++
	case ResultError:
		suiteResult.ErrorScenarios++
	case ResultPending:
		suiteResult.PendingScenarios++
	}
}

// extractStorableResult extracts a storable result from a response
func (r *testRunner) extractStorableResult(response interface{}, logger TestLogger) interface{} {
	// Handle different response types
	switch resp := response.(type) {
	case *mcp.CallToolResult:
		// Extract text content from MCP result
		var textParts []string
		for _, content := range resp.Content {
			if textContent, ok := mcp.AsTextContent(content); ok {
				textParts = append(textParts, textContent.Text)
			}
		}

		if len(textParts) == 0 {
			return response // Return original if no text content
		}

		// Join all text parts
		combinedText := strings.Join(textParts, " ")

		// Try to parse as JSON first
		var jsonResult interface{}
		if err := json.Unmarshal([]byte(combinedText), &jsonResult); err == nil {
			// Successfully parsed as JSON, return the structured data
			if r.debug {
				logger.Debug("🔍 Extracted JSON result for template variables: %v\n", jsonResult)
			}
			return jsonResult
		}

		// If not JSON, return as string
		if r.debug {
			logger.Debug("🔍 Extracted text result for template variables: %s\n", combinedText)
		}
		return combinedText
	default:
		// For other response types, return as-is
		return response
	}
}

// resolveJSONPath resolves a JSON path in a map, supporting dot notation and array indexing
func (r *testRunner) resolveJSONPath(obj map[string]interface{}, path string) (interface{}, bool) {
	// Handle direct key access first (no dots)
	if !strings.Contains(path, ".") {
		if val, exists := obj[path]; exists {
			return val, true
		}
		return nil, false
	}

	// Split the path into segments
	segments := strings.Split(path, ".")
	current := interface{}(obj)

	// Traverse the data based on the segments
	for i, segment := range segments {
		switch currentData := current.(type) {
		case map[string]interface{}:
			if val, exists := currentData[segment]; exists {
				// If this is the last segment, return the value
				if i == len(segments)-1 {
					return val, true
				}
				// Continue traversing
				current = val
			} else {
				return nil, false
			}
		case []interface{}:
			// Handle array indexing - segment should be a numeric index
			if index, err := strconv.Atoi(segment); err == nil {
				if index >= 0 && index < len(currentData) {
					// If this is the last segment, return the array element
					if i == len(segments)-1 {
						return currentData[index], true
					}
					// Continue traversing
					current = currentData[index]
				} else {
					// Index out of bounds
					return nil, false
				}
			} else {
				// Not a valid array index
				return nil, false
			}
		default:
			// Value exists but is not a map or array, and we have more segments to traverse
			return nil, false
		}
	}

	// This should not be reached, but return the current object if all segments were traversed
	return current, true
}

// compareValuesEnhanced compares two values for equality with partial matching support
func (r *testRunner) compareValuesEnhanced(actual, expected interface{}) bool {
	// Handle nil cases first
	if actual == nil || expected == nil {
		return actual == expected
	}

	// Handle slice/array comparisons to prevent panic
	actualVal := reflect.ValueOf(actual)
	expectedVal := reflect.ValueOf(expected)

	// Check if both are slices or arrays
	if actualVal.Kind() == reflect.Slice || actualVal.Kind() == reflect.Array {
		if expectedVal.Kind() == reflect.Slice || expectedVal.Kind() == reflect.Array {
			// Compare lengths first
			if actualVal.Len() != expectedVal.Len() {
				return false
			}

			// Compare each element
			for i := 0; i < actualVal.Len(); i++ {
				actualItem := actualVal.Index(i).Interface()
				expectedItem := expectedVal.Index(i).Interface()
				if !r.compareValuesEnhanced(actualItem, expectedItem) {
					return false
				}
			}
			return true
		}
		// One is slice/array, other is not - not equal
		return false
	}

	// Handle map comparisons with partial matching support
	if actualVal.Kind() == reflect.Map && expectedVal.Kind() == reflect.Map {
		expectedKeys := expectedVal.MapKeys()

		// For partial matching, we only check that all expected keys exist and match
		// We don't require that the actual map has the same number of keys
		// This allows the actual map to have additional fields not specified in expected

		// Check each expected key-value pair
		for _, key := range expectedKeys {
			actualValue := actualVal.MapIndex(key)
			expectedValue := expectedVal.MapIndex(key)

			if !actualValue.IsValid() {
				return false // Key doesn't exist in actual
			}

			if !r.compareValuesEnhanced(actualValue.Interface(), expectedValue.Interface()) {
				return false
			}
		}
		return true
	}

	// Direct equality check for comparable types (but not slices/arrays)
	if actualVal.Type().Comparable() && expectedVal.Type().Comparable() {
		if actual == expected {
			return true
		}
	}

	// Handle boolean comparisons
	if expectedBool, ok := expected.(bool); ok {
		if actualBool, ok := actual.(bool); ok {
			return actualBool == expectedBool
		}
		// Convert string to bool if needed
		if actualStr, ok := actual.(string); ok {
			if actualStr == "true" {
				return expectedBool
			}
			if actualStr == "false" {
				return !expectedBool
			}
		}
	}

	// Handle string comparisons
	if expectedStr, ok := expected.(string); ok {
		if actualStr, ok := actual.(string); ok {
			return actualStr == expectedStr
		}
		// Convert other types to string for comparison
		actualStr := fmt.Sprintf("%v", actual)
		return actualStr == expectedStr
	}

	// Handle numeric comparisons (int, float64, etc.)
	if expectedFloat, ok := expected.(float64); ok {
		if actualFloat, ok := actual.(float64); ok {
			return actualFloat == expectedFloat
		}
		if actualInt, ok := actual.(int); ok {
			return float64(actualInt) == expectedFloat
		}
	}

	if expectedInt, ok := expected.(int); ok {
		if actualInt, ok := actual.(int); ok {
			return actualInt == expectedInt
		}
		if actualFloat, ok := actual.(float64); ok {
			return actualFloat == float64(expectedInt)
		}
	}

	// For other types, convert both to strings and compare
	actualStr := fmt.Sprintf("%v", actual)
	expectedStr := fmt.Sprintf("%v", expected)
	return actualStr == expectedStr
}

// issuedCredentials returns the credentials the instance's mock OAuth servers
// handed out and the harness's own bearer, when the expectation checks for
// them.
func (r *testRunner) issuedCredentials(expected *InstanceLogExpectation, instance *MusterInstance) []string {
	if expected == nil || !expected.NotContainsIssuedCredentials || instance == nil {
		return nil
	}
	var issued []string
	if manager, ok := r.instanceManager.(*musterInstanceManager); ok {
		issued = manager.issuedCredentials(instance.ID)
	}
	if instance.MusterOAuthAccessToken != "" {
		issued = append(issued, instance.MusterOAuthAccessToken)
	}
	return issued
}
