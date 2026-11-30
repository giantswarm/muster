package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// specD waits on the subject's check for a day; renamed moves WAITING to
// CHECKING.
const specD = `
mode: live
start: WAITING
escalate: ESCALATED
states:
  WAITING:
    steps:
      - id: check
        waitUntil: "check.status == 'done'"
        observe: fixture.check
        args: { subject: "${ subject }" }
        deadline: 1d
        atDeadline: escalate
    transitions:
      - end: done
  ESCALATED:
    transitions:
      - end: escalated
`

func renamed(migrate string) string {
	return strings.ReplaceAll(specD, "WAITING", "CHECKING") + migrate
}

func TestCompileRefusesWhatCannotRun(t *testing.T) {
	for want, src := range map[string]string{
		`start: "NOPE" is not a state`:            "start: NOPE\nstates: { A: {} }",
		`escalate: "NOPE" is not a state`:         "start: A\nescalate: NOPE\nstates: { A: {} }",
		"is also the id of":                       "start: A\nstates:\n  A: { steps: [ {id: x, call: s.t}, {id: x, call: s.u} ] }",
		`"subject" is a reserved name`:            "start: A\nstates:\n  A: { steps: [ {id: subject, call: s.t} ] }",
		`is not <MCPServer>.<tool>`:               "start: A\nstates:\n  A: { steps: [ {call: notool} ] }",
		"requires exactly one operation":          "start: A\nstates:\n  A: { steps: [ {id: x} ] }",
		"a step requires exactly one operation":   "start: A\nstates:\n  A: { steps: [ {id: x, call: s.t, waitUntil: 'true', deadline: 1h, atDeadline: A} ] }",
		"needs deadline":                          "start: A\nstates:\n  A: { steps: [ {id: x, waitUntil: 'true'} ] }",
		"escalate needs the procedure's escalate": "start: A\nstates:\n  A: { steps: [ {id: x, waitUntil: 'true', observe: s.t, deadline: 1h, atDeadline: escalate} ] }",
		"is neither escalate nor a state":         "start: A\nstates:\n  A: { steps: [ {id: x, waitUntil: 'true', observe: s.t, deadline: 1h, atDeadline: NOPE} ] }",
		"steps.0.deadline":                        "start: A\nstates:\n  A: { steps: [ {id: x, waitUntil: 'true', observe: s.t, deadline: soon, atDeadline: A} ] }",
		"steps.0.waitUntil":                       "start: A\nstates:\n  A: { steps: [ {id: x, waitUntil: 'nope(', observe: s.t, deadline: 1h, atDeadline: A} ] }",
		"transitions.0.to":                        "start: A\nstates:\n  A: { transitions: [ {to: NOPE} ] }",
		"one of to, end or cancel":                "start: A\nstates:\n  A: { transitions: [ {to: A, end: x} ] }",
		"transitions.0.when":                      "start: A\nstates:\n  A: { transitions: [ {when: 'unknown_var', end: x} ] }",
		"migrate[0].states.OLD":                   "start: A\nstates: { A: {} }\nmigrate: [ {fromGeneration: 1, states: {OLD: NOPE}} ]",
	} {
		t.Run(want, func(t *testing.T) {
			var spec musterv1alpha1.ProcedureSpec
			require.NoError(t, yaml.Unmarshal([]byte(src), &spec))
			_, err := Compile("p", "u", 1, spec)
			require.ErrorIs(t, err, ErrRefused)
			assert.ErrorContains(t, err, want)
		})
	}
}

func TestCompileRefusesAServerNamedWithANamespace(t *testing.T) {
	for where, src := range map[string]string{
		`states.A.steps.0: step m names the server "org/fixture"`:        "start: A\nstates:\n  A: { steps: [ {id: m, call: org/fixture.mark} ] }",
		`states.A.steps.0: step w names the server "org/fixture"`:        "start: A\nescalate: A\nstates:\n  A: { steps: [ {id: w, waitUntil: 'true', observe: org/fixture.check, deadline: 1h, atDeadline: escalate} ] }",
		`observe.ci.tool: observation ci names the server "org/fixture"`: "start: A\nobserve: { ci: {tool: org/fixture.check} }\nstates: { A: {} }",
	} {
		t.Run(where, func(t *testing.T) {
			var spec musterv1alpha1.ProcedureSpec
			require.NoError(t, yaml.Unmarshal([]byte(src), &spec))
			_, err := Compile("p", "u", 1, spec)
			require.ErrorIs(t, err, ErrRefused)
			assert.ErrorContains(t, err, where)
			assert.ErrorContains(t, err, "a run calls the servers of its own namespace")
		})
	}
}

