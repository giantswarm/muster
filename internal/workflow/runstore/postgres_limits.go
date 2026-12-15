package runstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// Admission on Postgres: a transaction that creates a run with limits, ends
// an admitted one, or starts runs from an event takes the lock of each
// workflow involved (lockWorkflows) before it locks any run's row. Admission
// is serialized per workflow, and two such transactions never wait on each
// other's rows in turn.

// lockWorkflows takes, ordered by their keys, the transaction locks of the
// workflows of runs.
func lockWorkflows(ctx context.Context, tx pgx.Tx, runs ...*Run) error {
	var keys []int32
	for _, r := range runs {
		h := fnv.New32a()
		_, _ = h.Write([]byte(r.Namespace + "/" + r.Workflow))
		keys = append(keys, int32(h.Sum32())) //nolint:gosec // a lock key, any 32 bits will do
	}
	slices.Sort(keys)
	for _, key := range slices.Compact(keys) {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2)", workflowLockClass, key); err != nil {
			return fmt.Errorf("failed to lock a workflow's admission: %w", err)
		}
	}
	return nil
}

// admitIn admits run or holds it back, in tx, and reports whether it is
// held. A run that needs no admission is admitted.
func admitIn(ctx context.Context, tx pgx.Tx, run *Run) (bool, error) {
	run.Held = ""
	if !needsAdmission(run) {
		return false, nil
	}
	held, err := admits(run, func(key string) (int, error) {
		var n int
		err := tx.QueryRow(ctx, `SELECT count(*) FROM `+runsTable+` WHERE limit_keys @> ARRAY[$1]
			AND held IS NULL AND status IN `+openStatuses+` AND id <> $2::uuid`, key, run.ID).Scan(&n)
		return n, err
	})
	if err != nil {
		return false, fmt.Errorf("failed to admit workflow run %s: %w", run.ID, err)
	}
	run.Held = held
	return held != "", nil
}

// admitHeld admits, oldest first, the held runs of before's workflow that
// share one of its keys and whose limits now all have room: before ended.
func admitHeld(ctx context.Context, tx pgx.Tx, before *Run) error {
	rows, err := tx.Query(ctx, `SELECT `+runColumns+` FROM `+runsTable+`
		WHERE namespace = $1 AND workflow = $2 AND held IS NOT NULL AND status = 'queued' AND limit_keys && $3
		ORDER BY created_at LIMIT $4 FOR UPDATE`, before.Namespace, before.Workflow, limitKeys(before), admitBatch)
	if err != nil {
		return fmt.Errorf("failed to read the held runs of workflow %s: %w", before.Workflow, err)
	}
	held, err := pgx.CollectRows(rows, scanRun)
	if err != nil {
		return fmt.Errorf("failed to read the held runs of workflow %s: %w", before.Workflow, err)
	}
	for _, run := range held {
		if _, err := admitIn(ctx, tx, run); err != nil {
			return err
		}
		// An admitted run is due at once.
		if _, err := tx.Exec(ctx, `UPDATE `+runsTable+` SET held = $2,
			wake_at = CASE WHEN $2::text IS NULL THEN NULL ELSE wake_at END WHERE id = $1`, run.ID, null(run.Held)); err != nil {
			return fmt.Errorf("failed to admit workflow run %s: %w", run.ID, err)
		}
	}
	return nil
}

// limitsJSON is run's limits as their column keeps them, nil without any.
func limitsJSON(run *Run) (*string, error) {
	if len(run.Limits) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(run.Limits)
	if err != nil {
		return nil, fmt.Errorf("failed to encode the limits of run %s: %w", run.ID, err)
	}
	return nullJSON(raw), nil
}

// ClaimRun implements Store.
func (p *Postgres) ClaimRun(ctx context.Context, id, owner string, now time.Time, lease time.Duration, events ...Event) (*Run, bool, error) {
	if !isUUID(id) {
		return nil, false, nil
	}
	var claimed *Run
	err := pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `UPDATE `+runsTable+` SET status = 'running', lease_owner = $2, lease_until = $3,
			started_at = coalesce(started_at, $4), wake_at = NULL, awaited_child = NULL
			WHERE id = $1 AND status = 'queued' AND held IS NULL RETURNING `+runColumns,
			id, owner, now.Add(lease), now)
		if err != nil {
			return err
		}
		claimed, err = pgx.CollectExactlyOneRow(rows, scanRun)
		if errors.Is(err, pgx.ErrNoRows) {
			claimed = nil
			return nil
		}
		if err != nil {
			return err
		}
		return insertEvents(ctx, tx, claimed.CreatedAt, events)
	})
	if err != nil {
		return nil, false, fmt.Errorf("failed to claim workflow run %s: %w", id, err)
	}
	return claimed, claimed != nil, nil
}
