package runstore

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Steps implements Store.
func (p *Postgres) Steps(ctx context.Context, runID string) ([]Step, error) {
	if !isUUID(runID) {
		return nil, nil
	}
	rows, err := p.pool.Query(ctx, `SELECT run_id::text, seq, step_id, tool, status, attempt, started_at, ended_at,
		input, result, error, stored_as, truncated FROM `+stepsTable+` WHERE run_id = $1 ORDER BY seq`, runID)
	if err != nil {
		return nil, fmt.Errorf("failed to read the steps of workflow run %s: %w", runID, err)
	}
	steps, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Step, error) {
		var (
			s                       Step
			tool, errText, storedAs *string
			input, result           []byte
			started, ended          *time.Time
		)
		err := row.Scan(&s.RunID, &s.Seq, &s.StepID, &tool, &s.Status, &s.Attempt, &started, &ended,
			&input, &result, &errText, &storedAs, &s.Truncated)
		s.Tool, s.Error, s.StoredAs = deref(tool), deref(errText), deref(storedAs)
		s.StartedAt, s.EndedAt = utc(started), utc(ended)
		s.Input, s.Result = raw(input), raw(result)
		return s, err
	})
	if err != nil {
		return nil, fmt.Errorf("failed to read the steps of workflow run %s: %w", runID, err)
	}
	return steps, nil
}

// insertSteps appends steps of the run created at runCreated.
func insertSteps(ctx context.Context, tx pgx.Tx, runCreated time.Time, steps []Step) error {
	for _, s := range steps {
		if _, err := tx.Exec(ctx, `INSERT INTO `+stepsTable+` (run_id, run_created_at, seq, step_id, tool, status,
			attempt, started_at, ended_at, input, result, error, stored_as, truncated)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
			s.RunID, runCreated, s.Seq, s.StepID, null(s.Tool), s.Status, s.Attempt, s.StartedAt, s.EndedAt,
			nullJSON(s.Input), nullJSON(s.Result), null(s.Error), null(s.StoredAs), s.Truncated); err != nil {
			return fmt.Errorf("failed to append step %d: %w", s.Seq, err)
		}
	}
	return nil
}

// Events implements Store.
func (p *Postgres) Events(ctx context.Context, filter EventFilter) ([]Event, error) {
	args := []any{filter.AfterSeq}
	where := []string{"seq > $1"}
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	if len(filter.Namespaces) > 0 {
		where = append(where, "namespace = ANY("+arg(filter.Namespaces)+")")
	}
	if filter.Workflow != "" {
		where = append(where, "workflow = "+arg(filter.Workflow))
	}
	if filter.RunID != "" {
		if !isUUID(filter.RunID) {
			return nil, nil
		}
		where = append(where, "run_id = "+arg(filter.RunID)+"::uuid")
	}
	if len(filter.Types) > 0 {
		types := make([]string, len(filter.Types))
		for i, t := range filter.Types {
			types[i] = string(t)
		}
		where = append(where, "type = ANY("+arg(types)+")")
	}
	rows, err := p.pool.Query(ctx, `SELECT seq, run_id::text, namespace, workflow, type, at, data FROM `+eventsTable+
		` WHERE `+strings.Join(where, " AND ")+` ORDER BY seq LIMIT `+arg(limitOf(filter.Limit)), args...)
	if err != nil {
		return nil, fmt.Errorf("failed to read workflow run events: %w", err)
	}
	events, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Event, error) {
		var (
			e    Event
			kind string
			data []byte
		)
		err := row.Scan(&e.Seq, &e.RunID, &e.Namespace, &e.Workflow, &kind, &e.At, &data)
		e.Type, e.At, e.Data = EventType(kind), e.At.UTC(), raw(data)
		return e, err
	})
	if err != nil {
		return nil, fmt.Errorf("failed to read workflow run events: %w", err)
	}
	return events, nil
}

// insertEvents appends events of the run created at runCreated.
func insertEvents(ctx context.Context, tx pgx.Tx, runCreated time.Time, events []Event) error {
	for _, e := range events {
		if _, err := tx.Exec(ctx, `INSERT INTO `+eventsTable+` (run_id, run_created_at, namespace, workflow, type, at, data)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			e.RunID, runCreated, e.Namespace, e.Workflow, string(e.Type), e.At, nullJSON(e.Data)); err != nil {
			return fmt.Errorf("failed to append a %s event: %w", e.Type, err)
		}
	}
	return nil
}

// OpenCounts implements Store.
func (p *Postgres) OpenCounts(ctx context.Context) ([]OpenCount, error) {
	rows, err := p.pool.Query(ctx, `SELECT namespace, workflow, status, count(*) FROM `+runsTable+`
		WHERE status IN ('queued', 'running', 'waiting') GROUP BY namespace, workflow, status`)
	if err != nil {
		return nil, fmt.Errorf("failed to count open workflow runs: %w", err)
	}
	counts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (OpenCount, error) {
		var (
			c      OpenCount
			status string
		)
		err := row.Scan(&c.Namespace, &c.Workflow, &status, &c.Count)
		c.Status = Status(status)
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("failed to count open workflow runs: %w", err)
	}
	return counts, nil
}
