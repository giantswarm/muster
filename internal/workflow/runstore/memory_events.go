package runstore

import (
	"context"
	"slices"
	"sort"
)

// Events implements Store. Memory appends under its lock, so its head is
// its newest event.
func (m *Memory) Events(_ context.Context, filter EventFilter) ([]Event, error) {
	limit := limitOf(filter.Limit)
	m.mu.Lock()
	defer m.mu.Unlock()
	upto := filter.Upto
	if upto.IsZero() {
		upto = EventPosition{Seq: m.seq}
	}
	after := filter.After
	if filter.RunID != "" {
		// One run's events, after AfterSeq: Memory's positions are Seqs.
		after, upto = EventPosition{Seq: filter.AfterSeq}, EventPosition{Seq: m.seq}
	}
	start := sort.Search(len(m.events), func(i int) bool { return after.Before(m.events[i].Position()) })
	var out []Event
	for _, e := range m.events[start:] {
		if len(out) == limit || upto.Before(e.Position()) {
			break
		}
		run, ok := m.runs[e.RunID]
		if !ok || !eventSelected(e, run, filter) {
			continue
		}
		e.Subject, e.ParentID = run.Subject, run.ParentID
		out = append(out, e)
	}
	return out, nil
}

// EventBounds implements Store.
func (m *Memory) EventBounds(context.Context) (EventBounds, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return EventBounds{Head: EventPosition{Seq: m.seq}, Pruned: m.pruned}, nil
}

// eventSelected reports whether filter selects e, an event of run.
func eventSelected(e Event, run *Run, filter EventFilter) bool {
	visible := len(filter.Namespaces) == 0 && filter.StartedBy == "" ||
		slices.Contains(filter.Namespaces, e.Namespace) ||
		filter.StartedBy != "" && run.Starter.Subject == filter.StartedBy
	return visible &&
		(filter.Namespace == "" || e.Namespace == filter.Namespace) &&
		(filter.Workflow == "" || e.Workflow == filter.Workflow) &&
		(filter.Subject == "" || run.Subject == filter.Subject) &&
		(filter.RunID == "" || e.RunID == filter.RunID) &&
		(len(filter.Types) == 0 || slices.Contains(filter.Types, e.Type)) &&
		(filter.Since.IsZero() || !e.At.Before(filter.Since))
}
