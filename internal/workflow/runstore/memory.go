package runstore

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"
)

// MemoryMaxEndedRuns bounds the ended runs Memory keeps: past it, Prune
// deletes the oldest ended runs whatever their age.
const MemoryMaxEndedRuns = 10000

// Memory is the Store of a single replica without a database: local mode,
// unit tests. Its runs end with the process.
type Memory struct {
	mu     sync.Mutex
	runs   map[string]*Run
	steps  map[string][]Step
	events []Event
	seq    int64
	// pruned is the position of the newest event Prune deleted.
	pruned EventPosition
	// maxEnded bounds the ended runs kept (MemoryMaxEndedRuns).
	maxEnded int
	// subs are the subscriptions by ID, subKeys their IDs by key, and
	// deliveries when each (subscription, eventId) was delivered.
	subs       map[string]*Subscription
	subKeys    map[string]string
	deliveries map[deliveryKey]time.Time
}

// NewMemory returns an empty Memory store.
func NewMemory() *Memory {
	return &Memory{
		runs:       map[string]*Run{},
		steps:      map[string][]Step{},
		maxEnded:   MemoryMaxEndedRuns,
		subs:       map[string]*Subscription{},
		subKeys:    map[string]string{},
		deliveries: map[deliveryKey]time.Time{},
	}
}

var _ Store = (*Memory)(nil)

// Create implements Store.
func (m *Memory) Create(_ context.Context, run *Run, events ...Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.runs[run.ID]; exists {
		return fmt.Errorf("workflow run %s exists", run.ID)
	}
	m.insert(run, events)
	return nil
}

// insert keeps run, admitted or held (admit), and appends events; m.mu is
// held.
func (m *Memory) insert(run *Run, events []Event) {
	if m.admit(run) {
		events = append(events, heldEvent(run, run.CreatedAt))
	}
	m.runs[run.ID] = run.Clone()
	m.appendEvents(events)
}

// Get implements Store.
func (m *Memory) Get(_ context.Context, id string) (*Run, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	run, ok := m.runs[id]
	if !ok {
		return nil, ErrNotFound
	}
	return run.Clone(), nil
}

// List implements Store.
func (m *Memory) List(_ context.Context, opts ListOptions) (Page, error) {
	var after *cursor
	if opts.After != "" {
		c, err := decodeCursor(opts.After)
		if err != nil {
			return Page{}, err
		}
		after = &c
	}
	limit := limitOf(opts.Limit)

	m.mu.Lock()
	matched := make([]*Run, 0)
	for _, run := range m.runs {
		if listed(run, opts) && (after == nil || after.before(run.CreatedAt, run.ID)) {
			matched = append(matched, run)
		}
	}
	m.mu.Unlock()

	sort.Slice(matched, func(i, j int) bool {
		return cursor{createdAt: matched[i].CreatedAt, id: matched[i].ID}.before(matched[j].CreatedAt, matched[j].ID)
	})
	var page Page
	for i, run := range matched {
		if i == limit {
			last := page.Runs[len(page.Runs)-1]
			page.Next = cursor{createdAt: last.CreatedAt, id: last.ID}.encode()
			break
		}
		summary := run.Clone()
		summary.Spec, summary.Input, summary.Result, summary.State = nil, nil, nil, nil
		page.Runs = append(page.Runs, summary)
	}
	return page, nil
}

// listed reports whether opts select run.
func listed(run *Run, opts ListOptions) bool {
	visible := slices.Contains(opts.Namespaces, run.Namespace) ||
		(opts.StartedBy != "" && run.Starter.Subject == opts.StartedBy)
	return visible &&
		(opts.Workflow == "" || run.Workflow == opts.Workflow) &&
		(opts.Status == "" || run.Status == opts.Status) &&
		(opts.Subject == "" || run.Subject == opts.Subject) &&
		(opts.ParentID == "" || run.ParentID == opts.ParentID) &&
		(opts.DryRun == nil || run.DryRun == *opts.DryRun)
}

// Steps implements Store.
func (m *Memory) Steps(_ context.Context, runID string) ([]Step, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.steps[runID]), nil
}

// Checkpoint implements Store.
func (m *Memory) Checkpoint(_ context.Context, owner string, run *Run, steps []Step, events []Event) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	stored, ok := m.runs[run.ID]
	if !ok {
		return false, ErrNotFound
	}
	if stored.LeaseOwner != owner || owner == "" {
		return false, ErrLeaseLost
	}
	from := run.Clone()
	next := stored.Clone()
	next.Status, next.Result, next.Error = from.Status, from.Result, from.Error
	next.StartedAt, next.EndedAt, next.WakeAt = from.StartedAt, from.EndedAt, from.WakeAt
	next.AwaitedChild, next.LeaseOwner, next.LeaseUntil = from.AwaitedChild, from.LeaseOwner, from.LeaseUntil
	next.State, next.Truncated, next.Subscriptions = from.State, from.Truncated, from.Subscriptions
	m.runs[run.ID] = next
	m.steps[run.ID] = append(m.steps[run.ID], steps...)
	m.appendEvents(events)
	m.ended(stored, next)
	m.wakeOnChild(stored, next)
	return stored.CancelRequested, nil
}

// wakeOnChild makes the waiting parent of a run that ended due at its end,
// and a run that waits for a child that ended (or is gone) due at once. A
// run that does not wait awaits no child. m.mu is held.
func (m *Memory) wakeOnChild(before, after *Run) {
	if after.Status != StatusWaiting {
		after.AwaitedChild = ""
	}
	if after.Status.Ended() && !before.Status.Ended() && after.ParentID != "" {
		if parent, ok := m.runs[after.ParentID]; ok {
			wakeWaiting(parent, endedAt(after))
		}
	}
	if after.AwaitedChild != "" {
		child, ok := m.runs[after.AwaitedChild]
		switch {
		case !ok:
			wakeWaiting(after, after.CreatedAt)
		case child.Status.Ended():
			wakeWaiting(after, endedAt(child))
		}
	}
}

