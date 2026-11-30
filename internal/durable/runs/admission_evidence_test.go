package runs

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func TestGateAnswerLeavesTheLedgerOnceTheRunRecordedIt(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("work", 1, queueProcedure)
	require.NoError(t, h.client.Create(h.ctx, &api.Queue{
		ObjectMeta: metav1.ObjectMeta{Name: "starts", Namespace: ns, Generation: 1},
		Spec: api.QueueSpec{Gates: []api.QueueGate{{
			Name: "capacity", Tool: "fixture.capacity", Pass: "result.available", Reason: "'no capacity'", MaxAge: "5m",
		}}},
	}))
	h.serve("fixture.capacity", true, text(`{"available":true}`))
	h.createRun("a", "work", "a")
	h.reconcile("a")
	reconcile := func() *api.Queue {
		require.NoError(t, h.c.reconcileQueue(h.ctx, key("starts")))
		return h.ledger()
	}
	reconcile()
	h.pollGates()
	granted := reconcile()
	require.Len(t, granted.Status.Leases, 1)
	require.Len(t, granted.Status.Leases[0].Readings, 1, "the grant carries the answer to its run")

	h.reconcile("a")
	require.Equal(t, "WORKING", h.get("a").Status.State)
	rows, err := h.memory.List(h.ctx, "uid-a")
	require.NoError(t, err)
	answers := 0
	for _, row := range rows {
		if row.Kind == "observed" && row.Tool == "fixture.capacity" {
			answers++
			require.JSONEq(t, `{"available":true}`, string(row.Arguments))
		}
	}
	require.Equal(t, 1, answers)

	kept := reconcile()
	require.Len(t, kept.Status.Leases, 1)
	require.Empty(t, kept.Status.Leases[0].Readings, "the run's history holds the answer now")
	require.Equal(t, granted.Status.Leases[0].Inputs, kept.Status.Leases[0].Inputs)
	require.Equal(t, granted.Status.LedgerVersion, kept.Status.LedgerVersion, "the ledger itself is unchanged")
	require.Equal(t, kept.ResourceVersion, reconcile().ResourceVersion)
}
