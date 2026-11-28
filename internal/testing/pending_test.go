package testing

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const pendingScenarioYAML = `name: "durable-run-waits"
category: "behavioral"
concept: "workflow"
description: "A run waits on its deadline"
pending: "giantswarm/muster#1934: durable runs do not exist yet"
pre_configuration:
  mode: kubernetes
  postgres: true
  replicas: 2
  organizations:
    - name: bumblebee
      client_id: bumblebee-principal
      toolset: ["tool:x_org-bumblebee_notes_list_notes", "preset:full"]
  mcp_servers:
    - name: pro
      namespace: bumblebee
      config: {type: streamable-http}
  resources:
    - namespace: org-bumblebee
      manifest: {apiVersion: v1, kind: ConfigMap, metadata: {name: x}}
  clock:
    start: "2026-11-23T09:00:00Z"
  upgrade_from: self
  components:
    beekeeper: {}
    pro: {}
    devctl: {}
  fake_github:
    installations:
      - {id: 101, account: giantswarm}
  fake_runners:
    - {name: laptop-a, slots: 2}
steps:
  - id: "start"
    tool: "core_workflow_run_start"
    args: {workflow: sdlc}
    replica: 1
    as_principal: bumblebee
    expected:
      success: true
`

func writeScenario(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "scenario.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func loadScenarioText(t *testing.T, content string) (TestScenario, error) {
	t.Helper()
	return NewTestScenarioLoader(false).(*scenarioLoader).loadScenarioFromFile(writeScenario(t, content))
}

func TestPendingScenarioLoadsWithTheDurableEnvironment(t *testing.T) {
	scenario, err := loadScenarioText(t, pendingScenarioYAML)
	if err != nil {
		t.Fatalf("pending scenario rejected: %v", err)
	}
	pre := scenario.PreConfiguration
	if !pre.Postgres || pre.Replicas != 2 || pre.UpgradeFrom != UpgradeFromSelf {
		t.Errorf("durable environment not decoded: %+v", pre.DurableEnvironment)
	}
	if len(pre.Organizations) != 1 || pre.Organizations[0].Name != "bumblebee" ||
		pre.Organizations[0].ClientID != "bumblebee-principal" || len(pre.Organizations[0].Toolset) != 2 {
		t.Errorf("organizations not decoded: %+v", pre.Organizations)
	}
	if len(pre.Resources) != 1 || pre.Resources[0].Manifest["kind"] != "ConfigMap" {
		t.Errorf("resources not decoded: %+v", pre.Resources)
	}
	want := time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)
	if pre.Clock == nil || !pre.Clock.Start.Equal(want) {
		t.Errorf("clock.start = %v, want %v", pre.Clock, want)
	}
	if len(pre.MCPServers) != 1 || pre.MCPServers[0].Namespace != "bumblebee" {
		t.Errorf("mcp server namespace not decoded: %+v", pre.MCPServers)
	}
	if pre.Components["beekeeper"] == nil || pre.FakeGitHub["installations"] == nil || len(pre.FakeRunners) != 1 {
		t.Errorf("components, fake_github or fake_runners not decoded: %+v", pre.DurableEnvironment)
	}
	if step := scenario.Steps[0]; step.Replica != 1 || step.AsPrincipal != "bumblebee" {
		t.Errorf("step fields not decoded: replica %d, as_principal %q", step.Replica, step.AsPrincipal)
	}
}

func TestPendingScenarioIsDecodedStrictly(t *testing.T) {
	typo := strings.Replace(pendingScenarioYAML, "  postgres: true", "  postgress: true", 1)
	if _, err := loadScenarioText(t, typo); err == nil || !strings.Contains(err.Error(), "postgress") {
		t.Fatalf("unknown key in a pending scenario: err = %v, want it named", err)
	}
	// A scenario that is not pending keeps today's lenient decoding.
	lenient := strings.Replace(strings.Replace(typo, "pending: ", "description2: ", 1), "durable-run-waits", "lenient", 1)
	lenient = strings.NewReplacer("  replicas: 2\n", "", "  organizations:\n    - name: bumblebee\n      client_id: bumblebee-principal\n      toolset: [\"tool:x_org-bumblebee_notes_list_notes\", \"preset:full\"]\n", "",
		"  resources:\n    - namespace: org-bumblebee\n      manifest: {apiVersion: v1, kind: ConfigMap, metadata: {name: x}}\n", "",
		"  clock:\n    start: \"2026-11-23T09:00:00Z\"\n", "", "  upgrade_from: self\n", "",
		"  components:\n    beekeeper: {}\n    pro: {}\n    devctl: {}\n", "",
		"  fake_github:\n    installations:\n      - {id: 101, account: giantswarm}\n", "",
		"  fake_runners:\n    - {name: laptop-a, slots: 2}\n", "",
		"    replica: 1\n", "", "    as_principal: bumblebee\n", "", "      namespace: bumblebee\n", "").Replace(lenient)
	if _, err := loadScenarioText(t, lenient); err != nil {
		t.Fatalf("unknown key in a scenario that is not pending: %v", err)
	}
}

