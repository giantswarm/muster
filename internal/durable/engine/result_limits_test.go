package engine

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// verdict is an answer shaped like a CI verdict with n checks, each with a
// long name and URL, as real tools answer.
func verdict(n int) map[string]any {
	checks := make([]any, n)
	for i := range checks {
		checks[i] = map[string]any{
			"name":       fmt.Sprintf("workflow / job-%03d (matrix entry)", i),
			"status":     "completed",
			"conclusion": "success",
			"url":        fmt.Sprintf("https://ci.example.com/example/app/runs/%09d/job/%09d", i, i),
		}
	}
	return map[string]any{"verdict": "green", "headSha": "0123456789abcdef0123456789abcdef01234567", "checks": checks}
}

func encodedBytes(t *testing.T, v any) int {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return len(raw)
}

// sameJSON compares values as JSON, so numbers compare whatever Go type
// decoding gave them.
func sameJSON(t *testing.T, want, got any, msgAndArgs ...any) {
	t.Helper()
	w, err := json.Marshal(want)
	require.NoError(t, err)
	g, err := json.Marshal(got)
	require.NoError(t, err)
	assert.JSONEq(t, string(w), string(g), msgAndArgs...)
}

func historyOf(run Run, kind string) []map[string]any {
	var out []map[string]any
	for _, e := range run.Status.PendingHistory {
		if e.Kind != kind {
			continue
		}
		var args map[string]any
		if e.Arguments != nil {
			_ = json.Unmarshal(e.Arguments.Raw, &args)
		}
		args["step"] = e.Step
		out = append(out, args)
	}
	return out
}

// specVerdict waits for a CI verdict and passes its head to a later call.
const specVerdict = `
mode: live
start: VERIFYING
states:
  VERIFYING:
    steps:
      - id: ci
        observe: fixture.verdict
        args: { subject: "${ subject }" }
        waitUntil: "ci.verdict in ['green', 'red'] && size(ci.checks) > 0"
        deadline: 1h
        atDeadline: {end: timedOut}
      - id: merge
        call: fixture.merge
        args: { head: "${ ci.headSha }", checks: "${ size(ci.checks) }" }
    transitions:
      - end: done
`

func TestAnAnswerOfSeveralKiBIsKeptAndRead(t *testing.T) {
	rev := compile(t, 1, specVerdict)
	run := Run{UID: "uid-1", Subject: "example/app"}
	run.Status = Start(rev, run, t0)

	answer := verdict(60)
	n := encodedBytes(t, answer)
	require.Greater(t, n, 5<<10, "larger than the old 4 KiB bound")
	require.Less(t, n, 10<<10)

	observe := next(t, rev, run)
	require.Equal(t, Observe, observe.Kind)
	run.Status, _ = ApplyObservation(rev, run, observe, answer, t0)
	require.Empty(t, run.Status.Conditions, "the wait read the answer's keys without a bug")
	sameJSON(t, answer, result(t, run.Status, "ci"))

	merge := next(t, rev, run)
	require.Equal(t, Call, merge.Kind, "the wait passed")
	sameJSON(t, map[string]any{"head": answer["headSha"], "checks": 60}, merge.Args)
	assert.Empty(t, historyOf(run, "resultTooLarge"))
}

func TestAnAnswerPastTheStepBoundIsANoteOfItsSize(t *testing.T) {
	const spec = `
mode: live
start: CALLING
states:
  CALLING:
    steps:
      - id: big
        call: fixture.big
      - call: fixture.use
        args: { tooLarge: "${ big.tooLarge }", bytes: "${ big.bytes }" }
    transitions:
      - end: done
`
	rev := compile(t, 1, spec)
	run := Run{UID: "uid-1", Subject: "example/app"}
	run.Status = Start(rev, run, t0)

	answer := verdict(500)
	n := encodedBytes(t, answer)
	require.Greater(t, n, 64<<10)
	require.Less(t, n, 80<<10)

	run.Status = ApplyCall(rev, run, next(t, rev, run), ok(answer), t0)
	sameJSON(t, map[string]any{"tooLarge": true, "bytes": n}, result(t, run.Status, "big"))
	sameJSON(t, []map[string]any{{"step": "big", "limit": "step", "bytes": n}}, historyOf(run, "resultTooLarge"))

	use := next(t, rev, run)
	sameJSON(t, map[string]any{"tooLarge": true, "bytes": n}, use.Args)
}

func TestAWaitOnAnAnswerPastTheStepBoundRecordsItOnce(t *testing.T) {
	// A wait that reads a missing key of the note is an expression error;
	// this one checks for the note first and keeps waiting.
	rev := compile(t, 1, strings.Replace(specVerdict,
		`waitUntil: "ci.verdict in ['green', 'red'] && size(ci.checks) > 0"`,
		`waitUntil: "!has(ci.tooLarge) && ci.verdict == 'green'"`, 1))
	run := Run{UID: "uid-1", Subject: "example/app"}
	run.Status = Start(rev, run, t0)
	answer := verdict(500)

	observe := next(t, rev, run)
	run.Status, _ = ApplyObservation(rev, run, observe, answer, t0)
	require.Len(t, historyOf(run, "resultTooLarge"), 1)
	observed := len(historyOf(run, "observed"))

	// The same answer polled again is the same note: no new rows.
	require.Empty(t, run.Status.Conditions)
	require.False(t, run.Status.Ended)
	var changed bool
	run.Status, changed = ApplyObservation(rev, run, observe, answer, t0.Add(time.Minute))
	assert.False(t, changed)
	assert.Len(t, historyOf(run, "observed"), observed)
	assert.Len(t, historyOf(run, "resultTooLarge"), 1)
}

