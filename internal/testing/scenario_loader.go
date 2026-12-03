package testing

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/giantswarm/muster/v5/internal/api"
)

// scenarioLoader implements the TestScenarioLoader interface
type scenarioLoader struct {
	debug  bool
	logger TestLogger
}

// NewTestScenarioLoader creates a new test scenario loader
func NewTestScenarioLoader(debug bool) TestScenarioLoader {
	return &scenarioLoader{
		debug:  debug,
		logger: NewStdoutLogger(false, debug), // Default to stdout logger
	}
}

// NewTestScenarioLoaderWithLogger creates a new test scenario loader with custom logger
func NewTestScenarioLoaderWithLogger(debug bool, logger TestLogger) TestScenarioLoader {
	return &scenarioLoader{
		debug:  debug,
		logger: logger,
	}
}

// LoadScenarios loads test scenarios from the given path
func (l *scenarioLoader) LoadScenarios(configPath string) ([]TestScenario, error) {
	var scenarios []TestScenario

	if l.debug {
		l.logger.Debug("📁 Loading test scenarios from: %s\n", configPath)
	}

	// Check if path exists
	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		return nil, fmt.Errorf("scenario path does not exist: %s", configPath)
	}

	// Check if it's a file or directory
	info, err := os.Stat(configPath)
	if err != nil {
		return nil, fmt.Errorf("failed to stat scenario path: %w", err)
	}

	if info.IsDir() {
		// Load all YAML files from directory
		scenarios, err = l.loadScenariosFromDirectory(configPath)
		if err != nil {
			return nil, fmt.Errorf("failed to load scenarios from directory: %w", err)
		}
	} else {
		// Load single file
		scenario, err := l.loadScenarioFromFile(configPath)
		if err != nil {
			return nil, fmt.Errorf("failed to load scenario from file: %w", err)
		}
		scenarios = append(scenarios, scenario)
	}

	if l.debug {
		l.logger.Debug("📋 Loaded %d test scenarios\n", len(scenarios))
		for _, scenario := range scenarios {
			l.logger.Debug("  • %s (%s/%s) - %d steps\n",
				scenario.Name, scenario.Category, scenario.Concept, len(scenario.Steps))
		}
	}

	return scenarios, nil
}

// loadScenariosFromDirectory loads all YAML scenario files from a directory
func (l *scenarioLoader) loadScenariosFromDirectory(dirPath string) ([]TestScenario, error) {
	var scenarios []TestScenario

	err := filepath.WalkDir(dirPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		// Skip directories
		if d.IsDir() {
			return nil
		}

		// Only process YAML files
		if !l.isYAMLFile(path) {
			return nil
		}

		if l.debug {
			l.logger.Debug("📄 Loading scenario file: %s\n", path)
		}

		scenario, err := l.loadScenarioFromFile(path)
		if err != nil {
			return fmt.Errorf("failed to load scenario from %s: %w", path, err)
		}

		scenarios = append(scenarios, scenario)
		return nil
	})

	if err != nil {
		return nil, fmt.Errorf("failed to walk directory %s: %w", dirPath, err)
	}

	return scenarios, nil
}

