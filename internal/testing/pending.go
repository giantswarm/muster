package testing

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// runScenario runs a scenario, or reports it pending without running it.
//
// A pending scenario specifies a feature that does not exist yet. It runs
// only when the run includes pending scenarios (--include-pending) or names
// it (--scenario). Run, it stays pending when it fails; when it passes, the
// marker is stale and the run fails until the pull request that made it pass
// removes the marker.
func (r *testRunner) runScenario(ctx context.Context, scenario TestScenario, config TestConfiguration) TestScenarioResult {
	if scenario.Pending == "" {
		return r.executeScenario(ctx, scenario, config)
	}
	if !runsPending(scenario, config) {
		now := time.Now()
		return TestScenarioResult{
			Scenario:  scenario,
			Result:    ResultPending,
			StartTime: now,
			EndTime:   now,
			Error:     scenario.Pending,
		}
	}
	return pendingOutcome(r.executeScenario(ctx, scenario, config))
}

// runsPending says whether a pending scenario runs in this run.
func runsPending(scenario TestScenario, config TestConfiguration) bool {
	return config.IncludePending || config.Scenario == scenario.Name
}

// pendingOutcome judges the result of a pending scenario that ran: a failure
// is what is expected of it, a pass means the marker must go.
func pendingOutcome(result TestScenarioResult) TestScenarioResult {
	switch result.Result {
	case ResultPassed:
		result.Result = ResultFailed
		result.Error = fmt.Sprintf("passed while marked pending (%s): remove the pending marker", result.Scenario.Pending)
	case ResultFailed, ResultError:
		reason := result.Error
		if reason == "" {
			reason = string(result.Result)
		}
		result.Result = ResultPending
		result.Error = fmt.Sprintf("still pending (%s): %s", result.Scenario.Pending, reason)
	}
	return result
}

// validatePendingMarker checks the form of a pending marker: the slice whose
// pull request makes the scenario pass, and why it cannot pass before.
func validatePendingMarker(pending string) error {
	if pending == "" {
		return nil
	}
	slice, reason, ok := strings.Cut(pending, ": ")
	if !ok || strings.TrimSpace(slice) == "" || strings.TrimSpace(reason) == "" {
		return fmt.Errorf("pending must read \"<slice>: <reason>\", e.g. \"giantswarm/muster#1934: durable runs do not exist yet\", got %q", pending)
	}
	return nil
}
