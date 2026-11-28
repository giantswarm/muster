package testing

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// scriptedLease answers holder reads from a script: the nth read after the
// kill returns after[n] (the last one from then on).
type scriptedLease struct {
	found  bool
	before string
	after  []string
	killed bool
	reads  int
}

func (s *scriptedLease) holder(context.Context) (string, bool, error) {
	if !s.killed {
		return s.before, s.found, nil
	}
	h := s.after[min(s.reads, len(s.after)-1)]
	s.reads++
	return h, s.found, nil
}

func TestLeaderLossKillsTheHolderWaitsForAnotherAndBringsItBack(t *testing.T) {
	lease := &scriptedLease{found: true, before: "replica-1", after: []string{"replica-1", "", "replica-0"}}
	var events []string
	loss := leaderLoss{
		lease:  "muster",
		holder: lease.holder,
		kill: func(_ context.Context, who string) error {
			lease.killed = true
			events = append(events, "kill "+who)
			return nil
		},
		restart: func(_ context.Context, who string) error {
			events = append(events, "restart "+who)
			return nil
		},
		timeout: 10 * time.Second,
		poll:    time.Millisecond,
	}
	oldLeader, newLeader, err := loss.run(context.Background())
	require.NoError(t, err)
	require.Equal(t, "replica-1", oldLeader)
	require.Equal(t, "replica-0", newLeader)
	require.Equal(t, []string{"kill replica-1", "restart replica-1"}, events, "killed, then back once another holds the Lease")
	require.Equal(t, 3, lease.reads, "an expired holder and no holder are not a new leader")
}

func TestLeaderLossFailures(t *testing.T) {
	noop := func(context.Context, string) error { return nil }
	run := func(l leaderLoss) error {
		l.lease, l.timeout, l.poll = "muster", 20*time.Millisecond, time.Millisecond
		if l.kill == nil {
			l.kill = noop
		}
		if l.restart == nil {
			l.restart = noop
		}
		_, _, err := l.run(context.Background())
		return err
	}
	require.ErrorContains(t, run(leaderLoss{holder: (&scriptedLease{}).holder}), "no Lease muster in the instance's namespace")
	require.ErrorContains(t, run(leaderLoss{holder: (&scriptedLease{found: true}).holder}), "nobody holds Lease muster")
	require.ErrorContains(t, run(leaderLoss{holder: func(context.Context) (string, bool, error) { return "", false, errors.New("api down") }}), "api down")
	require.ErrorContains(t, run(leaderLoss{
		holder: (&scriptedLease{found: true, before: "replica-0"}).holder,
		kill:   func(context.Context, string) error { return errors.New("no such process") },
	}), "killing the leader replica-0: no such process")

	stuck := &scriptedLease{found: true, before: "replica-0", after: []string{"replica-0"}}
	restarted := false
	err := run(leaderLoss{
		holder:  stuck.holder,
		kill:    func(context.Context, string) error { stuck.killed = true; return nil },
		restart: func(context.Context, string) error { restarted = true; return nil },
	})
	require.ErrorContains(t, err, `no other replica took Lease muster within 20ms of killing replica-0 (holder: "replica-0")`)
	require.True(t, restarted, "the killed replica comes back even when nobody took over")

	took := &scriptedLease{found: true, before: "replica-0", after: []string{"replica-1"}}
	err = run(leaderLoss{
		holder:  took.holder,
		kill:    func(context.Context, string) error { took.killed = true; return nil },
		restart: func(context.Context, string) error { return errors.New("port taken") },
	})
	require.ErrorContains(t, err, "bringing replica-0 back: port taken")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	waiting := &scriptedLease{found: true, before: "replica-0", after: []string{"replica-0"}}
	_, _, err = leaderLoss{lease: "muster", holder: waiting.holder, timeout: time.Minute, poll: time.Millisecond,
		kill: func(context.Context, string) error { waiting.killed = true; return nil }, restart: noop}.run(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

func TestLoseLeaderTool(t *testing.T) {
	ctx := context.Background()
	bare := &TestToolsHandler{logger: NewSilentLogger(false, false)}
	_, err := bare.HandleTestTool(ctx, TestToolLoseLeader, map[string]interface{}{})
	require.ErrorContains(t, err, "not available")
	require.True(t, IsTestTool(TestToolLoseLeader))

	m := newStorageTestManager(t)
	h := NewTestToolsHandler(m, &MusterInstance{ID: "fs"}, false, m.logger)
	_, err = h.HandleTestTool(ctx, TestToolLoseLeader, map[string]interface{}{})
	require.ErrorContains(t, err, "declare pre_configuration.mode: kubernetes")
	_, err = h.HandleTestTool(ctx, TestToolLoseLeader, map[string]interface{}{"lease": 3})
	require.ErrorContains(t, err, "lease")
}
