package runs

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/giantswarm/muster/v5/internal/durable/triggers"
)

// statusWrites counts the status writes the controller makes from now on.
func (h *harness) statusWrites() *int {
	n := 0
	h.intercept(interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c ctrlclient.Client, sub string, obj ctrlclient.Object, opts ...ctrlclient.SubResourceUpdateOption) error {
		n++
		return c.SubResource(sub).Update(ctx, obj, opts...)
	}})
	return &n
}

// A state that reads a refused named observation while its wait polls its
// own tool has one writer of SourceRefused: the condition settles and the run
// waits, instead of the two paths undoing each other's write forever.
func TestARefusedSourceBesideAnInlineWaitSettles(t *testing.T) {
	h := newHarness(t)
	h.serve("fixture.status", false, text(`{"merged":false}`))
	h.applyProcedure("p", 1, `
mode: live
start: WAIT
escalate: ESCALATED
observe:
  pr:
    tool: fixture.status
    args: { subject: "${ subject }" }
states:
  WAIT:
    steps:
      - id: ready
        observe: fixture.check
        args: { subject: "${ subject }" }
        waitUntil: "ready.status == 'done'"
        deadline: 1h
        atDeadline: escalate
    transitions:
      - when: "pr.merged"
        end: merged
      - end: other
  ESCALATED:
    transitions:
      - end: escalated
`)
	h.createRun("r", "p", "fixture/1")
	h.reconcile("r")
	cond := condition(h.get("r").Status.Conditions, ConditionSourceRefused)
	require.NotNil(t, cond, "the refused named source shows")
	assert.Equal(t, triggers.ReasonNotReadOnly, cond.Reason)

	writes := h.statusWrites()
	for range 3 {
		req, err := h.c.ReconcileRun(h.ctx, key("r"))
		require.NoError(t, err)
		assert.Equal(t, RequeueNone, req, "the run waits")
	}
	assert.Zero(t, *writes, "nothing changed, nothing written")
	assert.NotNil(t, condition(h.get("r").Status.Conditions, ConditionSourceRefused))
}

// The same beside an ask, whose answer is read on its own schedule: the
// condition holds across polls instead of flipping at each one.
func TestARefusedSourceBesideAnAskHolds(t *testing.T) {
	h := newHarness(t)
	h.serve("fixture.status", false, text(`{"merged":false}`))
	h.serve("klaus.create_decision", false, text(`{"decision":"d-1"}`))
	h.serve("klaus.decision", true, text(`{"status":"open"}`))
	h.applyProcedure("p", 1, `
mode: live
start: CONFIRMING
escalate: ESCALATED
observe:
  pr:
    tool: fixture.status
    args: { subject: "${ subject }" }
states:
  CONFIRMING:
    steps:
    - id: confirm
      ask: bob
      question: ok?
      options: [yes, no]
      default: yes
      deadline: 1h
      atDeadline: default
    transitions:
    - when: pr.merged
      end: merged
    - end: filed
  ESCALATED:
    transitions:
    - end: escalated
`)
	h.createRun("r", "p", "fixture/1")
	h.reconcile("r")
	first := condition(h.get("r").Status.Conditions, ConditionSourceRefused)
	require.NotNil(t, first)
	for range 4 {
		h.clock.Step(DefaultPollInterval)
		h.reconcile("r")
		cond := condition(h.get("r").Status.Conditions, ConditionSourceRefused)
		require.NotNil(t, cond, "the refusal stays while the answer is read")
		assert.Equal(t, first.LastTransitionTime, cond.LastTransitionTime)
	}
	assert.Greater(t, h.tools.count("klaus.decision"), 1, "the answer is read on its schedule")
}
