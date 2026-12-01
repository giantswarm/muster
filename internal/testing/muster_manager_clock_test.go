package testing

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/clock"
	"github.com/giantswarm/muster/v5/internal/testing/mock"
)

func TestInstanceIntervals(t *testing.T) {
	require.Equal(t, IntervalsShort, instanceIntervals(nil))
	require.Equal(t, IntervalsShort, instanceIntervals(&MusterPreConfiguration{}))
	require.Equal(t, IntervalsProduction, instanceIntervals(&MusterPreConfiguration{Intervals: "Production"}))
}

func TestValidateIntervalsConfig(t *testing.T) {
	require.NoError(t, validateIntervalsConfig(nil))
	require.NoError(t, validateIntervalsConfig(&MusterPreConfiguration{}))
	require.NoError(t, validateIntervalsConfig(&MusterPreConfiguration{Intervals: "short"}))
	require.NoError(t, validateIntervalsConfig(&MusterPreConfiguration{Intervals: "production"}))
	require.ErrorContains(t, validateIntervalsConfig(&MusterPreConfiguration{Intervals: "fast"}), "pre_configuration.intervals must be")
}

// TestTimingEnv: both schedules give the process a clock control socket and
// the shortened resync; only the short one shortens the timers the clock
// reaches.
func TestTimingEnv(t *testing.T) {
	timing := instanceTiming{intervals: IntervalsShort, clockSocket: "/tmp/x/clock-1.sock"}
	short := strings.Join(timingEnv(timing), "\n")
	require.Contains(t, short, clock.EnvControlSocket+"=/tmp/x/clock-1.sock")
	require.Contains(t, short, "MUSTER_RECONCILER_RESYNC_INTERVAL=2s")
	for _, knob := range []string{"MUSTER_MCPSERVER_INITIAL_BACKOFF=1s", "MUSTER_MCPSERVER_MAX_BACKOFF=3s", "MUSTER_ORCHESTRATOR_RETRY_INTERVAL=1s", "MUSTER_ORCHESTRATOR_HEALTH_CHECK_INTERVAL=1s", "MUSTER_CORE_CATALOGUE_MAX_AGE=3s"} {
		require.Contains(t, short, knob)
	}

	timing.intervals = IntervalsProduction
	production := strings.Join(timingEnv(timing), "\n")
	require.Contains(t, production, clock.EnvControlSocket+"=/tmp/x/clock-1.sock")
	require.Contains(t, production, "MUSTER_RECONCILER_RESYNC_INTERVAL=2s")
	for _, knob := range []string{"MUSTER_MCPSERVER_INITIAL_BACKOFF", "MUSTER_MCPSERVER_MAX_BACKOFF", "MUSTER_ORCHESTRATOR_RETRY_INTERVAL", "MUSTER_ORCHESTRATOR_HEALTH_CHECK_INTERVAL", "MUSTER_CORE_CATALOGUE_MAX_AGE"} {
		require.NotContains(t, production, knob, "production intervals leave the clock-reachable timers on their defaults")
	}
	require.NotContains(t, production, clock.EnvStart, "a clock that follows the system time has no start")
	require.NotContains(t, production, clock.EnvOffset, "a first start has no offset")
}

// TestTimingEnvFreezesAndResumesTheClock: a frozen start and the offset of a
// restart reach the process.
func TestTimingEnvFreezesAndResumesTheClock(t *testing.T) {
	start := time.Date(2026, 11, 23, 9, 0, 0, 0, time.FixedZone("CET", 3600))
	env := strings.Join(timingEnv(instanceTiming{intervals: IntervalsShort, clockSocket: "/tmp/x/clock-1.sock", clockStart: start, clockOffset: 31 * time.Minute}), "\n")
	require.Contains(t, env, clock.EnvStart+"=2026-11-23T08:00:00Z")
	require.Contains(t, env, clock.EnvOffset+"=31m0s")
}

func TestInstanceClockStart(t *testing.T) {
	require.True(t, instanceClockStart(nil).IsZero())
	require.True(t, instanceClockStart(&MusterPreConfiguration{}).IsZero())
	start := time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)
	pre := &MusterPreConfiguration{InstanceEnvironment: InstanceEnvironment{Clock: &ClockConfig{Start: start}}}
	require.Equal(t, start, instanceClockStart(pre))
}

// TestMockOAuthClock: on a frozen scenario clock the authorization server
// stands at the same start and moves only with test_advance_clock.
func TestMockOAuthClock(t *testing.T) {
	require.Nil(t, mockOAuthClock(time.Time{}, false), "the server's default clock on the system time")

	own := mockOAuthClock(time.Time{}, true)
	require.IsType(t, &mock.MockClock{}, own)
	require.WithinDuration(t, time.Now(), own.Now(), time.Minute)

	start := time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)
	for _, useMockClock := range []bool{false, true} {
		frozen := mockOAuthClock(start, useMockClock)
		require.Equal(t, start, frozen.Now())
		frozen.(mock.Advancer).Advance(31 * time.Minute)
		require.Equal(t, start.Add(31*time.Minute), frozen.Now())
	}
}

