package runs

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// points returns the value of every data point of the named metric, keyed
// by its attributes' values joined with "/" in key order.
func (h *harness) points(name string) map[string]float64 {
	h.t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(h.t, h.reader.Collect(context.Background(), &rm))
	out := map[string]float64{}
	label := func(set attribute.Set) string {
		var parts []string
		for _, kv := range set.ToSlice() {
			parts = append(parts, kv.Value.String())
		}
		return strings.Join(parts, "/")
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			switch d := m.Data.(type) {
			case metricdata.Gauge[int64]:
				for _, p := range d.DataPoints {
					out[label(p.Attributes)] = float64(p.Value)
				}
			case metricdata.Gauge[float64]:
				for _, p := range d.DataPoints {
					out[label(p.Attributes)] = p.Value
				}
			case metricdata.Sum[int64]:
				for _, p := range d.DataPoints {
					out[label(p.Attributes)] = float64(p.Value)
				}
			case metricdata.Histogram[float64]:
				for _, p := range d.DataPoints {
					out[label(p.Attributes)] = p.Sum
				}
			}
		}
	}
	return out
}

func TestMetricsCountOpenRunsWithoutALabelPerRun(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("p", 1, specC)
	h.applyProcedure("q", 1, specC)
	assert.Equal(t, map[string]float64{"muster/p": 0, "muster/q": 0}, h.points("muster.procedure_waits_past_deadline"),
		"every known Procedure reports, 0 included")

	h.createRun("p-1", "p", "fixture/1")
	h.createRun("p-2", "p", "fixture/2")
	h.reconcile("p-1")
	h.clock.Step(10 * time.Minute)
	h.reconcile("p-2")
	h.drain()
	assert.Equal(t, map[string]float64{"live/muster/p/WAITING": 2}, h.points("muster.procedure_runs"))
	assert.Equal(t, map[string]float64{"live/muster/p/WAITING": 600}, h.points("muster.procedure_run_state_age"),
		"the age of the oldest run in the state")

	h.clock.Step(2 * time.Hour)
	assert.Equal(t, map[string]float64{"muster/p": 2, "muster/q": 0}, h.points("muster.procedure_waits_past_deadline"))

	h.drain()
	assert.Empty(t, h.points("muster.procedure_runs"), "ended runs are not counted")
	durations := h.points("muster.procedure_state_duration")
	assert.InDelta(t, 2*7200+600, durations["live/p/WAITING"], 0.001, "both runs left WAITING at 11:10")
	assert.Contains(t, durations, "live/p/ESCALATED")

	delete(h.tools.readOnly, "fixture.check")
	h.createRun("p-3", "p", "fixture/3")
	h.reconcile("p-3")
	h.reconcile("p-3")
	assert.Equal(t, float64(2), h.points("muster.procedure_reconcile_errors")["run/unresolved"],
		"a wait whose tool is not served holds before any poll, as a call does")

	require.NoError(t, h.client.Delete(h.ctx, h.procedure("q")))
	require.NoError(t, h.c.ReconcileProcedure(h.ctx, key("q")))
	assert.NotContains(t, h.points("muster.procedure_waits_past_deadline"), "muster/q", "a deleted Procedure stops reporting")
}
