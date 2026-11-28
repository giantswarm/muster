package leader

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"k8s.io/client-go/kubernetes/fake"
)

// collect returns the value of every data point of the named metric, keyed
// by its "decision" attribute ("" when it has none).
func collect(t *testing.T, reader *sdkmetric.ManualReader, name string) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	out := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			var points []metricdata.DataPoint[int64]
			switch d := m.Data.(type) {
			case metricdata.Gauge[int64]:
				points = d.DataPoints
			case metricdata.Sum[int64]:
				points = d.DataPoints
			}
			for _, p := range points {
				lease, _ := p.Attributes.Value(attribute.Key("lease"))
				assert.Equal(t, "muster", lease.AsString())
				decision, _ := p.Attributes.Value(attribute.Key("decision"))
				out[decision.AsString()] = p.Value
			}
		}
	}
	return out
}

func TestInstrumentReportsLeadershipAndDecisions(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	cs := fake.NewClientset()
	r := newReplica(t, cs, "replica-0")
	require.NoError(t, r.Instrument(meter))

	assert.Equal(t, map[string]int64{"": 0}, collect(t, reader, "muster.procedure_controller_leader"),
		"a replica that does not lead reports 0, not nothing")

	stop := r.run(t, nil)
	require.Eventually(t, r.leading.Load, eventually, tick)
	assert.Equal(t, map[string]int64{"": 1}, collect(t, reader, "muster.procedure_controller_leader"))

	stop()
	assert.Equal(t, map[string]int64{"": 0}, collect(t, reader, "muster.procedure_controller_leader"))
	decisions := collect(t, reader, "muster.procedure_controller_leader_decisions")
	assert.Equal(t, int64(1), decisions["acquired"])
	assert.Equal(t, int64(1), decisions["released"])
	assert.True(t, r.saw(Released), "the decision still reaches OnDecision")
}