// loadScenarioFromFile loads a single scenario from a YAML file
func (l *scenarioLoader) loadScenarioFromFile(filePath string) (TestScenario, error) {
	var scenario TestScenario

	// Read file content
	content, err := os.ReadFile(filePath) //nolint:gosec
	if err != nil {
		return scenario, fmt.Errorf("failed to read file %s: %w", filePath, err)
	}

	// Parse YAML
	if err := yaml.Unmarshal(content, &scenario); err != nil {
		return scenario, fmt.Errorf("failed to parse YAML in %s: %w", filePath, err)
	}
	// A pending scenario is parsed strictly as well: it is written ahead of
	// the harness, and a key the scenario format does not know -- a typo, or
	// a feature nobody agreed on -- must fail now instead of being dropped
	// and found only when the scenario first runs.
	if scenario.Pending != "" {
		decoder := yaml.NewDecoder(bytes.NewReader(content))
		decoder.KnownFields(true)
		var strict TestScenario
		if err := decoder.Decode(&strict); err != nil {
			return scenario, fmt.Errorf("failed to parse pending scenario %s strictly: %w", filePath, err)
		}
	}

	// A named fixture is merged under the scenario's own pre-configuration
	// here, so everything downstream sees one pre-configuration.
	if err := applyFixture(scenario.PreConfiguration); err != nil {
		return scenario, fmt.Errorf("invalid scenario in %s: %w", filePath, err)
	}

	// Validate required fields
	if err := l.validateScenario(scenario, filePath); err != nil {
		return scenario, fmt.Errorf("invalid scenario in %s: %w", filePath, err)
	}

	return scenario, nil
}

// validateScenario validates that a scenario has required fields
func (l *scenarioLoader) validateScenario(scenario TestScenario, filePath string) error {
	if scenario.Name == "" {
		return fmt.Errorf("scenario name is required")
	}

	if scenario.Category == "" {
		return fmt.Errorf("scenario category is required")
	}

	if scenario.Concept == "" {
		return fmt.Errorf("scenario concept is required")
	}

	if len(scenario.Steps) == 0 {
		return fmt.Errorf("scenario must have at least one step")
	}

	switch scenario.ProtocolVersion {
	case "", api.ClientProtocolVersion, api.MultiRoundTripProtocolVersion:
	default:
		return fmt.Errorf("protocol_version must be %s or %s, got %q", api.ClientProtocolVersion, api.MultiRoundTripProtocolVersion, scenario.ProtocolVersion)
	}

	// Validate each step
	for i, step := range scenario.Steps {
		if err := l.validateStep(step, i); err != nil {
			return fmt.Errorf("step %d: %w", i+1, err)
		}
		if step.Elicitation != "" && scenario.ProtocolVersion != api.MultiRoundTripProtocolVersion {
			return fmt.Errorf("step %d: elicitation needs protocol_version: %q, the revision that carries input_required answers", i+1, api.MultiRoundTripProtocolVersion)
		}
	}

	// Validate cleanup steps if present
	for i, step := range scenario.Cleanup {
		if err := l.validateStep(step, i); err != nil {
			return fmt.Errorf("cleanup step %d: %w", i+1, err)
		}
	}

	if err := validatePendingMarker(scenario.Pending); err != nil {
		return err
	}
	if err := validateInstanceEnvironment(scenario); err != nil {
		return err
	}
	if err := validateStorageConfig(scenario.PreConfiguration); err != nil {
		return err
	}
	if err := validateModeConfig(scenario.PreConfiguration); err != nil {
		return err
	}
	if err := validateIntervalsConfig(scenario.PreConfiguration); err != nil {
		return err
	}

	// An instance_logs block with nothing to check would pass vacuously -- the
	// same failure mode status_code and retry had.
	if logs := scenario.InstanceLogs; logs != nil {
		if len(logs.Contains) == 0 && len(logs.NotContains) == 0 && len(logs.NotMatches) == 0 && len(logs.Occurrences) == 0 && !logs.NotContainsIssuedCredentials {
			return fmt.Errorf("instance_logs must set at least one of contains, not_contains, not_matches, occurrences or not_contains_issued_credentials")
		}
		for _, pattern := range logs.NotMatches {
			if _, err := regexp.Compile(pattern); err != nil {
				return fmt.Errorf("instance_logs.not_matches %q: %w", pattern, err)
			}
		}
		for substring, count := range logs.Occurrences {
			if count < 0 {
				return fmt.Errorf("instance_logs.occurrences[%q] must not be negative, got %d", substring, count)
			}
		}
	}

	return nil
}

