package runstore

import (
	"context"
	"slices"
	"sort"
	"time"
)

// admit admits run or holds it back (Create) and reports whether it is
// held; m.mu is held. A run that needs no admission is admitted.
func (m *Memory) admit(run *Run) bool {
	run.Held = ""
	if !needsAdmission(run) {
		return false
	}
	run.Held, _ = admits(run, func(key string) (int, error) { return m.admittedCount(key), nil })
	return run.Held != ""
}

// admittedCount counts the open, admitted runs with the qualified key;
// m.mu is held.
func (m *Memory) admittedCount(key string) int {
	n := 0
	for _, r := range m.runs {
		if !r.Status.Ended() && r.Held == "" && slices.Contains(limitKeys(r), key) {
			n++
		}
	}
	return n
}

// ended admits, oldest first, the held runs that a run's change from before
// to after makes room for; m.mu is held. A run that ended holds nothing.
func (m *Memory) ended(before, after *Run) {
	if after.Status.Ended() {
		m.runs[after.ID].Held = ""
	}
	if !releases(before, after) {
		return
	}
	keys := limitKeys(before)
	var held []*Run
	for _, r := range m.runs {
		if r.Status == StatusQueued && r.Held != "" && r.Namespace == before.Namespace && r.Workflow == before.Workflow && sharesKey(r, keys) {
			held = append(held, r)
		}
	}
	sort.Slice(held, func(i, j int) bool { return held[i].CreatedAt.Before(held[j].CreatedAt) })
	for i, r := range held {
		if i == admitBatch {
			break
		}
		// A held run does not count itself; an admitted one is due at once.
		r.Held, _ = admits(r, func(key string) (int, error) { return m.admittedCount(key), nil })
		if r.Held == "" {
			r.WakeAt = nil
		}
	}
}

// ClaimRun implements Store.
func (m *Memory) ClaimRun(_ context.Context, id, owner string, now time.Time, lease time.Duration, events ...Event) (*Run, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	run, ok := m.runs[id]
	if !ok || run.Status != StatusQueued || run.Held != "" {
		return nil, false, nil
	}
	until := now.Add(lease)
	run.Status, run.LeaseOwner, run.LeaseUntil, run.WakeAt, run.AwaitedChild = StatusRunning, owner, &until, nil, ""
	if run.StartedAt == nil {
		started := now
		run.StartedAt = &started
	}
	m.appendEvents(events)
	return run.Clone(), true, nil
}
