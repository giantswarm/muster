package runstore

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testDryRuns checks what a store keeps of dry runs: the flag, which lists
// filter on and open counts carry, the held write of a step, and that an
// occurrence starts a live run of a subject a dry run is open for.
func testDryRuns(t *testing.T, s Store) {
	ctx := context.Background()
	live := newRun("org-a", "sdlc", StatusRunning, t0)
	live.LeaseOwner, live.LeaseUntil = "replica-a", at(t0.Add(time.Minute))
	dry := newRun("org-a", "sdlc", StatusWaiting, t0.Add(time.Second))
	dry.DryRun, dry.Subject = true, "item-1"
	for _, r := range []*Run{live, dry} {
		require.NoError(t, s.Create(ctx, r))
	}

	got, err := s.Get(ctx, dry.ID)
	require.NoError(t, err)
	assert.True(t, got.DryRun)
	assertSameRun(t, dry, got)

	list := func(dryRun *bool) []string {
		page, err := s.List(ctx, ListOptions{Namespaces: []string{"org-a"}, DryRun: dryRun})
		require.NoError(t, err)
		var ids []string
		for _, r := range page.Runs {
			ids = append(ids, r.ID)
		}
		return ids
	}
	yes, no := true, false
	assert.Equal(t, []string{dry.ID}, list(&yes), "the dry runs")
	assert.Equal(t, []string{live.ID}, list(&no), "the live runs")
	assert.Equal(t, []string{dry.ID, live.ID}, list(nil), "both")
	page, err := s.List(ctx, ListOptions{Namespaces: []string{"org-a"}, DryRun: &yes})
	require.NoError(t, err)
	assert.True(t, page.Runs[0].DryRun, "a page shows whether a run is dry")

	counts, err := s.OpenCounts(ctx)
	require.NoError(t, err)
	assert.ElementsMatch(t, []OpenCount{
		{Namespace: "org-a", Workflow: "sdlc", Status: StatusRunning, Count: 1},
		{Namespace: "org-a", Workflow: "sdlc", Status: StatusWaiting, DryRun: true, Count: 1},
	}, counts)

	held := json.RawMessage(`{"idempotency_key":"k","destructive_hint":true,"idempotent_hint":false,"position":0}`)
	step := Step{RunID: live.ID, Seq: 1, StepID: "write", Tool: "x_write", Status: "held", Attempt: 1,
		Input: json.RawMessage(`{"a":1}`), Held: held}
	_, err = s.Checkpoint(ctx, "replica-a", live, []Step{step}, nil)
	require.NoError(t, err)
	steps, err := s.Steps(ctx, live.ID)
	require.NoError(t, err)
	require.Len(t, steps, 1)
	assert.Equal(t, "held", steps[0].Status)
	assert.JSONEq(t, string(held), string(steps[0].Held))

	sub := boardSubscription(t, "b-dry")
	require.NoError(t, s.Subscribe(ctx, []*Subscription{sub}, t0))
	claimed, err := s.ClaimSubscriptions(ctx, "replica-a", t0, 30*time.Second, 1)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	liveStart := itemRun("item-1")
	out, err := s.Deliver(ctx, "replica-a", sub.ID, Settlement{At: t0, NextPoll: t0.Add(time.Minute), Success: true,
		Condition: SubscriptionObserving, Deliveries: []Delivery{{EventID: "e1", Starts: []Start{{Run: liveStart}}}}})
	require.NoError(t, err)
	require.Len(t, out.Started, 1, "an open dry run of the subject does not take a live run's occurrence")
	assert.Equal(t, liveStart.ID, out.Started[0].ID)
}

// TestPostgresMigratesRunsOfVersionThree reads the runs and steps kept
// before dry runs as live runs whose steps held nothing.
func TestPostgresMigratesRunsOfVersionThree(t *testing.T) {
	opts := testDatabase(t, false)
	ctx := context.Background()
	saved := migrations
	t.Cleanup(func() { migrations = saved })

	migrations = saved[:3]
	v3, err := OpenPostgres(ctx, opts)
	require.NoError(t, err)
	run := newRun("muster", "a", StatusRunning, t0)
	// The run and its step as version 3 inserted them: the columns it had.
	require.NoError(t, pgx.BeginFunc(ctx, v3.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO `+runsTable+` (id, namespace, workflow, spec, status, starter, created_at)
			VALUES ($1, $2, $3, $4, $5, '{}', $6)`, run.ID, run.Namespace, run.Workflow, string(run.Spec), string(run.Status), run.CreatedAt); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO `+stepsTable+` (run_id, run_created_at, seq, step_id, status, attempt)
			VALUES ($1, $2, 1, 'write', 'completed', 1)`, run.ID, run.CreatedAt)
		return err
	}))
	v3.Close()

	migrations = saved
	s, err := OpenPostgres(ctx, opts)
	require.NoError(t, err)
	t.Cleanup(s.Close)
	got, err := s.Get(ctx, run.ID)
	require.NoError(t, err)
	assert.False(t, got.DryRun)
	steps, err := s.Steps(ctx, run.ID)
	require.NoError(t, err)
	require.Len(t, steps, 1)
	assert.Nil(t, steps[0].Held)
}
