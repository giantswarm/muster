package history

import (
	"context"
	"maps"
	"slices"
	"sync"
)

// Memory is a Store that keeps histories in memory, with the same rules as
// the Postgres store. It serves muster when no database is configured (a
// local trial) and the tests of the packages that record history. Its rows
// are lost when the process ends.
type Memory struct {
	mu   sync.Mutex
	runs map[string]map[int64]Entry
	revs memoryRevisions
}

// NewMemory returns an empty in-memory history.
func NewMemory() *Memory {
	return &Memory{runs: map[string]map[int64]Entry{}}
}

// Append implements Store.
func (m *Memory) Append(_ context.Context, entries ...Entry) error {
	for _, e := range entries {
		if err := e.Validate(); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range entries {
		rows := m.runs[e.RunUID]
		if rows == nil {
			rows = map[int64]Entry{}
			m.runs[e.RunUID] = rows
		}
		if _, ok := rows[e.Seq]; ok {
			continue
		}
		e.Arguments = slices.Clone(e.Arguments)
		e.ObservationVersions = slices.Clone(e.ObservationVersions)
		e.Listed = cloneBool(e.Listed)
		e.Destructive = cloneBool(e.Destructive)
		e.Idempotent = cloneBool(e.Idempotent)
		rows[e.Seq] = e
	}
	return nil
}

// List implements Store.
func (m *Memory) List(_ context.Context, runUID string) ([]Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := m.runs[runUID]
	out := make([]Entry, 0, len(rows))
	for _, seq := range slices.Sorted(maps.Keys(rows)) {
		e := rows[seq]
		e.Arguments = slices.Clone(e.Arguments)
		e.ObservationVersions = slices.Clone(e.ObservationVersions)
		e.Listed = cloneBool(e.Listed)
		e.Destructive = cloneBool(e.Destructive)
		e.Idempotent = cloneBool(e.Idempotent)
		out = append(out, e)
	}
	return out, nil
}

func cloneBool(b *bool) *bool {
	if b == nil {
		return nil
	}
	v := *b
	return &v
}
