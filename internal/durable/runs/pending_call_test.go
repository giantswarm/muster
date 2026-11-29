package runs

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func TestCancelAfterProviderStartedBeforeHandleCheckpoint(t *testing.T) {
	h := newHarness(t)
	h.fixture("work", "followed-task")
	h.serve("pro.get_issue_details", true, text(`{"status":"In Progress"}`))
	h.serve("beekeeper.offer_task", false, text(`{"handle":"task-1"}`))
	h.serve("beekeeper.cancel_task", false, text(`{"cancelled":true}`))
	h.createRun("work-1", "work", "fixture/issue")
	h.intercept(interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c ctrlclient.Client, sub string, obj ctrlclient.Object, opts ...ctrlclient.SubResourceUpdateOption) error {
		if run, ok := obj.(*api.ProcedureRun); ok && len(run.Status.Tasks) > 0 {
			return errAway
		}
		return c.SubResource(sub).Update(ctx, obj, opts...)
	}})
	_, err := h.c.ReconcileRun(h.ctx, key("work-1"))
	require.ErrorIs(t, err, errAway)
	run := h.get("work-1")
	require.NotNil(t, run.Status.PendingCall)
	run.Annotations = map[string]string{CancelAnnotation: "withdrawn"}
	require.NoError(t, h.client.Update(h.ctx, run))
	h.restart()
	h.reconcile("work-1")
	starts := h.tools.requests("beekeeper.offer_task")
	require.Len(t, starts, 2)
	assert.Equal(t, starts[0].key, starts[1].key)
	assert.Equal(t, starts[0].args, starts[1].args)
	cancel := h.tools.requests("beekeeper.cancel_task")
	require.Len(t, cancel, 1)
	assert.Equal(t, "task-1", cancel[0].args["handle"])
	assert.Equal(t, "cancelled", h.get("work-1").Status.Outcome)
}
