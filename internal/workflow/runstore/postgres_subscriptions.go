package runstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// subscriptionColumns are the columns scanSubscription reads, in its order.
const subscriptionColumns = `id::text, key, namespace, event, arguments, starter, cursor, next_poll_at,
	last_success_at, condition, condition_since, condition_reason, failures, used_at, created_at,
	lease_owner, lease_until`

// scanSubscription reads one row of subscriptionColumns.
func scanSubscription(row pgx.CollectableRow) (*Subscription, error) {
	var (
		s                    Subscription
		args, starter        []byte
		reason, leaseOwner   *string
		lastSuccess, since   *time.Time
		leaseUntil           *time.Time
		nextPoll, used, made time.Time
	)
	if err := row.Scan(&s.ID, &s.Key, &s.Namespace, &s.Event, &args, &starter, &s.Cursor, &nextPoll,
		&lastSuccess, &s.Condition, &since, &reason, &s.Failures, &used, &made, &leaseOwner, &leaseUntil); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(starter, &s.Starter); err != nil {
		return nil, fmt.Errorf("subscription %s has an unreadable starter: %w", s.ID, err)
	}
	s.Arguments, s.Reason, s.LeaseOwner = raw(args), deref(reason), deref(leaseOwner)
	s.NextPoll, s.UsedAt, s.CreatedAt = nextPoll.UTC(), used.UTC(), made.UTC()
	s.LastSuccess, s.Since, s.LeaseUntil = utc(lastSuccess), utc(since), utc(leaseUntil)
	return &s, nil
}

// Subscribe implements Store.
func (p *Postgres) Subscribe(ctx context.Context, subs []*Subscription, now time.Time) error {
	for _, sub := range subs {
		created := newSubscription(sub, now)
		starter, err := json.Marshal(created.Starter)
		if err != nil {
			return fmt.Errorf("failed to encode the starter of a subscription: %w", err)
		}
		rows, err := p.pool.Query(ctx, `INSERT INTO `+subscriptionsTable+` (id, key, namespace, event, arguments,
			starter, next_poll_at, condition, condition_since, condition_reason, used_at, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $7, $9, $7, $7)
			ON CONFLICT (key) DO UPDATE SET used_at = greatest(`+subscriptionsTable+`.used_at, EXCLUDED.used_at)
			RETURNING `+subscriptionColumns,
			created.ID, created.Key, created.Namespace, created.Event, nullJSON(created.Arguments), string(starter),
			now, created.Condition, created.Reason)
		if err != nil {
			return fmt.Errorf("failed to subscribe to %s: %w", sub.Event, err)
		}
		stored, err := pgx.CollectExactlyOneRow(rows, scanSubscription)
		if err != nil {
			return fmt.Errorf("failed to subscribe to %s: %w", sub.Event, err)
		}
		*sub = *stored
	}
	return nil
}

// ClaimSubscriptions implements Store. Due subscriptions are locked with
// SKIP LOCKED, so replicas claiming at once take different ones.
func (p *Postgres) ClaimSubscriptions(ctx context.Context, owner string, now time.Time, lease time.Duration, limit int) ([]*Subscription, error) {
	rows, err := p.pool.Query(ctx, `WITH due AS (
			SELECT id FROM `+subscriptionsTable+` WHERE next_poll_at <= $1 ORDER BY next_poll_at LIMIT $2
			FOR UPDATE SKIP LOCKED
		)
		UPDATE `+subscriptionsTable+` s SET lease_owner = $3, lease_until = $4, next_poll_at = $4
		FROM due WHERE s.id = due.id RETURNING `+qualified("s", subscriptionColumns),
		now, limit, owner, now.Add(lease))
	if err != nil {
		return nil, fmt.Errorf("failed to claim event subscriptions: %w", err)
	}
	claimed, err := pgx.CollectRows(rows, scanSubscription)
	if err != nil {
		return nil, fmt.Errorf("failed to claim event subscriptions: %w", err)
	}
	return claimed, nil
}