func TestTheRunBudgetRefusesAnswersPastIt(t *testing.T) {
	var steps strings.Builder
	for i := range 10 {
		fmt.Fprintf(&steps, "      - id: r%d\n        call: fixture.part\n", i)
	}
	spec := "mode: live\nstart: CALLING\nstates:\n  CALLING:\n    steps:\n" + steps.String() + "    transitions:\n      - end: done\n"
	rev := compile(t, 1, spec)
	run := Run{UID: "uid-1", Subject: "example/app"}
	run.Status = Start(rev, run, t0)

	// Each part fits the step bound; together they pass the run's budget.
	part := verdict(380)
	n := encodedBytes(t, part)
	require.Less(t, n, maxResultBytes)
	require.Greater(t, 10*n, maxResultsBytes)
	for range 10 {
		run.Status = ApplyCall(rev, run, next(t, rev, run), ok(part), t0)
	}
	require.True(t, run.Status.Ended)

	// The parts are kept in order until the next would pass the budget;
	// from there on each is the note of its size.
	kept := 0
	for i := range 10 {
		got := result(t, run.Status, fmt.Sprintf("r%d", i))
		if kept == i {
			if g, ok := got.(map[string]any); !ok || g["tooLarge"] == nil {
				sameJSON(t, part, got, "r%d is kept", i)
				kept++
				continue
			}
		}
		sameJSON(t, map[string]any{"tooLarge": true, "bytes": n}, got, "r%d is past the budget", i)
	}
	assert.Greater(t, kept, 0)
	assert.Less(t, kept, 10)
	limited := historyOf(run, "resultTooLarge")
	require.Len(t, limited, 10-kept)
	for _, row := range limited {
		assert.Equal(t, "run", row["limit"])
	}
	assert.LessOrEqual(t, len(run.Status.Results.Raw), maxResultsBytes)
}

func TestAFanOutsViewsAreBoundedByTheRunBudget(t *testing.T) {
	rev := compile(t, 1, `
mode: live
start: CHANGES
states:
  CHANGES:
    steps:
      - id: changes
        run: child
        subject: "${ subject }/1"
      - waitUntil: "changes.all(c, c.ended)"
        deadline: 1h
        atDeadline: {end: timedOut}
    transitions:
      - end: done
`)
	run := Run{UID: "u-parent", Subject: "s/1"}
	run.Status = Start(rev, run, t0)
	a := next(t, rev, run)
	require.Equal(t, Child, a.Kind)
	run.Status = ChildCreated(rev, run, a, "change-1", t0)
	view := func(name string) map[string]any {
		return map[string]any{"name": name, "state": "VERIFYING", "ended": false, "results": map[string]any{"ci": verdict(300)}}
	}

	// Two children that each keep a CI verdict: their views pass one
	// answer's bound, and the run keeps them within its budget.
	views := []any{view("change-1"), view("change-2")}
	require.Greater(t, encodedBytes(t, views), maxResultBytes)
	run.Status = ChildViews(rev, run, "changes", views, t0)
	require.Empty(t, run.Status.Conditions)
	sameJSON(t, views, result(t, run.Status, "changes"))

	// With the budget nearly spent, new views are the note of their size,
	// once: the same views again change nothing.
	results := decodeResults(run.Status.Results)
	results["filler"] = strings.Repeat("x", 480<<10)
	run.Status.Results = encodeJSON(results)
	views = append(views, view("change-3"))
	run.Status = ChildViews(rev, run, "changes", views, t0)
	sameJSON(t, map[string]any{"tooLarge": true, "bytes": encodedBytes(t, views)}, result(t, run.Status, "changes"))
	require.Len(t, historyOf(run, "resultTooLarge"), 1)
	before := run.Status
	run.Status = ChildViews(rev, run, "changes", views, t0.Add(time.Minute))
	assert.Equal(t, before, run.Status)
}

func TestAFollowsAnswerPastTheStepBoundIsRecordedOnce(t *testing.T) {
	rev := compile(t, 1, `
mode: live
start: A
states:
  A:
    steps:
      - {id: job, start: s.start, follow: s.follow, cancel: s.stop}
      - waitUntil: "!has(job.tooLarge) && job.ended == true"
        deadline: 1h
        atDeadline: {end: timedOut}
    transitions: [{end: done}]
`)
	run := Run{UID: "u-1", Subject: "s/1"}
	run.Status = Start(rev, run, t0)
	run.Status = ApplyCall(rev, run, next(t, rev, run), ok(map[string]any{"handle": "h-1"}), t0)
	actions, err := Sources(rev, run)
	require.NoError(t, err)
	require.Len(t, actions, 1)
	follow := actions[0]

	answer := verdict(500)
	run.Status = SourceReading(rev, run, follow, answer, t0)
	sameJSON(t, true, result(t, run.Status, "job").(map[string]any)["tooLarge"])
	require.Len(t, historyOf(run, "resultTooLarge"), 1)
	before := run.Status
	run.Status = SourceReading(rev, run, follow, answer, t0.Add(time.Minute))
	assert.Equal(t, before, run.Status, "the same answer is the same note")
}
