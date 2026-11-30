package testing

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/clock"
	"github.com/giantswarm/muster/v5/internal/testing/mock"
)

// Exercise the real tool, socket, timers and recording mock together. The
// process clock is chosen once at startup, so each case runs in a fresh copy
// of the test binary with the same clock environment as a scenario.
func TestAdvanceClockTimedCalls(t *testing.T) {
	const caseEnv = "MUSTER_TEST_TIMED_CALLS_CASE"
	start := time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)
	minutes := make([]int, 30)
	for i := range minutes {
		minutes[i] = i + 1
	}
	for _, tc := range []struct {
		name   string
		step   string
		before time.Duration // offset at the beginning of this advance
		want   []int         // elapsed minutes at each poll and tick
	}{
		{name: "one_jump", want: []int{30}},
		{name: "each_minute", step: "1m", want: minutes},
		{name: "coalesced", step: "12m", before: 5 * time.Minute, want: []int{12, 24, 30}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if os.Getenv(caseEnv) != tc.name {
				path, err := os.Executable()
				require.NoError(t, err)
				dir, err := os.MkdirTemp("", "clk")
				require.NoError(t, err)
				t.Cleanup(func() { _ = os.RemoveAll(dir) })
				cmd := exec.CommandContext(t.Context(), path, "-test.run=^TestAdvanceClockTimedCalls$/^"+tc.name+"$") //nolint:gosec // re-exec this test binary
				cmd.Env = append(os.Environ(), caseEnv+"="+tc.name,
					clock.EnvControlSocket+"="+filepath.Join(dir, "c.sock"),
					clock.EnvStart+"="+start.Format(time.RFC3339Nano), clock.EnvOffset+"=0s")
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, "%s", out)
				return
			}
			stop, err := clock.StartControl()
			require.NoError(t, err)
			t.Cleanup(stop)
			f := newMockCallsFixtureAt(t, start)
			inst := f.h.currentInstance
			inst.ClockSocketPath = os.Getenv(clock.EnvControlSocket)
			oauth := f.addOAuthClock()
			if tc.before > 0 {
				f.tool(t, TestToolAdvanceClock, map[string]any{"duration": tc.before.String()})
			}
			entered := start.Add(tc.before)
			f.call(t, "check", "", nil) // the poll on entry
			ticker := clock.Process().NewTicker(time.Minute)
			defer ticker.Stop()
			type observation struct {
				at, tokenTime, tick time.Time
				err                 error
			}
			polls := make(chan observation, 30)
			var poll func()
			poll = func() {
				at, tokenTime := clock.Now(), oauth.Now()
				_, err := f.caller.CallTool(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "check"}})
				select {
				case tick := <-ticker.C():
					polls <- observation{at, tokenTime, tick, err}
				case <-t.Context().Done():
					return
				}
				clock.Process().AfterFunc(time.Minute, poll)
			}
			clock.Process().AfterFunc(time.Minute, poll)

			args := map[string]any{"duration": "30m"}
			if tc.step != "" {
				args["step"] = tc.step
			}
			answer := f.tool(t, TestToolAdvanceClock, args)
			require.Equal(t, len(tc.want), answer["landings"])
			target := (tc.before + 30*time.Minute).String()
			require.Equal(t, target, answer["offset"])
			require.Equal(t, map[string]any{"replica-0": target}, answer["replica_offsets"])
			if tc.step == "" {
				// A plain jump returns as soon as the clock advances.
				f.tool(t, TestToolWaitIdle, nil)
			}
			require.Equal(t, []string{"idp"}, answer["oauth_servers_advanced"])
			report := f.tool(t, TestToolGetMockCalls, map[string]any{"server": "fixture", "tool": "check"})
			require.Equal(t, len(tc.want)+1, report["count"])
			require.Equal(t, entered.Format(time.RFC3339Nano), jsonPathOf(t, report, "calls.0.at"))
			require.Len(t, polls, len(tc.want))
			for i, minute := range tc.want {
				want := entered.Add(time.Duration(minute) * time.Minute)
				p := <-polls
				require.NoError(t, p.err)
				require.Equal(t, want, p.at)
				require.Equal(t, want, p.tokenTime)
				require.Equal(t, want, p.tick)
				require.Equal(t, want.Format(time.RFC3339Nano), jsonPathOf(t, report, fmt.Sprintf("calls.%d.at", i+1)))
			}
		})
	}
}