func TestRunningScenarioRefusesUnbuiltDurableFeatures(t *testing.T) {
	cases := map[string]string{
		"resources":    "  resources:\n    - manifest: {apiVersion: v1, kind: ConfigMap}\n",
		"components":   "  components:\n    beekeeper: {}\n",
		"fake_github":  "  fake_github:\n    installations: [{id: 101}]\n",
		"fake_runners": "  fake_runners:\n    - name: laptop-a\n",
	}
	for name, block := range cases {
		t.Run(name, func(t *testing.T) {
			content := "name: x\ncategory: behavioral\nconcept: workflow\npre_configuration:\n" + block +
				"steps:\n  - id: s\n    tool: core_service_list\n    expected: {success: true}\n"
			_, err := loadScenarioText(t, content)
			if err == nil || !strings.Contains(err.Error(), "not implemented yet") {
				t.Fatalf("err = %v, want a not-implemented refusal", err)
			}
		})
	}
}

// TestRunningScenarioOrganizationsAreChecked: a running scenario may declare
// organizations, put servers in their namespaces and call as their
// principals, all naming organizations it declares.
func TestRunningScenarioOrganizationsAreChecked(t *testing.T) {
	base := "name: x\ncategory: behavioral\nconcept: workflow\npre_configuration:\n"
	orgs := "  mode: kubernetes\n  organizations:\n    - name: bumblebee\n"
	server := "  mcp_servers:\n    - name: pro\n      namespace: %s\n      config: {type: streamable-http}\n"
	step := "steps:\n  - id: s\n    tool: %s\n%s    expected: {success: true}\n"
	for name, tc := range map[string]struct{ content, wantErr string }{
		"accepted":             {base + orgs + fmt.Sprintf(server, "bumblebee") + fmt.Sprintf(step, "x_org-bumblebee_pro_x", "    as_principal: bumblebee\n"), ""},
		"filesystem mode":      {base + "  organizations:\n    - name: bumblebee\n" + fmt.Sprintf(step, "core_service_list", ""), "organizations needs mode: kubernetes"},
		"twice":                {base + orgs + "    - name: bumblebee\n" + fmt.Sprintf(step, "core_service_list", ""), "names \"bumblebee\" twice"},
		"unknown namespace":    {base + orgs + fmt.Sprintf(server, "gazelle") + fmt.Sprintf(step, "core_service_list", ""), "namespace \"gazelle\" names no organization"},
		"unknown principal":    {base + orgs + fmt.Sprintf(step, "core_service_list", "    as_principal: gazelle\n"), "as_principal \"gazelle\" names no organization"},
		"principal test tool":  {base + orgs + fmt.Sprintf(step, "test_wait_idle", "    as_principal: bumblebee\n"), "is a test tool"},
		"principal and a user": {base + orgs + fmt.Sprintf(step, "core_service_list", "    as_principal: bumblebee\n    as_user: alice\n"), "set one"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadScenarioText(t, tc.content)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// TestRunningScenarioMayFreezeTheClock: pre_configuration.clock has its
// harness side, so a scenario that runs may use it.
func TestRunningScenarioMayFreezeTheClock(t *testing.T) {
	content := "name: x\ncategory: behavioral\nconcept: workflow\npre_configuration:\n  clock:\n    start: \"2026-11-23T09:00:00Z\"\n" +
		"steps:\n  - id: s\n    tool: test_wait_idle\n    expected: {success: true}\n"
	scenario, err := loadScenarioText(t, content)
	if err != nil {
		t.Fatalf("a running scenario with clock.start was refused: %v", err)
	}
	if want := time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC); !instanceClockStart(scenario.PreConfiguration).Equal(want) {
		t.Errorf("clock start = %v, want %v", instanceClockStart(scenario.PreConfiguration), want)
	}
}

func TestDurableEnvironmentValuesAreChecked(t *testing.T) {
	for name, block := range map[string]string{
		"upgrade_from": "  upgrade_from: yesterday\n",
		"replicas":     "  replicas: -1\n",
		"organization": "  organizations:\n    - {}\n",
		"resource":     "  resources:\n    - namespace: x\n",
		"clock":        "  clock: {}\n",
	} {
		t.Run(name, func(t *testing.T) {
			content := "name: x\ncategory: behavioral\nconcept: workflow\npending: \"giantswarm/muster#1934: later\"\npre_configuration:\n" + block +
				"steps:\n  - id: s\n    tool: core_service_list\n    expected: {success: true}\n"
			if _, err := loadScenarioText(t, content); err == nil {
				t.Fatal("invalid value accepted")
			}
		})
	}
}

func TestValidatePendingMarker(t *testing.T) {
	for _, ok := range []string{"", "giantswarm/muster#1934: durable runs do not exist yet"} {
		if err := validatePendingMarker(ok); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"later", "giantswarm/muster#1934:", ": no slice", "giantswarm/muster#1934:  "} {
		if err := validatePendingMarker(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestPendingScenarioIsReportedWithoutRunning(t *testing.T) {
	scenario := TestScenario{Name: "later", Pending: "giantswarm/muster#1934: durable runs do not exist yet"}
	// A zero runner has no instance manager: running the scenario would
	// panic, so a pending result proves nothing was started.
	r := &testRunner{}
	result := r.runScenario(context.Background(), scenario, TestConfiguration{})
	if result.Result != ResultPending || result.Error != scenario.Pending {
		t.Fatalf("result = %s (%q), want PENDING with the marker", result.Result, result.Error)
	}
}

func TestRunsPending(t *testing.T) {
	scenario := TestScenario{Name: "later", Pending: "giantswarm/muster#1934: later"}
	if runsPending(scenario, TestConfiguration{}) {
		t.Error("pending scenario runs by default")
	}
	if !runsPending(scenario, TestConfiguration{IncludePending: true}) {
		t.Error("--include-pending does not run it")
	}
	if !runsPending(scenario, TestConfiguration{Scenario: "later"}) {
		t.Error("--scenario naming it does not run it")
	}
}

func TestPendingOutcome(t *testing.T) {
	scenario := TestScenario{Name: "later", Pending: "giantswarm/muster#1934: later"}
	passed := pendingOutcome(TestScenarioResult{Scenario: scenario, Result: ResultPassed})
	if passed.Result != ResultFailed || !strings.Contains(passed.Error, "remove the pending marker") {
		t.Errorf("a pending scenario that passes: %s %q, want FAILED asking to remove the marker", passed.Result, passed.Error)
	}
	for _, res := range []TestResult{ResultFailed, ResultError} {
		failed := pendingOutcome(TestScenarioResult{Scenario: scenario, Result: res, Error: "step 1 failed"})
		if failed.Result != ResultPending || !strings.Contains(failed.Error, "still pending") || !strings.Contains(failed.Error, "step 1 failed") {
			t.Errorf("a pending scenario that ends %s: %s %q, want PENDING with the failure", res, failed.Result, failed.Error)
		}
	}
	skipped := pendingOutcome(TestScenarioResult{Scenario: scenario, Result: ResultSkipped, Error: "no control plane"})
	if skipped.Result != ResultSkipped {
		t.Errorf("a skipped pending scenario became %s", skipped.Result)
	}
}

func TestPendingScenarioSchemaValidation(t *testing.T) {
	schemas := map[string]interface{}{
		"core_service_list": map[string]interface{}{"properties": map[string]interface{}{}},
	}
	steps := []TestStep{
		{ID: "unbuilt-core", Tool: "core_workflow_run_start", Args: map[string]interface{}{"workflow": "sdlc"}},
		{ID: "new-arg", Tool: "core_service_list", Args: map[string]interface{}{"organization": "bumblebee"}},
		{ID: "unbuilt-test", Tool: "test_github_requests"},
	}
	pending := ValidateScenariosAgainstSchema([]TestScenario{{Name: "later", Pending: "giantswarm/muster#1934: later", Steps: steps}}, schemaWithTools(schemas), false, false)
	if pending.TotalErrors != 0 {
		t.Fatalf("pending scenario has %d validation errors: %+v", pending.TotalErrors, pending.ScenarioResults[0].Errors)
	}
	if notes := pending.ScenarioResults[0].Notes; len(notes) != 2 {
		t.Errorf("notes = %v, want one for the unbuilt core tool and one for the unbuilt test tool", notes)
	}
	running := ValidateScenariosAgainstSchema([]TestScenario{{Name: "now", Steps: steps}}, schemaWithTools(schemas), false, false)
	if running.TotalErrors != 3 {
		t.Errorf("scenario that runs has %d validation errors, want 3", running.TotalErrors)
	}
}

func TestPendingScenarioTestToolTypoFails(t *testing.T) {
	step := TestStep{ID: "typo", Tool: "test_advance_clok"}
	result := validateStep(step, nil, true, false, false)
	if result.Valid || len(result.Errors) != 1 || !strings.Contains(result.Errors[0].Suggestion, TestToolAdvanceClock) {
		t.Fatalf("typo of a registered test tool: %+v, want an error suggesting %s", result, TestToolAdvanceClock)
	}
}

func TestEditDistance(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{{"", "", 0}, {"abc", "", 3}, {"kitten", "sitting", 3}, {"test_advance_clok", "test_advance_clock", 1}} {
		if got := editDistance(c.a, c.b); got != c.want {
			t.Errorf("editDistance(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// schemaWithTools wraps tool schemas the way schema.json nests them.
func schemaWithTools(tools map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{"properties": map[string]interface{}{"tools": map[string]interface{}{"properties": tools}}}
}