// validateStep validates that a step has required fields
func (l *scenarioLoader) validateStep(step TestStep, index int) error {
	if step.ID == "" {
		return fmt.Errorf("step id is required")
	}

	if step.Tool == "" {
		return fmt.Errorf("step tool is required")
	}

	// status_code has never been evaluated for either step kind: neither an MCP
	// tool result nor a test_* tool result carries an HTTP status. Rejecting it
	// here keeps a scenario that declares it from passing vacuously, which is
	// what every unenforced expectation kind did before (#1038). Test tools that
	// do HTTP put the status in their result payload, so assert it with
	// json_path instead.
	if step.Expected.StatusCode != 0 {
		return fmt.Errorf("status_code is not a supported expectation; assert the status with json_path (e.g. json_path: {status_code: %d})", step.Expected.StatusCode)
	}

	// retry was accepted and validated but never executed: nothing outside the
	// loader ever read step.Retry, so a step declaring it got exactly one
	// attempt. Scenarios used it to poll for eventually-consistent state, which
	// means they were flake-prone in precisely the place their authors thought
	// they had covered. Rejecting it here is the same treatment status_code gets
	// above, and for the same reason: an unexecuted knob is worse than no knob.
	if len(step.Retry) > 0 {
		return fmt.Errorf("retry is not a supported step field and was never executed; poll for eventually-consistent state with expected.wait_for_state instead (e.g. expected: {wait_for_state: \"30s\"})")
	}

	// max_duration judges one invocation; wait_for_state re-invokes until the
	// expectations hold, so the two measure different things and a step
	// declaring both would fail or pass on the polling, not on the request.
	if step.MaxDuration < 0 {
		return fmt.Errorf("max_duration must not be negative, got %s", step.MaxDuration)
	}
	if step.MaxDuration > 0 && step.Expected.WaitForState > 0 {
		return fmt.Errorf("max_duration and expected.wait_for_state cannot be combined: max_duration bounds a single invocation, wait_for_state polls")
	}

	if step.Elicitation != "" {
		if !slices.Contains(elicitationActions, step.Elicitation) {
			return fmt.Errorf("elicitation must be one of %v, got %q", elicitationActions, step.Elicitation)
		}
		if IsTestTool(step.Tool) {
			return fmt.Errorf("elicitation answers the input requests of a call to muster; %s is run by the test runner", step.Tool)
		}
	}

	return nil
}

// FilterScenarios filters scenarios based on the configuration
func (l *scenarioLoader) FilterScenarios(scenarios []TestScenario, config TestConfiguration) []TestScenario {
	if l.debug {
		l.logger.Debug("🔍 Filtering scenarios based on configuration\n")
		l.logger.Debug("  • Category filter: %s\n", string(config.Category))
		l.logger.Debug("  • Concept filter: %s\n", string(config.Concept))
		l.logger.Debug("  • Scenario filter: %s\n", config.Scenario)
		l.logger.Debug("  • Mode filter: %s\n", config.Mode)
		l.logger.Debug("  • Postgres only: %t\n", config.PostgresOnly)
	}

	var filtered []TestScenario

	for _, scenario := range scenarios {
		// Skip scenarios marked with skip: true
		if scenario.Skip {
			if l.debug {
				l.logger.Debug("⏭️  Skipping scenario marked as skip: %s\n", scenario.Name)
			}
			continue
		}

		// Apply category filter
		if config.Category != "" && scenario.Category != config.Category {
			continue
		}

		// Apply concept filter
		if config.Concept != "" && scenario.Concept != config.Concept {
			continue
		}

		// Apply scenario name filter
		if config.Scenario != "" && scenario.Name != config.Scenario {
			continue
		}

		// Apply mode filter (the definition source the instance runs on)
		if config.Mode != "" && instanceMode(scenario.PreConfiguration) != strings.ToLower(config.Mode) {
			continue
		}

		// Apply the Postgres filter
		if config.PostgresOnly && !needsPostgres(scenario) {
			continue
		}

		filtered = append(filtered, scenario)
	}

	if l.debug {
		l.logger.Debug("📊 Filtered to %d scenarios:\n", len(filtered))
		for _, scenario := range filtered {
			l.logger.Debug("  • %s (%s/%s)\n", scenario.Name, scenario.Category, scenario.Concept)
		}
	}

	return filtered
}