// Subscriptions implements Store.
func (p *Postgres) Subscriptions(ctx context.Context) ([]*Subscription, error) {
	rows, err := p.pool.Query(ctx, `SELECT `+subscriptionColumns+` FROM `+subscriptionsTable+` ORDER BY created_at`)
	if err != nil {
		return nil, fmt.Errorf("failed to list event subscriptions: %w", err)
	}
	subs, err := pgx.CollectRows(rows, scanSubscription)
	if err != nil {
		return nil, fmt.Errorf("failed to list event subscriptions: %w", err)
	}
	return subs, nil
}

// DropSubscriptions implements Store.
func (p *Postgres) DropSubscriptions(ctx context.Context, unusedSince time.Time) (int, error) {
	var n int
	err := p.pool.QueryRow(ctx, `WITH dropped AS (
			DELETE FROM `+subscriptionsTable+` s WHERE used_at < $1 AND NOT EXISTS (
				SELECT 1 FROM `+runsTable+` r WHERE r.subscriptions @> ARRAY[s.id] AND r.status IN `+openStatuses+`)
			RETURNING id
		), forgotten AS (
			DELETE FROM `+deliveriesTable+` d USING dropped WHERE d.subscription_id = dropped.id
		)
		SELECT count(*) FROM dropped`, unusedSince).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("failed to drop unused event subscriptions: %w", err)
	}
	return n, nil
}

// pruneDeliveries deletes the deliveries recorded before cutoff, in
// batches.
func (p *Postgres) pruneDeliveries(ctx context.Context, cutoff time.Time) error {
	for {
		tag, err := p.pool.Exec(ctx, `DELETE FROM `+deliveriesTable+` WHERE ctid IN (
			SELECT ctid FROM `+deliveriesTable+` WHERE delivered_at < $1 LIMIT $2)`, cutoff, pruneBatch)
		if err != nil {
			return fmt.Errorf("failed to delete old event deliveries: %w", err)
		}
		if tag.RowsAffected() < pruneBatch {
			return nil
		}
	}
}

// target is an open run an occurrence is delivered to.
type target struct {
	run        *Run
	subscribed bool
}

// Deliver implements Store.
func (p *Postgres) Deliver(ctx context.Context, owner, id string, s Settlement) (Delivered, error) {
	if !isUUID(id) {
		return Delivered{}, ErrLeaseLost
	}
	var out Delivered
	err := p.inTx(ctx, s.At, func(tx pgx.Tx) error {
		out = Delivered{}
		var leased bool
		err := tx.QueryRow(ctx, `SELECT true FROM `+subscriptionsTable+` WHERE id = $1 AND lease_owner = $2 FOR UPDATE`,
			id, owner).Scan(&leased)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrLeaseLost
		}
		if err != nil {
			return err
		}
		if err := lockDeliveryWorkflows(ctx, tx, id, s.Deliveries); err != nil {
			return err
		}
		for _, d := range s.Deliveries {
			if err := deliverOne(ctx, tx, id, d, s.At, &out); err != nil {
				return err
			}
		}
		return settleIn(ctx, tx, id, s)
	})
	switch {
	case errors.Is(err, ErrLeaseLost):
		return Delivered{}, err
	case err != nil:
		return Delivered{}, fmt.Errorf("failed to deliver the occurrences of event subscription %s: %w", id, err)
	}
	return out, nil
}

// lockDeliveryWorkflows takes the locks of the workflows a delivery may
// start or end runs of: those of its starts and of the open runs subscribed
// to subscription id.
func lockDeliveryWorkflows(ctx context.Context, tx pgx.Tx, id string, deliveries []Delivery) error {
	rows, err := tx.Query(ctx, `SELECT DISTINCT namespace, workflow FROM `+runsTable+`
		WHERE subscriptions @> ARRAY[$1::uuid] AND status IN `+openStatuses, id)
	if err != nil {
		return err
	}
	runs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*Run, error) {
		var r Run
		return &r, row.Scan(&r.Namespace, &r.Workflow)
	})
	if err != nil {
		return err
	}
	for _, d := range deliveries {
		for _, start := range d.Starts {
			runs = append(runs, start.Run)
		}
	}
	return lockWorkflows(ctx, tx, runs...)
}

