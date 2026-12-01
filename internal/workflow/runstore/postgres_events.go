package runstore

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Events implements Store. It reads in transaction order and only the
// events of transactions older than the oldest one still open, the head
// (EventPosition): a later transaction may still append, but never before
// the head. One run's events are read in Seq order (EventFilter.RunID). The run's subject and parent come from its row, so the events
// of a run Prune deleted are no longer read.
func (p *Postgres) Events(ctx context.Context, filter EventFilter) ([]Event, error) {
	var (
		args  []any
		where []string
	)
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	order := "e.xid, e.seq"
	switch {
	case filter.RunID != "":
		// One run's events commit in Seq order (EventFilter.RunID).
		if !isUUID(filter.RunID) {
			return nil, nil
		}
		where = append(where, "e.run_id = "+arg(filter.RunID)+"::uuid", "e.seq > "+arg(filter.AfterSeq))
		order = "e.seq"
	default:
		where = append(where, "(e.xid, e.seq) > ("+arg(strconv.FormatUint(filter.After.Xid, 10))+"::text::xid8, "+arg(filter.After.Seq)+")",
			"e.xid < head.xmin")
		if !filter.Upto.IsZero() {
			where = append(where, "(e.xid, e.seq) <= ("+arg(strconv.FormatUint(filter.Upto.Xid, 10))+"::text::xid8, "+arg(filter.Upto.Seq)+")")
		}
	}
	switch {
	case len(filter.Namespaces) > 0 && filter.StartedBy != "":
		where = append(where, "(e.namespace = ANY("+arg(filter.Namespaces)+") OR r.started_by = "+arg(filter.StartedBy)+")")
	case len(filter.Namespaces) > 0:
		where = append(where, "e.namespace = ANY("+arg(filter.Namespaces)+")")
	case filter.StartedBy != "":
		where = append(where, "r.started_by = "+arg(filter.StartedBy))
	}
	for _, narrow := range [][2]string{{"e.namespace", filter.Namespace}, {"e.workflow", filter.Workflow}, {"r.subject", filter.Subject}} {
		if narrow[1] != "" {
			where = append(where, narrow[0]+" = "+arg(narrow[1]))
		}
	}
	if len(filter.Types) > 0 {
		types := make([]string, len(filter.Types))
		for i, t := range filter.Types {
			types[i] = string(t)
		}
		where = append(where, "e.type = ANY("+arg(types)+")")
	}
	if !filter.Since.IsZero() {
		where = append(where, "e.at >= "+arg(filter.Since))
	}
	rows, err := p.pool.Query(ctx, `WITH head AS (SELECT pg_snapshot_xmin(pg_current_snapshot()) AS xmin)
		SELECT e.seq, e.xid::text, e.run_id::text, e.namespace, e.workflow, e.type, e.at, e.data,
			r.subject, r.parent_id::text
		FROM `+eventsTable+` e JOIN `+runsTable+` r ON r.id = e.run_id, head
		WHERE `+strings.Join(where, " AND ")+` ORDER BY `+order+` LIMIT `+arg(limitOf(filter.Limit)), args...)
	if err != nil {
		return nil, fmt.Errorf("failed to read workflow run events: %w", err)
	}
	events, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Event, error) {
		var (
			e                 Event
			xid, kind         string
			data              []byte
			subject, parentID *string
		)
		if err := row.Scan(&e.Seq, &xid, &e.RunID, &e.Namespace, &e.Workflow, &kind, &e.At, &data, &subject, &parentID); err != nil {
			return e, err
		}
		x, err := strconv.ParseUint(xid, 10, 64)
		e.Xid, e.Type, e.At, e.Data = x, EventType(kind), e.At.UTC(), raw(data)
		e.Subject, e.ParentID = deref(subject), deref(parentID)
		return e, err
	})
	if err != nil {
		return nil, fmt.Errorf("failed to read workflow run events: %w", err)
	}
	return events, nil
}

// EventBounds implements Store: the head is the oldest transaction still
// open, before any event it appends.
func (p *Postgres) EventBounds(ctx context.Context) (EventBounds, error) {
	var head, prunedXid string
	var b EventBounds
	if err := p.pool.QueryRow(ctx, `SELECT pg_snapshot_xmin(pg_current_snapshot())::text, xid::text, seq
		FROM `+prunedTable).Scan(&head, &prunedXid, &b.Pruned.Seq); err != nil {
		return b, fmt.Errorf("failed to read the bounds of the workflow run events: %w", err)
	}
	var err error
	if b.Head.Xid, err = strconv.ParseUint(head, 10, 64); err == nil {
		b.Pruned.Xid, err = strconv.ParseUint(prunedXid, 10, 64)
	}
	if err != nil {
		return b, fmt.Errorf("failed to read the bounds of the workflow run events: %w", err)
	}
	return b, nil
}

// insertEvents appends events of the run created at runCreated; the
// column's default records the appending transaction.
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
