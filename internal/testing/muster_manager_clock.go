package testing

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/giantswarm/muster/v5/internal/clock"
	"github.com/giantswarm/muster/v5/internal/testing/mock"
)

// Interval schedules an instance's lifecycle timers run on, selected by
// pre_configuration.intervals.
const (
	// IntervalsShort (the default) runs the reconnect backoff, the
	// orchestrator's retry and health ticks, the reconciler's resync and the
	// core catalogue's age in seconds through environment knobs, so a
	// scenario sees them act within its wait_for_state budgets.
	IntervalsShort = "short"
	// IntervalsProduction keeps every timer the controllable clock reaches on
	// its production default (a 30 s initial backoff capped at 2 min, 30 s
	// retry and health ticks, a 5 min capability poll, a 5 min catalogue
	// age); a scenario moves them with test_advance_clock. The reconciler's
	// resync stays shortened (see timingEnv).
	IntervalsProduction = "production"
)

// instanceIntervals returns the interval schedule a pre-configuration asks
// for, IntervalsShort when it names none.
func instanceIntervals(config *MusterPreConfiguration) string {
	if config == nil || config.Intervals == "" {
		return IntervalsShort
	}
	return strings.ToLower(config.Intervals)
}

// validateIntervalsConfig rejects an intervals value the harness does not know.
func validateIntervalsConfig(config *MusterPreConfiguration) error {
	if config == nil || config.Intervals == "" {
		return nil
	}
	switch instanceIntervals(config) {
	case IntervalsShort, IntervalsProduction:
		return nil
	default:
		return fmt.Errorf("pre_configuration.intervals must be %q or %q, got %q", IntervalsShort, IntervalsProduction, config.Intervals)
	}
}

// scenarioClock is an instance's clock as the harness reads it: the system
// time plus how far the scenario has advanced muster's clock (the
// instance's ClockOffset). The mock MCP servers stamp the calls they record
// with it, so a recorded `at` and the times muster keeps agree. The mocks
// take its Now as a function, so a clock that stands still between
// advances can replace it without them changing.
type scenarioClock struct {
	offset atomic.Int64
}

// Now returns the system time plus the offset.
func (c *scenarioClock) Now() time.Time {
	return time.Now().Add(time.Duration(c.offset.Load()))
}

// setOffset records how far muster's clock has been advanced in total.
func (c *scenarioClock) setOffset(total time.Duration) {
	c.offset.Store(int64(total))
}

// scenarioClockFor returns the scenario clock of an instance, created on
// first use: before the mocks start, which take its Now. It goes with the
// instance's mocks (stopMockHTTPServers).
func (m *musterInstanceManager) scenarioClockFor(instanceID string) *scenarioClock {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.scenarioClocks == nil {
		m.scenarioClocks = make(map[string]*scenarioClock)
	}
	c := m.scenarioClocks[instanceID]
	if c == nil {
		c = &scenarioClock{}
		m.scenarioClocks[instanceID] = c
	}
	return c
}

// instanceTiming is what startMusterProcess needs to know about time for one
// instance; a restart runs the new process on the same values and the
// scenario's offset.
type instanceTiming struct {
	// intervals is IntervalsShort or IntervalsProduction.
	intervals string
	// clockSocket is the Unix socket the process serves its clock control on.
	clockSocket string
	// clockStart freezes the process's clock at pre_configuration.clock.start;
	// zero to follow the system time.
	clockStart time.Time
	// clockOffset is how far the scenario has advanced the clock; the
	// process starts at it.
	clockOffset time.Duration
}

// instanceClockStart returns the instant a pre-configuration freezes the
// clock at, zero when it does not.
func instanceClockStart(config *MusterPreConfiguration) time.Time {
	if config == nil || config.Clock == nil {
		return time.Time{}
	}
	return config.Clock.Start
}

// clockSocketPath names the clock control socket of the instance on port.
// It lives in the harness's temporary directory under a short name: a Unix
// socket path is limited to about a hundred bytes, which an instance's
// configuration directory (named after the scenario) can exceed.
func clockSocketPath(tempDir string, port int) string {
	return filepath.Join(tempDir, fmt.Sprintf("clock-%d.sock", port))
}

// timingEnv returns the environment that puts an instance's timers on the
// selected schedule and gives it a controllable clock.
func timingEnv(timing instanceTiming) []string {
	env := []string{
		clock.EnvControlSocket + "=" + timing.clockSocket,
		// Two resync ticks fit in a wait of a few seconds, so a scenario can
		// assert that a reconcile the reconciler must perform once -- the
		// stop of a suspended server -- stays done across them (production:
		// 10 min). Shortened on both schedules: scenarios on the production
		// one rely on it too. On a frozen clock it ticks only when advanced.
		"MUSTER_RECONCILER_RESYNC_INTERVAL=2s",
	}
	if !timing.clockStart.IsZero() {
		env = append(env, clock.EnvStart+"="+timing.clockStart.UTC().Format(time.RFC3339Nano))
	}
	if timing.clockOffset > 0 {
		env = append(env, clock.EnvOffset+"="+timing.clockOffset.String())
	}
	if timing.intervals == IntervalsProduction {
		return env
	}
	return append(env,
		// Under parallel load a first connect to a mock endpoint can fail
		// transiently; with production timing that costs 30s initial backoff
		// plus up to a 30s orchestrator tick before the retry, blowing past
		// scenario wait_for_state budgets. Fast-retry inside the harness so
		// transient failures recover in seconds.
		"MUSTER_MCPSERVER_INITIAL_BACKOFF=1s",
		// A cap three times the initial backoff: the third and fourth failure
		// both wait 3s (instead of 4s and 8s), so a scenario sees the cap bite
		// within seconds and can assert on the exact schedule.
		"MUSTER_MCPSERVER_MAX_BACKOFF=3s",
		"MUSTER_ORCHESTRATOR_RETRY_INTERVAL=1s",
		// Three failed probes turn a server unhealthy, so a scenario sees the
		// health loop act on a dead backend within seconds. The probe's pings
		// pass the mock servers' outage gate uncounted (mock/outage.go), so a
		// scenario that arms N failed requests still sees N failed attempts.
		"MUSTER_ORCHESTRATOR_HEALTH_CHECK_INTERVAL=1s",
		// A 5 s delayed mock tool call ages the core catalogue past this, so
		// a scenario sees the read after it refresh the catalogue in the
		// background within seconds (production: 5 min).
		"MUSTER_CORE_CATALOGUE_MAX_AGE=3s",
		// The aggregator's capability poll stays at its production 5 min on
		// both schedules: shortened, it would re-list every mock of every
		// scenario every few seconds and count against the outage gates and
		// request budgets scenarios arm. A scenario about it advances the
		// clock (mcpserver-capability-poll-after-silent-redeploy-sso).
	)
}

// mockOAuthClock returns the clock of a mock authorization server: on a
// frozen scenario clock (start set) a mock clock at the same start, so its
// tokens are stamped on the scenario's instants and test_advance_clock moves
// it with muster's; with use_mock_clock one of its own at the system time
// (test_advance_oauth_clock); otherwise nil, the server's default clock on
// the system time, which test_advance_clock moves too.
func mockOAuthClock(start time.Time, useMockClock bool) mock.Clock {
	switch {
	case !start.IsZero():
		return mock.NewMockClock(start)
	case useMockClock:
		return mock.NewMockClock(time.Time{})
	default:
		return nil
	}
}