func (f *mockCallsFixture) addOAuthClock() *mock.MockClock {
	inst := f.h.currentInstance
	inst.MockOAuthServers = map[string]*MockOAuthServerInfo{"idp": {}}
	oauth := mock.NewMockClock(inst.ClockStart)
	f.manager.mockOAuthServers = map[string]map[string]*mock.OAuthServer{
		inst.ID: {"idp": mock.NewOAuthServer(mock.OAuthServerConfig{Clock: oauth})},
	}
	return oauth
}

func TestAdvanceClockLandingLimit(t *testing.T) {
	start := time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)
	f := newMockCallsFixtureAt(t, start)
	inst := f.h.currentInstance
	recorder := f.manager.scenarioClockFor(inst.ID, start)
	oauth := f.addOAuthClock()
	var requests atomic.Int64
	inst.ClockSocketPath = newTestClockSocket(t, func(verb string) string {
		requests.Add(1)
		return "error: unexpected command " + verb
	})
	for _, tc := range []struct{ duration, step, count string }{
		{"5000001ns", "1us", "5001"}, // a one-nanosecond final landing
		{"2562047h47m16.854775807s", "2ns", "4611686018427387904"},
	} {
		_, err := f.h.HandleTestTool(t.Context(), TestToolAdvanceClock, map[string]any{"duration": tc.duration, "step": tc.step})
		require.ErrorContains(t, err, tc.count+" landings (limit 5000)")
		require.Zero(t, requests.Load())
		require.Zero(t, inst.ClockOffset)
		require.Equal(t, start, recorder.Now())
		require.Equal(t, start, oauth.Now())
	}
	_, err := f.h.HandleTestTool(t.Context(), TestToolAdvanceClock, map[string]any{"duration": "5ms", "step": "1us"})
	require.ErrorContains(t, err, "unexpected command offset", "exactly 5000 landings pass the limit check")
}

// The second landing fails after a successful one. The replica may refuse,
// advance and lose its reply, or fail only when asked whether work is idle.
func TestAdvanceClockFailedLanding(t *testing.T) {
	start := time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		failure  string
		landings int
	}{
		{"refused", 1},
		{"lost reply", 2},
		{"idle failed", 2},
	} {
		t.Run(tc.failure, func(t *testing.T) {
			f := newMockCallsFixtureAt(t, start)
			inst := f.h.currentInstance
			oauth := f.addOAuthClock()
			recorder := f.manager.scenarioClockFor(inst.ID, start)
			var offset time.Duration
			inst.ClockSocketPath = newTestClockSocket(t, func(verb string) string {
				switch verb {
				case "offset":
					return "ok " + offset.String()
				case "advance 1m0s":
					if offset == time.Minute {
						// A callback can see either mock before the advance replies.
						at := start.Add(2 * time.Minute)
						if !recorder.Now().Equal(at) || !oauth.Now().Equal(at) {
							return "error: mocks did not see the landing"
						}
						if tc.failure == "refused" {
							return "error: refused"
						}
					}
					offset += time.Minute
					if offset == 2*time.Minute && tc.failure == "lost reply" {
						return "error: lost reply"
					}
					return "ok " + offset.String()
				case "idle":
					if offset == 2*time.Minute && tc.failure == "idle failed" {
						return "error: idle failed"
					}
					return "ok idle"
				default:
					return "error: unexpected command " + verb
				}
			})
			_, err := f.h.HandleTestTool(t.Context(), TestToolAdvanceClock, map[string]any{"duration": "2m", "step": "1m"})
			want := time.Duration(tc.landings) * time.Minute
			require.ErrorContains(t, err, "error: "+tc.failure)
			require.ErrorContains(t, err, fmt.Sprintf("%d/2 landings reached by all replicas, scenario offset %s (%s remaining)", tc.landings, want, 2*time.Minute-want))
			observed, err := clock.RemoteOffset(inst.ClockSocketPath)
			require.NoError(t, err)
			require.Equal(t, want, observed)
			require.Equal(t, want, inst.ClockOffset)
			require.Equal(t, start.Add(want), recorder.Now())
			require.Equal(t, start.Add(want), oauth.Now())
		})
	}
}