// wakeWaiting makes a waiting run due at at, unless it is due before.
func wakeWaiting(run *Run, at time.Time) {
	if run.Status == StatusWaiting && (run.WakeAt == nil || run.WakeAt.After(at)) {
		run.WakeAt = &at
	}
}

// endedAt is when an ended run ended.
func endedAt(run *Run) time.Time {
	if run.EndedAt != nil {
		return *run.EndedAt
	}
	return run.CreatedAt
}

// Renew implements Store.
func (m *Memory) Renew(_ context.Context, runID, owner string, until time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	run, ok := m.runs[runID]
	if !ok {
		return false, ErrNotFound
	}
	if run.LeaseOwner != owner || owner == "" || run.Status != StatusRunning {
		return false, ErrLeaseLost
	}
	run.LeaseUntil = &until
	return run.CancelRequested, nil
}

// Claim implements Store.
func (m *Memory) Claim(_ context.Context, owner string, now time.Time, lease time.Duration, limit int, skip []string) ([]Claimed, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	type due struct {
		run *Run
		at  time.Time
	}
	var candidates []due
	for _, run := range m.runs {
		if at, ok := dueAt(run); ok && !at.After(now) && !slices.Contains(skip, run.ID) {
			candidates = append(candidates, due{run: run, at: at})
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].at.Before(candidates[j].at) })
	until := now.Add(lease)
	var claimed []Claimed
	for _, c := range candidates {
		if len(claimed) == limit {
			break
		}
		was := c.run.Status
		c.run.Status = StatusRunning
		c.run.LeaseOwner = owner
		c.run.LeaseUntil = &until
		c.run.WakeAt, c.run.AwaitedChild = nil, ""
		if c.run.StartedAt == nil {
			started := now
			c.run.StartedAt = &started
		}
		claimed = append(claimed, Claimed{Run: c.run.Clone(), Was: was})
	}
	return claimed, nil
}

// dueAt is when an open run is due for a replica to claim, and false when
// no time makes it due (an ended run, a held one, or one waiting for
// something else).
func dueAt(run *Run) (time.Time, bool) {
	switch run.Status {
	case StatusQueued:
		if run.Held != "" {
			return time.Time{}, false
		}
		if run.WakeAt != nil {
			return *run.WakeAt, true
		}
		return run.CreatedAt, true
	case StatusWaiting:
		if run.WakeAt != nil {
			return *run.WakeAt, true
		}
	case StatusRunning:
		if run.LeaseUntil != nil {
			return *run.LeaseUntil, true
		}
	}
	return time.Time{}, false
}

// Update implements Store.
func (m *Memory) Update(_ context.Context, id string, change func(*Run) ([]Event, error)) (*Run, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	stored, ok := m.runs[id]
	if !ok {
		return nil, ErrNotFound
	}
	next := stored.Clone()
	events, err := change(next)
	if err != nil {
		return nil, err
	}
	if stored.Status.Ended() && !next.Status.Ended() && m.admit(next) {
		events = append(events, heldEvent(next, eventTime(events, next)))
	}
	m.runs[id] = next
	m.appendEvents(events)
	m.ended(stored, next)
	m.wakeOnChild(stored, next)
	return next.Clone(), nil
}

// OpenCounts implements Store.
func (m *Memory) OpenCounts(_ context.Context) ([]OpenCount, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	counts := map[OpenCount]int64{}
	for _, run := range m.runs {
		if !run.Status.Ended() {
			counts[OpenCount{Namespace: run.Namespace, Workflow: run.Workflow, Status: run.Status, DryRun: run.DryRun}]++
		}
	}
	out := make([]OpenCount, 0, len(counts))
	for key, n := range counts {
		key.Count = n
		out = append(out, key)
	}
	return out, nil
}

// Prune implements Store: besides the runs that ended before cutoff, it
// deletes the oldest ended runs past MemoryMaxEndedRuns.
func (m *Memory) Prune(_ context.Context, cutoff time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneDeliveries(cutoff)
	var ended []*Run
	for _, run := range m.runs {
		if run.Status.Ended() && run.EndedAt != nil {
			ended = append(ended, run)
		}
	}
	sort.Slice(ended, func(i, j int) bool { return ended[i].EndedAt.Before(*ended[j].EndedAt) })
	deleted := map[string]bool{}
	for i, run := range ended {
		if run.EndedAt.Before(cutoff) || len(ended)-i > m.maxEnded {
			deleted[run.ID] = true
			delete(m.runs, run.ID)
			delete(m.steps, run.ID)
		}
	}
	if len(deleted) > 0 {
		m.events = slices.DeleteFunc(m.events, func(e Event) bool {
			if !deleted[e.RunID] {
				return false
			}
			if m.pruned.Before(e.Position()) {
				m.pruned = e.Position()
			}
			return true
		})
	}
	return len(deleted), nil
}

// Now implements Store: the system time, as no other replica shares the
// store.
func (m *Memory) Now(context.Context) (time.Time, error) {
	return time.Now().UTC(), nil
}

// Close implements Store.
func (m *Memory) Close() {}

// appendEvents numbers events and appends them; m.mu is held.
func (m *Memory) appendEvents(events []Event) {
	for _, e := range events {
		m.seq++
		e.Seq = m.seq
		m.events = append(m.events, e)
	}
}
