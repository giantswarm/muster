package runs

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"k8s.io/apimachinery/pkg/api/meta"
)

// Two musters on one API server, each driving its own namespace, as two
// installations or a scenario runner's parallel instances are.
func TestTwoMustersOnOneAPIServerLeaveEachOthersRunsAlone(t *testing.T) {
	h := newHarness(t)
	a := h.c
	b, err := New(Config{
		Client: h.client, Namespace: "muster-b", History: h.history, Revisions: HistoryRevisions{Store: h.memory},
		Tools: h.tools, Fence: h.fence, Clock: h.clock, Meter: sdkmetric.NewMeterProvider().Meter("b"),
		Track: func(string) func() { return func() {} },
	})
	require.NoError(t, err)

	h.applyProcedureIn(ns, "p", 1, specC)
	h.createRunIn(ns, "r", "p", "fixture/a")
	h.reconcileIn(ns, "r")
	h.c = b
	h.applyProcedureIn("muster-b", "p", 1, specC)
	h.createRunIn("muster-b", "r", "p", "fixture/b")
	h.reconcileIn("muster-b", "r")

	for _, other := range []struct {
		c  *Controller
		ns string
	}{{b, ns}, {a, "muster-b"}} {
		before := h.getIn(other.ns, "r")
		require.NotNil(t, before.Status.Revision, "its own muster started it")
		h.c = other.c
		h.reconcileIn(other.ns, "r")
		after := h.getIn(other.ns, "r")
		assert.Equal(t, before.ResourceVersion, after.ResourceVersion, "the other muster writes nothing into %s", other.ns)
		assert.Nil(t, meta.FindStatusCondition(after.Status.Conditions, ConditionBlocked))
	}

	h.createRunIn("elsewhere", "r", "p", "fixture/c")
	h.c = a
	h.reconcileIn("elsewhere", "r")
	blocked := meta.FindStatusCondition(h.getIn("elsewhere", "r").Status.Conditions, ConditionBlocked)
	require.NotNil(t, blocked, "a run nothing started is told why")
	assert.Equal(t, ReasonNoPrincipal, blocked.Reason)
	rv := h.getIn("elsewhere", "r").ResourceVersion
	h.c = b
	h.reconcileIn("elsewhere", "r")
	assert.Equal(t, rv, h.getIn("elsewhere", "r").ResourceVersion, "nor does the other muster write it again")
}
