package engine

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	api "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func TestAdmissionFieldsRenderFromTheRunsNamedReadings(t *testing.T) {
	rev := compile(t, 1, `
start: QUEUED
observe:
  item: {tool: fixture.item, args: {subject: "${ subject }"}}
let:
  label: "${ item.owner + suffix }"
  suffix: "-group"
states:
  QUEUED:
    steps:
      - admit: slots
        class: "${ input.class }"
        fields: {owner: "${ label }"}
      - release: slots
    transitions: [{end: done}]
`)
	run := Run{UID: "uid", Subject: "thing", Input: &apiextensionsv1.JSON{Raw: []byte(`{"class":"repair"}`)}}
	run.Status = Start(rev, run, t0)
	reads, err := Sources(rev, run)
	require.NoError(t, err)
	require.Len(t, reads, 1)
	require.Equal(t, map[string]any{"subject": "thing"}, reads[0].Args)
	a := next(t, rev, run)
	require.Equal(t, Admit, a.Kind)
	_, _, inputErr := a.AdmissionRequest()
	require.Equal(t, "waiting for admission field observations", inputErr)
	run.Status = SourceReading(rev, run, reads[0], map[string]any{"owner": "a"}, t0)
	a = next(t, rev, run)
	class, fields, inputErr := a.AdmissionRequest()
	require.Empty(t, inputErr)
	require.Equal(t, "repair", class)
	require.Equal(t, map[string]any{"owner": "a-group"}, fields)
	e := api.QueueEntry{UID: "uid", Run: "r", Class: class, Fields: encodeJSON(fields), Since: metav1.NewTime(t0)}
	run.Status = ApplyAdmission(rev, run, a, e, t0)
	require.True(t, run.Status.Admission.Admitted)
	require.Equal(t, "entered:QUEUED:,observed:QUEUED:item,decided:QUEUED:admission", kinds(run.Status))
	a = next(t, rev, run)
	require.Equal(t, Release, a.Kind)
	run.Status = ApplyAdmission(rev, run, a, api.QueueEntry{}, t0.Add(time.Minute))
	require.True(t, run.Status.Admission.Released)
	// Named sources refresh at the controller boundary before the run moves on.
	run.Status = SettleRun(rev, run, t0.Add(time.Minute))
	require.True(t, run.Status.Ended)
}

func TestTriggerQueuePrecedesEvenAnImmediateEnd(t *testing.T) {
	rev := compile(t, 1, "start: FIRST\nstates: {FIRST: {transitions: [{end: done}]}}")
	run := Run{UID: "one", Queue: "slots", Fields: &apiextensionsv1.JSON{Raw: []byte(`{"class":"repair","team":"one"}`)}}
	run.Status = Start(rev, run, t0)
	require.False(t, run.Status.Ended)
	a := next(t, rev, run)
	require.True(t, a.Implicit)
	require.Equal(t, "slots", a.Queue)
	class, fields, inputErr := a.AdmissionRequest()
	require.Empty(t, inputErr)
	require.Equal(t, "repair", class)
	require.JSONEq(t, string(run.Fields.Raw), string(encodeJSON(fields).Raw))
	reads, err := Sources(rev, run)
	require.NoError(t, err)
	require.Empty(t, reads, "a queued run reads nothing")
	run.Status = ApplyAdmission(rev, run, a, api.QueueEntry{UID: run.UID}, t0)
	require.True(t, run.Status.Ended)
	require.Zero(t, run.Status.Step)
}

func TestAdmitStepsCompileWithTheLanguage(t *testing.T) {
	for want, src := range map[string]string{
		"exactly one operation":          "start: A\nstates:\n  A: { steps: [ {admit: q, call: s.t} ] }",
		"class and fields belong to":     "start: A\nstates:\n  A: { steps: [ {call: s.t, class: x} ] }",
		"an admit step takes no forEach": "start: A\nstates:\n  A: { steps: [ {admit: q, forEach: '[1]', as: x} ] }",
		"A.steps.0.fields":               "start: A\nstates:\n  A: { steps: [ {admit: q, fields: {x: '${ nope }'}} ] }",
		"expected a call":                "start: A\nensure: [ {admit: q} ]\nstates: { A: {} }",
		"require the shared wait engine": "start: A\nobserve: {a: {tool: s.a}, b: {tool: s.b}}\nstates:\n  A: { steps: [ {id: w, waitUntil: 'a.x && b.y', deadline: 1h, atDeadline: pass} ] }",
	} {
		t.Run(want, func(t *testing.T) {
			var spec api.ProcedureSpec
			require.NoError(t, yaml.Unmarshal([]byte(src), &spec))
			_, err := Compile("p", "uid", 1, spec)
			require.ErrorIs(t, err, ErrRefused)
			require.ErrorContains(t, err, want)
		})
	}
}

func TestLeavingTheStateWithdrawsAPendingRequest(t *testing.T) {
	rev := compile(t, 1, `
start: QUEUED
states:
  QUEUED:
    steps: [{admit: slots}]
    transitions: [{end: done}]
  OTHER: {transitions: [{end: done}]}
`)
	for _, admitted := range []bool{false, true} {
		r := &runner{rev: rev, run: Run{UID: "uid"}, now: t0}
		r.run.Status = Start(rev, r.run, t0)
		r.run.Status.Admission = &api.RunAdmission{Queue: "slots", Admitted: admitted}
		r.enter("OTHER")
		// A lease stays until its release or the end of the run.
		require.Equal(t, admitted, r.run.Status.Admission != nil)
	}
}
