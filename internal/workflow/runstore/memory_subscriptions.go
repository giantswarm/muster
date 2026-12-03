package runstore

import (
	"context"
	"sort"
	"time"

	"github.com/google/uuid"
)

// deliveryKey is an occurrence of a subscription.
type deliveryKey struct {
	subscription string
	eventID      string
}

// Subscribe implements Store.
func (m *Memory) Subscribe(_ context.Context, subs []*Subscription, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, sub := range subs {
		stored, ok := m.subs[m.subKeys[sub.Key]]
		if !ok {
			stored = newSubscription(sub, now)
			m.subs[stored.ID] = stored
			m.subKeys[stored.Key] = stored.ID
		}
		if now.After(stored.UsedAt) {
			stored.UsedAt = now
		}
		*sub = *stored.Clone()
	}
	return nil
}

// newSubscription is sub as a store creates it at now: due at once, not
// yet polled.
func newSubscription(sub *Subscription, now time.Time) *Subscription {
	created := sub.Clone()
	created.ID, created.Cursor, created.LastSuccess, created.Failures = uuid.NewString(), nil, nil, 0
	created.NextPoll, created.UsedAt, created.CreatedAt = now, now, now
	created.Condition, created.Since, created.Reason = SubscriptionUnobserved, &now, "not polled yet"
	created.LeaseOwner, created.LeaseUntil = "", nil
	return created
}

// ClaimSubscriptions implements Store.
func (m *Memory) ClaimSubscriptions(_ context.Context, owner string, now time.Time, lease time.Duration, limit int) ([]*Subscription, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var due []*Subscription
	for _, sub := range m.subs {
		if !sub.NextPoll.After(now) {
			due = append(due, sub)
		}
	}
	sort.Slice(due, func(i, j int) bool { return due[i].NextPoll.Before(due[j].NextPoll) })
	until := now.Add(lease)
	claimed := []*Subscription{}
	for _, sub := range due {
		if len(claimed) == limit {
			break
		}
		sub.LeaseOwner, sub.LeaseUntil, sub.NextPoll = owner, &until, until
		claimed = append(claimed, sub.Clone())
	}
	return claimed, nil
}

// Deliver implements Store.
func (m *Memory) Deliver(_ context.Context, owner, id string, s Settlement) (Delivered, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sub, ok := m.subs[id]
	if !ok || sub.LeaseOwner != owner || owner == "" {
		return Delivered{}, ErrLeaseLost
	}
	var out Delivered
	for _, d := range s.Deliveries {
		key := deliveryKey{subscription: id, eventID: d.EventID}
		if _, seen := m.deliveries[key]; seen {
			continue
		}
		m.deliveries[key] = s.At
		out.Occurrences++
		received := map[string]bool{}
		deliver := func(run *Run) {
			received[run.ID] = true
			m.appendEvents([]Event{deliveredEvent(run, d.Data, s.At)})
			wake(run, id, s.At)
		}
		for _, start := range d.Starts {
			if open := m.openRunOf(start.Run); open != nil {
				deliver(open)
				out.Received++
				continue
			}
			m.insert(start.Run, start.Events)
			deliver(m.runs[start.Run.ID])
			out.Started = append(out.Started, m.runs[start.Run.ID].Clone())
		}
		for _, run := range m.runs {
			if !run.Status.Ended() && subscribed(run, id) && !received[run.ID] {
				deliver(run)
				out.Received++
			}
		}
	}
	settle(sub, s)
	return out, nil
}

// openRunOf returns the open run of start's workflow with its subject, dry
// as start is or live as start is, nil for none or a start without a
// subject; m.mu is held.
func (m *Memory) openRunOf(start *Run) *Run {
	if start.Subject == "" {
		return nil
	}
	for _, run := range m.runs {
		if !run.Status.Ended() && run.Namespace == start.Namespace && run.Workflow == start.Workflow &&
			run.Subject == start.Subject && run.DryRun == start.DryRun {
			return run
		}
	}
	return nil
}

// Subscriptions implements Store.
func (m *Memory) Subscriptions(context.Context) ([]*Subscription, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Subscription, 0, len(m.subs))
	for _, sub := range m.subs {
		out = append(out, sub.Clone())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// DropSubscriptions implements Store.
func (m *Memory) DropSubscriptions(_ context.Context, unusedSince time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inUse := map[string]bool{}
	for _, run := range m.runs {
		if !run.Status.Ended() {
			for _, id := range run.Subscriptions {
				inUse[id] = true
			}
		}
	}
	dropped := 0
	for id, sub := range m.subs {
		if !sub.UsedAt.Before(unusedSince) || inUse[id] {
			continue
		}
		delete(m.subs, id)
		delete(m.subKeys, sub.Key)
		for key := range m.deliveries {
			if key.subscription == id {
				delete(m.deliveries, key)
			}
		}
		dropped++
	}
	return dropped, nil
}

// pruneDeliveries deletes the deliveries recorded before cutoff; m.mu is
// held.
func (m *Memory) pruneDeliveries(cutoff time.Time) {
	for key, at := range m.deliveries {
		if at.Before(cutoff) {
			delete(m.deliveries, key)
		}
	}
}

// deliveredEvent is the delivered event of an occurrence (data) on run.
func deliveredEvent(run *Run, data []byte, at time.Time) Event {
	return Event{RunID: run.ID, Namespace: run.Namespace, Workflow: run.Workflow, Type: EventDelivered, At: at, Data: cloneRaw(data)}
}

// wake makes a run that waits and is subscribed to subscription id due at
// at.
func wake(run *Run, id string, at time.Time) {
	if run.Status == StatusWaiting && subscribed(run, id) && (run.WakeAt == nil || run.WakeAt.After(at)) {
		woken := at
		run.WakeAt = &woken
	}
}

// settle keeps what a poll of sub ended with, and gives up its lease.
func settle(sub *Subscription, s Settlement) {
	sub.Cursor = nil
	if s.Cursor != nil {
		cursor := *s.Cursor
		sub.Cursor = &cursor
	}
	sub.NextPoll = s.NextPoll
	if s.Success {
		sub.LastSuccess, sub.Failures = cloneTime(&s.At), 0
	} else {
		sub.Failures++
	}
	if s.Condition != sub.Condition {
		sub.Since = cloneTime(&s.At)
	}
	sub.Condition, sub.Reason = s.Condition, s.Reason
	sub.LeaseOwner, sub.LeaseUntil = "", nil
}