func TestAdvanceClockAttemptsEveryReplica(t *testing.T) {
	start := time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)
	f := newMockCallsFixtureAt(t, start)
	inst := f.h.currentInstance
	oauth := f.addOAuthClock()
	socket := func(refusal string) string {
		var offset time.Duration
		return newTestClockSocket(t, func(verb string) string {
			switch verb {
			case "offset":
				return "ok " + offset.String()
			case "advance 1m0s":
				if offset == time.Minute && refusal != "" {
					return "error: " + refusal
				}
				offset += time.Minute
				return "ok " + offset.String()
			case "idle":
				return "ok idle"
			default:
				return "error: unexpected command " + verb
			}
		})
	}
	inst.ClockSocketPath = socket("first refusal")
	inst.Replicas = []*ReplicaInstance{
		{ID: "replica-1", ClockSocketPath: socket("second refusal")},
		{ID: "replica-2", ClockSocketPath: socket("")},
	}
	_, err := f.h.HandleTestTool(t.Context(), TestToolAdvanceClock, map[string]any{"duration": "3m", "step": "1m"})
	require.ErrorContains(t, err, "1/3 landings reached by all replicas, scenario offset 2m0s (1m0s remaining)")
	require.ErrorContains(t, err, "first refusal")
	require.ErrorContains(t, err, "second refusal")
	for i, want := range []time.Duration{time.Minute, time.Minute, 2 * time.Minute} {
		require.ErrorContains(t, err, fmt.Sprintf("replica-%d:%s", i, want))
		offset, readErr := clock.RemoteOffset(replicaView(inst, i).ClockSocketPath)
		require.NoError(t, readErr)
		require.Equal(t, want, offset)
	}
	require.Equal(t, 2*time.Minute, inst.ClockOffset)
	require.Equal(t, start.Add(2*time.Minute), f.manager.scenarioClockFor(inst.ID, start).Now())
	require.Equal(t, start.Add(2*time.Minute), oauth.Now())

	// A later call diagnoses the split before advancing any replica again.
	_, err = f.h.HandleTestTool(t.Context(), TestToolAdvanceClock, map[string]any{"duration": "1m"})
	require.ErrorContains(t, err, "checking replica clocks before advance")
	require.ErrorContains(t, err, "replica-2:2m0s")
}

func TestAdvanceClockPlainJumpSkipsIdle(t *testing.T) {
	m := newStorageTestManager(t)
	inst := replicatedInstance()
	h := NewTestToolsHandler(m, inst, false, m.logger)
	for i, view := range replicaViews(inst) {
		offset := inst.ClockOffset
		view.ClockSocketPath = newTestClockSocket(t, func(verb string) string {
			switch verb {
			case "offset":
				return "ok " + offset.String()
			case "advance 24h0m0s":
				offset += 24 * time.Hour
				return "ok " + offset.String()
			default:
				return "error: unexpected command " + verb
			}
		})
		storeReplicaView(inst, i, view)
	}
	result, err := h.HandleTestTool(t.Context(), TestToolAdvanceClock, map[string]any{"duration": "24h"})
	require.NoError(t, err)
	answer := result.(map[string]any)
	require.Equal(t, 1, answer["landings"])
	require.Equal(t, map[string]any{"replica-0": "24h1m0s", "replica-1": "24h1m0s", "replica-2": "24h1m0s"}, answer["replica_offsets"])
}

func TestAdvanceClockCancelledBeforeLanding(t *testing.T) {
	m := newStorageTestManager(t)
	inst := &MusterInstance{ID: "inst", ClockOffset: time.Minute, ClockSocketPath: newTestClockSocket(t, func(verb string) string {
		if verb == "offset" {
			return "ok 1m"
		}
		return "error: unexpected command " + verb
	})}
	h := NewTestToolsHandler(m, inst, false, m.logger)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := h.HandleTestTool(ctx, TestToolAdvanceClock, map[string]any{"duration": "30m", "step": "1m"})
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "0/30 landings reached by all replicas, scenario offset 1m0s (30m0s remaining)")
}
