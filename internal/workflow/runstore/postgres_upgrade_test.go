package runstore

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPostgresWakesAParentThatWaitedBeforeVersionFive upgrades a store at
// version 4, which kept no child a run waits for, holding a parent that
// waits for its child and the child running under the lease of the replica
// that ran version 4. The child is claimed again once that lease ran out,
// and its end wakes the parent.
func TestPostgresWakesAParentThatWaitedBeforeVersionFive(t *testing.T) {
	opts := testDatabase(t, false)
	ctx := context.Background()
	saved := migrations
	t.Cleanup(func() { migrations = saved })

	migrations = saved[:4]
	v4, err := OpenPostgres(ctx, opts)
	require.NoError(t, err)
	parent := newRun("muster", "parent", StatusWaiting, t0)
	child := newRun("muster", "child", StatusRunning, t0)
	require.NoError(t, pgx.BeginFunc(ctx, v4.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO `+runsTable+` (id, namespace, workflow, spec, status, starter, created_at, started_at)
			VALUES ($1, $2, $3, $4, $5, '{}', $6, $6)`, parent.ID, parent.Namespace, parent.Workflow, string(parent.Spec), string(parent.Status), t0); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO `+runsTable+` (id, namespace, workflow, spec, parent_id, status, starter, created_at, started_at, lease_owner, lease_until)
			VALUES ($1, $2, $3, $4, $5, $6, '{}', $7, $7, 'muster-0', $8)`, child.ID, child.Namespace, child.Workflow, string(child.Spec), parent.ID, string(child.Status), t0, t0.Add(30*time.Second))
		return err
	}))
	v4.Close()

	migrations = saved
	s, err := OpenPostgres(ctx, opts)
	require.NoError(t, err)
	t.Cleanup(s.Close)

	claimed, err := s.Claim(ctx, "muster-0/1", t0.Add(31*time.Second), time.Minute, 10, nil)
	require.NoError(t, err)
	require.Len(t, claimed, 1, "only the child is due: its lease ran out, and the parent waits")
	assert.Equal(t, child.ID, claimed[0].Run.ID)
	end(t, s, claimed[0].Run, "muster-0/1", t0.Add(40*time.Second))

	kept, err := s.Get(ctx, parent.ID)
	require.NoError(t, err)
	require.NotNil(t, kept.WakeAt, "the child's end wakes a parent that began to wait before version 5")
	assert.Equal(t, t0.Add(40*time.Second), *kept.WakeAt)
	claimed, err = s.Claim(ctx, "muster-0/2", t0.Add(41*time.Second), time.Minute, 10, nil)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	assert.Equal(t, parent.ID, claimed[0].Run.ID)
	assert.Equal(t, StatusWaiting, claimed[0].Was)
}
