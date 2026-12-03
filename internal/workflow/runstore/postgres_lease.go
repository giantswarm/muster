package runstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Checkpoint implements Store.
func (p *Postgres) Checkpoint(ctx context.Context, owner string, run *Run, steps []Step, events []Event) (bool, error) {
	var cancelRequested bool
	// The lease holder's run is admitted: one that ends makes room.
	ending := run.Status.Ended() && len(run.Limits) > 0
	err := pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		if ending {
			if err := lockWorkflows(ctx, tx, run); err != nil {
				return err
			}
		}
		err := tx.QueryRow(ctx, `UPDATE `+runsTable+` SET status = $3, result = $4, error = $5,
			started_at = $6, ended_at = $7, wake_at = $8, lease_owner = $9, lease_until = $10,
			state = $11, truncated = $12, subscriptions = $13::text[]::uuid[]
			WHERE id = $1 AND lease_owner = $2 RETURNING cancel_requested`,
			run.ID, owner, string(run.Status), nullJSON(run.Result), null(run.Error),
			run.StartedAt, run.EndedAt, run.WakeAt, null(run.LeaseOwner), run.LeaseUntil,
			nullJSON(run.State), run.Truncated, nullSlice(run.Subscriptions)).Scan(&cancelRequested)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrLeaseLost
		}
		if err != nil {
			return err
		}
		if err := insertSteps(ctx, tx, run.CreatedAt, steps); err != nil {
			return err
		}
		if err := insertEvents(ctx, tx, run.CreatedAt, events); err != nil {
			return err
		}
		if ending {
			return admitHeld(ctx, tx, run)
		}
		return nil
	})
	if errors.Is(err, ErrLeaseLost) {
		return false, err
	}
	if err != nil {
		return false, fmt.Errorf("failed to checkpoint workflow run %s: %w", run.ID, err)
	}
	return cancelRequested, nil
}

// Renew implements Store.
func (p *Postgres) Renew(ctx context.Context, runID, owner string, until time.Time) (bool, error) {
	var cancelRequested bool
	err := p.pool.QueryRow(ctx, `UPDATE `+runsTable+` SET lease_until = $3
		WHERE id = $1 AND lease_owner = $2 AND status = 'running' RETURNING cancel_requested`,
		runID, owner, until).Scan(&cancelRequested)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrLeaseLost
	}
	if err != nil {
		return false, fmt.Errorf("failed to renew the lease of workflow run %s: %w", runID, err)
	}
	return cancelRequested, nil
}

// Claim implements Store. The due runs are locked with SKIP LOCKED, so
// replicas claiming at once take different runs and never wait for each
// other.
func (p *Postgres) Claim(ctx context.Context, owner string, now time.Time, lease time.Duration, limit int) ([]Claimed, error) {
	rows, err := p.pool.Query(ctx, `WITH due AS (
			SELECT id, status FROM `+runsTable+`
			WHERE due_at <= $1 AND lease_owner IS DISTINCT FROM $3 ORDER BY due_at LIMIT $2
			FOR UPDATE SKIP LOCKED
		)
		UPDATE `+runsTable+` r SET status = 'running', lease_owner = $3, lease_until = $4,
			started_at = coalesce(r.started_at, $1), wake_at = NULL
		FROM due WHERE r.id = due.id
		RETURNING due.status, `+qualified("r", runColumns),
		now, limit, owner, now.Add(lease))
	if err != nil {
		return nil, fmt.Errorf("failed to claim workflow runs: %w", err)
	}
	claimed, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Claimed, error) {
		var was string
		run, err := scanRunFrom(func(dest ...any) error {
			return row.Scan(append([]any{&was}, dest...)...)
		})
		return Claimed{Run: run, Was: Status(was)}, err
	})
	if err != nil {
		return nil, fmt.Errorf("failed to claim workflow runs: %w", err)
	}
	return claimed, nil
}

// Update implements Store.
func (p *Postgres) Update(ctx context.Context, id string, change func(*Run) ([]Event, error)) (*Run, error) {
	if !isUUID(id) {
		return nil, ErrNotFound
	}
	var updated *Run
	err := pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		if err := lockWorkflowOf(ctx, tx, id); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+runColumns+` FROM `+runsTable+` WHERE id = $1 FOR UPDATE`, id)
		if err != nil {
			return err
		}
		run, err := pgx.CollectExactlyOneRow(rows, scanRun)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		before := run.Clone()
		events, err := change(run)
		if err != nil {
			return changeError{err: err}
		}
		if run.Status.Ended() {
			run.Held = ""
		}
		if before.Status.Ended() && !run.Status.Ended() {
			held, err := admitIn(ctx, tx, run)
			if err != nil {
				return err
			}
			if held {
				events = append(events, heldEvent(run, eventTime(events, run)))
			}
		}
		starter, err := json.Marshal(run.Starter)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE `+runsTable+` SET status = $2, result = $3, error = $4,
			started_at = $5, ended_at = $6, wake_at = $7, lease_owner = $8, lease_until = $9,
			cancel_requested = $10, state = $11, truncated = $12, starter = $13, held = $14,
			subscriptions = $15::text[]::uuid[] WHERE id = $1`,
			run.ID, string(run.Status), nullJSON(run.Result), null(run.Error), run.StartedAt, run.EndedAt,
			run.WakeAt, null(run.LeaseOwner), run.LeaseUntil, run.CancelRequested, nullJSON(run.State),
			run.Truncated, string(starter), null(run.Held), nullSlice(run.Subscriptions)); err != nil {
			return err
		}
		updated = run
		if err := insertEvents(ctx, tx, run.CreatedAt, events); err != nil {
			return err
		}
		if releases(before, run) {
			return admitHeld(ctx, tx, before)
		}
		return nil
	})
	var changeErr changeError
	switch {
	case errors.As(err, &changeErr):
		return nil, changeErr.err
	case errors.Is(err, ErrNotFound):
		return nil, err
	case err != nil:
		return nil, fmt.Errorf("failed to update workflow run %s: %w", id, err)
	}
	return updated, nil
}

// lockWorkflowOf takes the lock of the workflow of run id when it has
// limits, before Update locks its row: the change may end or open it.
func lockWorkflowOf(ctx context.Context, tx pgx.Tx, id string) error {
	var run Run
	var limited bool
	err := tx.QueryRow(ctx, `SELECT namespace, workflow, limits IS NOT NULL FROM `+runsTable+` WHERE id = $1`, id).
		Scan(&run.Namespace, &run.Workflow, &limited)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil || !limited {
		return err
	}
	return lockWorkflows(ctx, tx, &run)
}

// qualified prefixes every column of a column list with table alias.
func qualified(alias, columns string) string {
	parts := strings.Split(columns, ",")
	for i, part := range parts {
		parts[i] = " " + alias + "." + strings.TrimSpace(part)
	}
	return strings.TrimPrefix(strings.Join(parts, ","), " ")
}

// changeError carries an error of Update's change function out of the
// transaction, so Update returns it as change returned it.
type changeError struct{ err error }

func (e changeError) Error() string { return e.err.Error() }