func TestClockSocketPathIsShort(t *testing.T) {
	path := clockSocketPath("/tmp/muster-test-1234567890", 30042)
	require.Equal(t, filepath.Join("/tmp/muster-test-1234567890", "clock-30042.sock"), path)
	require.Less(t, len(path), 100, "a Unix socket path must stay under the platform limit")
}

func TestTokenCapable(t *testing.T) {
	require.False(t, (&MCPServerOAuthConfig{}).tokenCapable())
	require.True(t, (&MCPServerOAuthConfig{Required: true}).tokenCapable())
	require.True(t, (&MCPServerOAuthConfig{MockOAuthServerRef: "idp"}).tokenCapable())
	require.True(t, (&MCPServerOAuthConfig{TrustIssuerRef: "idp"}).tokenCapable())
}

// TestFaultToolsRefuseWithoutAnInstance: the argument checks and the
// no-instance guard of the fault and clock tools.
func TestFaultToolsRefuseWithoutAnInstance(t *testing.T) {
	h := &TestToolsHandler{logger: NewStdoutLogger(false, false)}
	ctx := context.Background()

	_, err := h.HandleTestTool(ctx, TestToolAdvanceClock, map[string]interface{}{})
	require.ErrorContains(t, err, "duration argument is required")
	_, err = h.HandleTestTool(ctx, TestToolAdvanceClock, map[string]interface{}{"duration": "soon"})
	require.ErrorContains(t, err, "invalid duration")
	_, err = h.HandleTestTool(ctx, TestToolAdvanceClock, map[string]interface{}{"duration": "-1m"})
	require.ErrorContains(t, err, "duration must be a positive duration")
	_, err = h.HandleTestTool(ctx, TestToolAdvanceClock, map[string]interface{}{"duration": "1m"})
	require.ErrorContains(t, err, "not available")

	for _, step := range []any{0, 0.0, -1, "-1m", "0", "0s", ""} {
		_, err = h.HandleTestTool(ctx, TestToolAdvanceClock, map[string]any{"duration": "1m", "step": step})
		require.ErrorContains(t, err, "step must be a positive duration")
	}

	_, err = h.HandleTestTool(ctx, TestToolAdvanceClock, map[string]any{"duration": "1m", "step": "bad"})
	require.ErrorContains(t, err, "invalid step")

	_, err = h.HandleTestTool(ctx, TestToolRedeployMockServer, map[string]interface{}{})
	require.ErrorContains(t, err, "server argument is required")
	_, err = h.HandleTestTool(ctx, TestToolRedeployMockServer, map[string]interface{}{"server": "x"})
	require.ErrorContains(t, err, "not available")

	_, err = h.HandleTestTool(ctx, TestToolSetMockServerAuth, map[string]interface{}{"required": true})
	require.ErrorContains(t, err, "server argument is required")
	_, err = h.HandleTestTool(ctx, TestToolSetMockServerAuth, map[string]interface{}{"server": "x"})
	require.ErrorContains(t, err, "required argument is required")
	_, err = h.HandleTestTool(ctx, TestToolSetMockServerAuth, map[string]interface{}{"server": "x", "required": true})
	require.ErrorContains(t, err, "not available")

	for _, name := range []string{TestToolAdvanceClock, TestToolRedeployMockServer, TestToolSetMockServerAuth} {
		require.True(t, IsTestTool(name), name)
	}
}

// TestAdvanceClockWithoutAServingProcess: an instance whose muster serve does
// not serve the control socket -- a release before the clock -- is reported
// as such, and no mock clock is moved.
func TestAdvanceClockWithoutAServingProcess(t *testing.T) {
	m := newStorageTestManager(t)
	inst := &MusterInstance{ID: "inst", ClockSocketPath: filepath.Join(t.TempDir(), "clock.sock")}
	h := NewTestToolsHandler(m, inst, false, m.logger)
	_, err := h.HandleTestTool(context.Background(), TestToolAdvanceClock, map[string]interface{}{"duration": "1m"})
	require.ErrorContains(t, err, "exposes no controllable clock")
	require.Zero(t, inst.ClockOffset)

	inst.ClockSocketPath = ""
	_, err = h.HandleTestTool(context.Background(), TestToolAdvanceClock, map[string]interface{}{"duration": "1m"})
	require.ErrorContains(t, err, "no clock control socket")
}

// TestSetMockServerAuthNamesTheMissingValidator: a plain mock cannot be
// flipped and the error says what the scenario has to configure.
func TestSetMockServerAuthNamesTheMissingValidator(t *testing.T) {
	m := newStorageTestManager(t)
	inst := &MusterInstance{ID: "inst"}
	h := NewTestToolsHandler(m, inst, false, m.logger)
	_, err := h.HandleTestTool(context.Background(), TestToolSetMockServerAuth, map[string]interface{}{"server": "ghost", "required": true})
	require.ErrorContains(t, err, "not found")
	_, err = h.HandleTestTool(context.Background(), TestToolRedeployMockServer, map[string]interface{}{"server": "ghost"})
	require.ErrorContains(t, err, "not found")
}
