package engine

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/muster/v5/internal/durable/call"
	api "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func TestShadowAnswerIsEvidenceOnly(t *testing.T) {
	for _, tc := range []struct{ decisionType, rule, shadow, outcome string }{
		{"yesno", "true", "false", "true"}, {"score", "3.5", "4.7", "3.5"}, {"yesno", "true", "inputs.missing", "true"},
	} {
		t.Run(tc.shadow, func(t *testing.T) {
			def := fmt.Sprintf(`start: TEST
states:
  TEST:
    steps:
      - id: result
        decide: comparison
        type: %s
        mode: shadow
        rule: "%s"
        shadow: "%s"
    transitions:
      - end: done`, tc.decisionType, tc.rule, tc.shadow)
			rev := compile(t, 1, def)
			r := Run{UID: "r"}
			st := Start(rev, r, t0)
			require.Equal(t, "done", st.Outcome)
			row := st.PendingHistory[1]
			require.Equal(t, "decided", row.Kind)
			assert.Equal(t, tc.outcome, row.Outcome)
			ev := decodeResults(row.Arguments)["shadow"].(map[string]any)
			assert.Equal(t, tc.shadow, ev["expression"])
			if tc.shadow == "inputs.missing" {
				assert.Contains(t, ev, "error")
			} else {
				assert.Contains(t, ev, "answer")
			}
		})
	}
}

func TestLongStepDefinitionRefusals(t *testing.T) {
	for _, tc := range []struct{ step, reason string }{
		{"{id: x, start: fixture.begin, follow: fixture.read, maxSilence: 1m}", "cancel"},
		{"{id: x, start: fixture.begin, follow: fixture.read, cancel: fixture.cancel, maxSilence: forever}", "duration"},
		{"{id: x, ask: a, question: q, options: [one], default: one, reversible: false}", "irreversible"},
		{"{id: x, ask: a, question: q, options: [one], default: two}", "option"},
		{"{id: x, decide: p, type: choice, mode: rule, rule: '1'}", "options"},
		{"{id: x, decide: p, type: yesno, mode: shadow, rule: 'true'}", "comparison"},
		{"{id: x, run: child, forEach: missing, as: elem}", "forEach"},
		{"{id: x, waitUntil: 'true', deadline: {quantile: 2, times: 1, atLeast: 1h}, atDeadline: pass}", "quantile"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			src := "start: A\nstates:\n  A:\n    steps:\n      - " + tc.step
			var spec api.ProcedureSpec
			require.NoError(t, yaml.Unmarshal([]byte(src), &spec))
			_, err := Compile("p", "p", 1, spec)
			require.ErrorIs(t, err, ErrRefused)
			assert.Contains(t, strings.ToLower(err.Error()), strings.ToLower(tc.reason))
		})
	}
}

func TestConditionalCleanupCheckpointsEachElement(t *testing.T) {
	rev := compile(t, 1, `
mode: live
start: WAIT
let: {items: [skip, first, second]}
onCancel:
  - forEach: items
    as: item
    if: "item != 'skip'"
    call: fixture.notify
    args: {item: "${ item }", reason: "${ run.cancelReason }"}
states:
  WAIT:
    steps: [{id: wait, waitUntil: "false", deadline: 1h, atDeadline: pass}]
    transitions: [{end: done}]
`)
	r := Run{UID: "r"}
	r.Status = Start(rev, r, t0)
	r.Status = Cancel(rev, r, "withdrawn", t0)
	var keys []string
	for _, item := range []string{"first", "second"} {
		a := next(t, rev, r)
		assert.Equal(t, item, a.Args["item"])
		assert.Equal(t, "withdrawn", a.Args["reason"])
		assert.Equal(t, a, next(t, rev, r))
		keys = append(keys, a.Key)
		r.Status = ApplyCall(rev, r, a, CallOutcome{Class: call.OK}, t0)
	}
	assert.NotEqual(t, keys[0], keys[1])
	assert.Equal(t, None, next(t, rev, r).Kind)
	assert.True(t, r.Status.Ended)
	assert.Equal(t, "cancelled", r.Status.Outcome)
}