// deliverOne records occurrence d of subscription id, unless it was
// delivered before: it starts d's runs and appends the delivered event to
// the open runs subscribed to it.
func deliverOne(ctx context.Context, tx pgx.Tx, id string, d Delivery, at time.Time, out *Delivered) error {
	tag, err := tx.Exec(ctx, `INSERT INTO `+deliveriesTable+` (subscription_id, event_id, delivered_at)
		VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, id, d.EventID, at)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	out.Occurrences++
	received := map[string]bool{}
	deliver := func(t target) error {
		received[t.run.ID] = true
		if err := insertEvents(ctx, tx, t.run.CreatedAt, []Event{deliveredEvent(t.run, d.Data, at)}); err != nil {
			return err
		}
		if t.run.Status != StatusWaiting || !t.subscribed {
			return nil
		}
		_, err := tx.Exec(ctx, `UPDATE `+runsTable+` SET wake_at = $2 WHERE id = $1 AND (wake_at IS NULL OR wake_at > $2)`, t.run.ID, at)
		return err
	}
	for _, start := range d.Starts {
		open, err := openRun(ctx, tx, start.Run, id)
		if err != nil {
			return err
		}
		if open == nil {
			run := start.Run.Clone()
			if err := insertRun(ctx, tx, run, start.Events); err != nil {
				return err
			}
			out.Started = append(out.Started, run)
			open = &target{run: run, subscribed: subscribed(run, id)}
		} else {
			out.Received++
		}
		if err := deliver(*open); err != nil {
			return err
		}
	}
	rows, err := tx.Query(ctx, `SELECT id::text, created_at, namespace, workflow, status FROM `+runsTable+`
		WHERE subscriptions @> ARRAY[$1::uuid] AND status IN `+openStatuses+` ORDER BY created_at FOR UPDATE`, id)
	if err != nil {
		return err
	}
	subscribers, err := pgx.CollectRows(rows, scanTarget(true))
	if err != nil {
		return err
	}
	for _, t := range subscribers {
		if received[t.run.ID] {
			continue
		}
		out.Received++
		if err := deliver(t); err != nil {
			return err
		}
	}
	return nil
}

// openRun locks and returns the open run of start's workflow with its
// subject, dry as start is or live as start is, nil for none or a start
// without a subject.
func openRun(ctx context.Context, tx pgx.Tx, start *Run, id string) (*target, error) {
	if start.Subject == "" {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT id::text, created_at, namespace, workflow, status,
		coalesce(subscriptions @> ARRAY[$4::uuid], false) FROM `+runsTable+`
		WHERE namespace = $1 AND workflow = $2 AND subject = $3 AND dry_run = $5 AND status IN `+openStatuses+`
		LIMIT 1 FOR UPDATE`,
		start.Namespace, start.Workflow, start.Subject, id, start.DryRun)
	if err != nil {
		return nil, err
	}
	open, err := pgx.CollectExactlyOneRow(rows, scanTarget(false))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &open, err
}

// scanTarget reads a target's run; subscribed is the target's flag when
// the row does not carry it.
func scanTarget(subscribed bool) pgx.RowToFunc[target] {
	return func(row pgx.CollectableRow) (target, error) {
		t := target{run: &Run{}, subscribed: subscribed}
		var status string
		dest := []any{&t.run.ID, &t.run.CreatedAt, &t.run.Namespace, &t.run.Workflow, &status}
		if !subscribed {
			dest = append(dest, &t.subscribed)
		}
		err := row.Scan(dest...)
		t.run.Status = Status(status)
		return t, err
	}
}

// settleIn keeps how a poll of subscription id ended, and gives up its
// lease.
func settleIn(ctx context.Context, tx pgx.Tx, id string, s Settlement) error {
	var lastSuccess *time.Time
	if s.Success {
		lastSuccess = &s.At
	}
	_, err := tx.Exec(ctx, `UPDATE `+subscriptionsTable+` SET cursor = $2, next_poll_at = $3,
		last_success_at = coalesce($4, last_success_at),
		failures = CASE WHEN $5 THEN 0 ELSE failures + 1 END,
		condition_since = CASE WHEN condition = $6 THEN condition_since ELSE $7 END,
		condition = $6, condition_reason = $8, lease_owner = NULL, lease_until = NULL
		WHERE id = $1`, id, s.Cursor, s.NextPoll, lastSuccess, s.Success, s.Condition, s.At, null(s.Reason))
	return err
}
