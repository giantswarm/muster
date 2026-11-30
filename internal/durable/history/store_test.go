package history

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var t0 = time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)

func entry(run string, seq int64, kind Kind, state string) Entry {
	return Entry{
		RunUID: run, Seq: seq, At: t0, Kind: kind, State: state,
		Namespace: "org-a", Run: "recorded-1", Procedure: "recorded", Revision: "1", Mode: "live",
	}
}

func summary(entries []Entry) []string {
	var out []string
	for _, e := range entries {
		out = append(out, fmt.Sprintf("%d:%s:%s:%s", e.Seq, e.Kind, e.State, e.Step))
	}
	return out
}

// testStore runs the behaviour every Store shares against s, which must be
// empty.
func testStore(t *testing.T, s Store) {
	ctx := context.Background()

	t.Run("wait quantiles use successful waits from earlier runs of this procedure", func(t *testing.T) {
		for i, ms := range []int64{100, 200, 300} {
			e := entry(fmt.Sprintf("sample-%d", i), 1, KindWaitPassed, "WAIT")
			e.Step = "check"
			e.Arguments = json.RawMessage(fmt.Sprintf(`{"procedureUID":"uid-p","durationMs":%d}`, ms))
			require.NoError(t, s.Append(ctx, e))
		}
		d, err := s.WaitDuration(ctx, "org-a", "uid-p", "WAIT", "check", "sample-2", 0.9)
		require.NoError(t, err)
		assert.Equal(t, 200*time.Millisecond, d)
		d, err = s.WaitDuration(ctx, "org-b", "uid-p", "WAIT", "check", "", 0.9)
		require.NoError(t, err)
		assert.Zero(t, d)
	})

	t.Run("entries read back in order with every field", func(t *testing.T) {
		call := entry("run-seq", 2, KindCalled, "STARTING")
		call.Step, call.Attempt, call.Tool = "task", 1, "fixture.start"
		call.IdempotencyKey, call.Principal, call.Outcome = "run-seq/STARTING/1/task", "client:org-a", "ok"
		call.Arguments = json.RawMessage(`{"subject":"fixture/1"}`)
		call.At = t0.Add(time.Second)
		listed, destructive, idempotent := true, false, true
		held := entry("run-seq", 3, KindHeld, "STARTING")
		held.Mode = "dryRun"
		held.Step, held.Tool, held.Server = "update", "pro.update", "pro"
		held.Listed, held.Destructive, held.Idempotent = &listed, &destructive, &idempotent
		held.Outcome = "not-read-only"
		held.ObservationVersions = json.RawMessage(`{"issue":"abc123"}`)
		require.NoError(t, s.Append(ctx, entry("run-seq", 1, KindEntered, "STARTING"), call, held))
		require.NoError(t, s.Append(ctx, entry("run-seq", 4, KindEnded, "STARTING")))

		got, err := s.List(ctx, "run-seq")
		require.NoError(t, err)
		assert.Equal(t, []string{"1:entered:STARTING:", "2:called:STARTING:task", "3:held:STARTING:update", "4:ended:STARTING:"}, summary(got))
		c := got[1]
		assert.Equal(t, "fixture.start", c.Tool)
		assert.Equal(t, "run-seq/STARTING/1/task", c.IdempotencyKey)
		assert.Equal(t, "client:org-a", c.Principal)
		assert.Equal(t, "ok", c.Outcome)
		assert.Equal(t, 1, c.Attempt)
		assert.Equal(t, "live", c.Mode)
		assert.Equal(t, "1", c.Revision)
		assert.Equal(t, "recorded-1", c.Run)
		assert.Equal(t, "recorded", c.Procedure)
		assert.Equal(t, "org-a", c.Namespace)
		assert.JSONEq(t, `{"subject":"fixture/1"}`, string(c.Arguments))
		assert.True(t, c.At.Equal(t0.Add(time.Second)))
		h := got[2]
		assert.Equal(t, "pro", h.Server)
		require.NotNil(t, h.Listed)
		assert.True(t, *h.Listed)
		require.NotNil(t, h.Destructive)
		assert.False(t, *h.Destructive)
		require.NotNil(t, h.Idempotent)
		assert.True(t, *h.Idempotent)
		assert.JSONEq(t, `{"issue":"abc123"}`, string(h.ObservationVersions))
	})

	t.Run("an entry appended again keeps the first copy", func(t *testing.T) {
		require.NoError(t, s.Append(ctx, entry("run-dup", 1, KindEntered, "A")))
		require.NoError(t, s.Append(ctx, entry("run-dup", 1, KindEntered, "CHANGED"), entry("run-dup", 2, KindEnded, "A")))
		got, err := s.List(ctx, "run-dup")
		require.NoError(t, err)
		assert.Equal(t, []string{"1:entered:A:", "2:ended:A:"}, summary(got))
	})

	t.Run("an invalid entry fails the whole append", func(t *testing.T) {
		err := s.Append(ctx, entry("run-bad", 1, KindEntered, "A"), Entry{RunUID: "run-bad"})
		require.ErrorIs(t, err, ErrInvalidEntry)
		got, err := s.List(ctx, "run-bad")
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("runs number their entries independently", func(t *testing.T) {
		require.NoError(t, s.Append(ctx, entry("run-x", 1, KindEntered, "A"), entry("run-y", 1, KindEntered, "B")))
		x, err := s.List(ctx, "run-x")
		require.NoError(t, err)
		y, err := s.List(ctx, "run-y")
		require.NoError(t, err)
		assert.Equal(t, []string{"1:entered:A:"}, summary(x))
		assert.Equal(t, []string{"1:entered:B:"}, summary(y))
	})

	t.Run("an empty append and an unknown run are no-ops", func(t *testing.T) {
		require.NoError(t, s.Append(ctx))
		got, err := s.List(ctx, "no-such-run")
		require.NoError(t, err)
		assert.Empty(t, got)
	})
}

func TestMemoryStore(t *testing.T) {
	testStore(t, NewMemory())
}

func TestMemoryStoreKeepsItsOwnCopyOfArguments(t *testing.T) {
	m := NewMemory()
	e := entry("r", 1, KindCalled, "A")
	e.Arguments = json.RawMessage(`{"a":1}`)
	require.NoError(t, m.Append(context.Background(), e))
	e.Arguments[2] = 'b'
	got, err := m.List(context.Background(), "r")
	require.NoError(t, err)
	got[0].Arguments[2] = 'c'
	again, err := m.List(context.Background(), "r")
	require.NoError(t, err)
	assert.JSONEq(t, `{"a":1}`, string(again[0].Arguments))
}

func TestValidate(t *testing.T) {
	valid := entry("r", 1, KindEntered, "A")
	require.NoError(t, valid.Validate())
	for want, mutate := range map[string]func(*Entry){
		"no run UID":         func(e *Entry) { e.RunUID = "" },
		"is not positive":    func(e *Entry) { e.Seq = 0 },
		"no kind":            func(e *Entry) { e.Kind = "" },
		"no time":            func(e *Entry) { e.At = time.Time{} },
		"negative attempt":   func(e *Entry) { e.Attempt = -1 },
		"exceed":             func(e *Entry) { e.Arguments = json.RawMessage(`"` + strings.Repeat("x", MaxArgumentsBytes) + `"`) },
		"arguments are not ": func(e *Entry) { e.Arguments = json.RawMessage(`{`) },
		"observation_versions of": func(e *Entry) {
			e.ObservationVersions = json.RawMessage(`"` + strings.Repeat("x", MaxArgumentsBytes) + `"`)
		},
		"observation_versions are not": func(e *Entry) { e.ObservationVersions = json.RawMessage(`{`) },
	} {
		t.Run(want, func(t *testing.T) {
			e := valid
			mutate(&e)
			err := e.Validate()
			require.ErrorIs(t, err, ErrInvalidEntry)
			assert.Contains(t, err.Error(), want)
		})
	}
}

// testRevisions runs the behaviour every RevisionStore shares against s.
func testRevisions(t *testing.T, s RevisionStore) {
	ctx := context.Background()
	r := Revision{ProcedureUID: "uid-p", Generation: 1, Namespace: "org-a", Procedure: "p", Spec: json.RawMessage(`{"start":"A"}`), At: t0}
	require.NoError(t, s.PutRevision(ctx, r))
	again := r
	again.Spec = json.RawMessage(`{"start":"CHANGED"}`)
	require.NoError(t, s.PutRevision(ctx, again), "a revision recorded again is a no-op")

	got, ok, err := s.GetRevision(ctx, "uid-p", 1)
	require.NoError(t, err)
	require.True(t, ok)
	assert.JSONEq(t, `{"start":"A"}`, string(got.Spec))
	assert.Equal(t, "org-a", got.Namespace)
	assert.Equal(t, "p", got.Procedure)
	assert.True(t, got.At.Equal(t0))

	_, ok, err = s.GetRevision(ctx, "uid-p", 2)
	require.NoError(t, err)
	assert.False(t, ok)

	for _, bad := range []Revision{{Generation: 1, Spec: r.Spec, At: t0}, {ProcedureUID: "u", Spec: r.Spec, At: t0},
		{ProcedureUID: "u", Generation: 1, Spec: json.RawMessage(`{`), At: t0}, {ProcedureUID: "u", Generation: 1, Spec: r.Spec}} {
		assert.Error(t, s.PutRevision(ctx, bad))
	}
}

func TestMemoryRevisions(t *testing.T) {
	testRevisions(t, NewMemory())
}

func TestBoundedArguments(t *testing.T) {
	raw := json.RawMessage(`{"answer":"` + strings.Repeat("x", MaxArgumentsBytes-13) + `"}`)
	require.Len(t, raw, MaxArgumentsBytes)
	require.Equal(t, raw, BoundedArguments(raw))
	raw = append(raw, ' ')
	require.JSONEq(t, fmt.Sprintf(`{"tooLarge":true,"bytes":%d}`, len(raw)), string(BoundedArguments(raw)))
}
