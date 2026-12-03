package runstore

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// follower reads the run events the way a subscriber does: from the head,
// on from the position of the last event read or, when none was, the head.
type follower struct {
	s      *Postgres
	cursor EventPosition
	seen   []int64
}

func newFollower(t *testing.T, s *Postgres) *follower {
	t.Helper()
	b, err := s.EventBounds(context.Background())
	require.NoError(t, err)
	return &follower{s: s, cursor: b.Head}
}

// read reads once and returns the seqs it found.
func (f *follower) read(t *testing.T) []int64 {
	t.Helper()
	ctx := context.Background()
	b, err := f.s.EventBounds(ctx)
	require.NoError(t, err)
	events, err := f.s.Events(ctx, EventFilter{After: f.cursor, Upto: b.Head})
	require.NoError(t, err)
	got := []int64{}
	for _, e := range events {
		got = append(got, e.Seq)
		f.cursor = e.Position()
	}
	if f.cursor.Before(b.Head) {
		f.cursor = b.Head
	}
	f.seen = append(f.seen, got...)
	return got
}

// appendIn appends one event of run in tx and returns its seq.
func appendIn(t *testing.T, tx pgx.Tx, run *Run) int64 {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, insertEvents(ctx, tx, run.CreatedAt, []Event{eventOf(run, EventStarted, t0)}))
	var seq int64
	require.NoError(t, tx.QueryRow(ctx, "SELECT currval('"+eventsSeq+"')").Scan(&seq))
	return seq
}

// TestPostgresEventsNeverPassAnEventStillBeingAppended commits two
// transactions' events out of the order of their seqs, both ways round, and
// follows them: an event committed later with a lower seq is still read,
// and every event is read once.
func TestPostgresEventsNeverPassAnEventStillBeingAppended(t *testing.T) {
	s := openTestPostgres(t, true)
	ctx := context.Background()
	run := newRun("muster", "a", StatusRunning, t0)
	require.NoError(t, s.Create(ctx, run))
	begin := func() pgx.Tx {
		tx, err := s.pool.Begin(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback(ctx) })
		return tx
	}

	t.Run("the lower seq commits last", func(t *testing.T) {
		f := newFollower(t, s)
		first, second := begin(), begin()
		low := appendIn(t, first, run)
		high := appendIn(t, second, run)
		require.Less(t, low, high)
		require.NoError(t, second.Commit(ctx))

		assert.Empty(t, f.read(t), "an event behind one still being appended waits for it")
		require.NoError(t, first.Commit(ctx))
		assert.Equal(t, []int64{low, high}, f.read(t))
		assert.Empty(t, f.read(t))
	})

	t.Run("an older transaction takes its seq last", func(t *testing.T) {
		f := newFollower(t, s)
		older, younger := begin(), begin()
		var xid string
		require.NoError(t, older.QueryRow(ctx, "SELECT pg_current_xact_id()::text").Scan(&xid), "the older transaction takes its ID first")
		low := appendIn(t, younger, run)
		high := appendIn(t, older, run)
		require.Less(t, low, high)
		require.NoError(t, older.Commit(ctx))

		assert.Equal(t, []int64{high}, f.read(t), "the older transaction's event is final")
		require.NoError(t, younger.Commit(ctx))
		assert.Equal(t, []int64{low}, f.read(t), "the younger one's comes after it, though its seq is lower")
		assert.Equal(t, []int64{high, low}, f.seen)
	})

	t.Run("a rolled back event is never read", func(t *testing.T) {
		f := newFollower(t, s)
		gone, kept := begin(), begin()
		appendIn(t, gone, run)
		seq := appendIn(t, kept, run)
		require.NoError(t, kept.Commit(ctx))
		require.NoError(t, gone.Rollback(ctx))
		assert.Equal(t, []int64{seq}, f.read(t))
	})
}

// TestPostgresRunEventsNeedNoHead reads one run's events while another
// transaction holds the head back: a run's events commit in Seq order, so
// they are read at once.
func TestPostgresRunEventsNeedNoHead(t *testing.T) {
	s := openTestPostgres(t, true)
	ctx := context.Background()
	run, other := newRun("muster", "a", StatusWaiting, t0), newRun("muster", "b", StatusRunning, t0)
	require.NoError(t, s.Create(ctx, run))
	require.NoError(t, s.Create(ctx, other))
	tx, err := s.pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	appendIn(t, tx, other)

	_, err = s.Update(ctx, run.ID, func(*Run) ([]Event, error) { return []Event{eventOf(run, EventSignalled, t0)}, nil })
	require.NoError(t, err)
	following, err := s.Events(ctx, EventFilter{})
	require.NoError(t, err)
	assert.Empty(t, following, "a follower of every run waits for the open transaction")
	events, err := s.Events(ctx, EventFilter{RunID: run.ID})
	require.NoError(t, err)
	require.Len(t, events, 1, "the run's own reader does not")
	later, err := s.Events(ctx, EventFilter{RunID: run.ID, AfterSeq: events[0].Seq})
	require.NoError(t, err)
	assert.Empty(t, later)
}

// TestPostgresMigratesEventsOfVersionOne keeps the events appended before
// the transaction was recorded: they come first.
func TestPostgresMigratesEventsOfVersionOne(t *testing.T) {
	// One role: version 1 knows nothing of what the runtime role is
	// granted at version 2.
	opts := testDatabase(t, false)
	ctx := context.Background()
	saved := migrations
	t.Cleanup(func() { migrations = saved })

	migrations = saved[:1]
	v1, err := OpenPostgres(ctx, opts)
	require.NoError(t, err)
	run := newRun("muster", "a", StatusRunning, t0)
	// The run as version 1 inserted it: the columns it had.
	require.NoError(t, pgx.BeginFunc(ctx, v1.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO `+runsTable+` (id, namespace, workflow, spec, status, starter, created_at)
			VALUES ($1, $2, $3, $4, $5, '{}', $6)`, run.ID, run.Namespace, run.Workflow, string(run.Spec), string(run.Status), run.CreatedAt); err != nil {
			return err
		}
		return insertEvents(ctx, tx, run.CreatedAt, []Event{eventOf(run, EventStarted, t0)})
	}))
	v1.Close()

	migrations = saved
	s, err := OpenPostgres(ctx, opts)
	require.NoError(t, err)
	t.Cleanup(s.Close)
	_, err = s.Update(ctx, run.ID, func(*Run) ([]Event, error) { return []Event{eventOf(run, EventCompleted, t0)}, nil })
	require.NoError(t, err)
	events, err := s.Events(ctx, EventFilter{})
	require.NoError(t, err)
	require.Len(t, events, 2)
	assert.Equal(t, uint64(0), events[0].Xid, "an event of version 1 has no transaction")
	assert.Equal(t, EventStarted, events[0].Type)
	assert.NotZero(t, events[1].Xid)
	bounds, err := s.EventBounds(ctx)
	require.NoError(t, err)
	assert.True(t, bounds.Pruned.IsZero())
}