// isYAMLFile checks if a file has a YAML extension
func (l *scenarioLoader) isYAMLFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return ext == ".yaml" || ext == ".yml"
}

// GetAvailableCategories returns all unique categories from scenarios
func (l *scenarioLoader) GetAvailableCategories(scenarios []TestScenario) []TestCategory {
	categoryMap := make(map[TestCategory]bool)

	for _, scenario := range scenarios {
		categoryMap[scenario.Category] = true
	}

	var categories []TestCategory
	for category := range categoryMap {
		categories = append(categories, category)
	}

	return categories
}

// GetAvailableConcepts returns all unique concepts from scenarios
func (l *scenarioLoader) GetAvailableConcepts(scenarios []TestScenario) []TestConcept {
	conceptMap := make(map[TestConcept]bool)

	for _, scenario := range scenarios {
		conceptMap[scenario.Concept] = true
	}

	var concepts []TestConcept
	for concept := range conceptMap {
		concepts = append(concepts, concept)
	}

	return concepts
}

// GetScenarioNames returns all scenario names
func (l *scenarioLoader) GetScenarioNames(scenarios []TestScenario) []string {
	var names []string
	for _, scenario := range scenarios {
		names = append(names, scenario.Name)
	}
	return names
}

// GetScenariosByTag returns scenarios that have the specified tag
func (l *scenarioLoader) GetScenariosByTag(scenarios []TestScenario, tag string) []TestScenario {
	var filtered []TestScenario

	for _, scenario := range scenarios {
		for _, scenarioTag := range scenario.Tags {
			if scenarioTag == tag {
				filtered = append(filtered, scenario)
				break
			}
		}
	}

	return filtered
}

// GetDefaultScenarioPath returns the default path for test scenarios
func GetDefaultScenarioPath() string {
	return "internal/testing/scenarios"
}

// LoadAndFilterScenarios provides a unified way to load and filter scenarios
func LoadAndFilterScenarios(configPath string, config TestConfiguration, logger TestLogger) ([]TestScenario, error) {
	// Determine the actual path to use
	actualPath := GetScenarioPath(configPath)

	// Create loader with appropriate logger
	var loader TestScenarioLoader
	if logger != nil {
		loader = NewTestScenarioLoaderWithLogger(config.Debug, logger)
	} else {
		loader = NewTestScenarioLoader(config.Debug)
	}

	// Load scenarios
	scenarios, err := loader.LoadScenarios(actualPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load scenarios from %s: %w", actualPath, err)
	}

	// Filter scenarios based on configuration
	filteredScenarios := loader.FilterScenarios(scenarios, config)

	return filteredScenarios, nil
}

// GetScenarioPath determines the actual scenario path to use, handling empty/default cases
func GetScenarioPath(configPath string) string {
	if configPath == "" {
		return GetDefaultScenarioPath()
	}
	return configPath
}

// CreateScenarioLoaderForContext creates a scenario loader appropriate for the given context
func CreateScenarioLoaderForContext(debug bool, logger TestLogger) TestScenarioLoader {
	if logger != nil {
		return NewTestScenarioLoaderWithLogger(debug, logger)
	}
	return NewTestScenarioLoader(debug)
}

// LoadScenariosForCompletion provides a simple way to load scenarios for shell completion
// This uses minimal logging to avoid interfering with completion output
func LoadScenariosForCompletion(configPath string) ([]TestScenario, error) {
	actualPath := GetScenarioPath(configPath)

	// Use minimal logging for completion
	loader := NewTestScenarioLoader(false)
	scenarios, err := loader.LoadScenarios(actualPath)
	if err != nil {
		// Return empty slice instead of error for completion
		return []TestScenario{}, nil
	}

	return scenarios, nil
}