func TestCheckMigrationRefusesAMappingThatMissesAnOccupiedState(t *testing.T) {
	open := []OpenRun{{Name: "renamed-r1", Generation: 1, State: "WAITING"}, {Name: "other", Generation: 2, State: "CHECKING"}}

	assert.NoError(t, CheckMigration(compile(t, 2, renamed("")), open), "no mapping: runs stay pinned")

	rev3 := compile(t, 3, renamed("migrate: [ {fromGeneration: 1, states: {ESCALATED: ESCALATED}} ]"))
	err := CheckMigration(rev3, open)
	require.ErrorIs(t, err, ErrRefused)
	assert.ErrorContains(t, err, "run renamed-r1 is in state WAITING of revision 1")

	rev4 := compile(t, 4, renamed("migrate: [ {fromGeneration: 1, states: {WAITING: CHECKING, ESCALATED: ESCALATED}} ]"))
	assert.NoError(t, CheckMigration(rev4, open))
}

func TestMigrateMovesAWaitingRunAndKeepsItsWait(t *testing.T) {
	rev1 := compile(t, 1, specD)
	run := Run{UID: "uid-r1", Subject: "fixture/r1"}
	run.Status = Start(rev1, run, t0)
	run.Status, _ = ApplyObservation(rev1, run, next(t, rev1, run), map[string]any{"status": "running"}, t0)
	run.Status.PendingHistory = nil

	rev2 := compile(t, 2, renamed(""))
	_, moved := Migrate(rev1, rev2, run, t0)
	assert.False(t, moved, "revision 2 doesn't map revision 1")

	rev4 := compile(t, 4, renamed("migrate: [ {fromGeneration: 1, states: {WAITING: CHECKING, ESCALATED: ESCALATED}} ]"))
	later := t0.Add(5 * time.Minute)
	st, moved := Migrate(rev1, rev4, run, later)
	require.True(t, moved)
	assert.Equal(t, "CHECKING", st.State)
	assert.Equal(t, int64(4), st.Revision.Generation)
	assert.Equal(t, "migrated:CHECKING:", kinds(st))
	require.NotNil(t, st.Wait)
	assert.Equal(t, t0, st.Wait.Since.Time, "the same wait goes on")
	assert.Equal(t, 1, st.Attempts["CHECKING"])

	run.Status = st
	check := next(t, rev4, run)
	assert.Equal(t, "fixture.check", check.Tool)
	st, _ = ApplyObservation(rev4, run, check, map[string]any{"status": "done"}, later)
	assert.Equal(t, "done", st.Outcome)
	assert.Equal(t, int64(4), st.Revision.Generation)

	_, moved = Migrate(rev1, rev4, Run{Status: st}, later)
	assert.False(t, moved, "an ended run doesn't move")
}

func TestMigrateRestartsAStateWhoseStepsChanged(t *testing.T) {
	rev1 := compile(t, 1, specD)
	run := Run{UID: "uid-r1", Subject: "fixture/r1"}
	run.Status = Start(rev1, run, t0)
	changed := strings.Replace(renamed("migrate: [ {fromGeneration: 1, states: {WAITING: CHECKING}} ]"), "deadline: 1d", "deadline: 2h", 1)
	rev2 := compile(t, 2, changed)
	st, moved := Migrate(rev1, rev2, run, t0.Add(time.Minute))
	require.True(t, moved)
	assert.Equal(t, "CHECKING", st.State)
	assert.Equal(t, t0.Add(time.Minute), st.Wait.Since.Time, "a new wait with the new deadline")
	assert.Equal(t, t0.Add(time.Minute+2*time.Hour), st.Wait.Deadline.Time)
}

func TestRevisionHelpers(t *testing.T) {
	rev := compile(t, 4, renamed("migrate: [ {fromGeneration: 1, states: {WAITING: CHECKING}} ]"))
	assert.True(t, rev.HasState("CHECKING"))
	assert.False(t, rev.HasState("WAITING"))
	m, ok := rev.Migration(1)
	assert.True(t, ok)
	assert.Equal(t, "CHECKING", m["WAITING"])
	_, ok = rev.Migration(2)
	assert.False(t, ok)
}
