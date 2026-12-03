package workflow

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
	"github.com/giantswarm/muster/v5/pkg/observability"
)

// These tests define the contract for workflow run metrics: a counter and a
// duration histogram keyed by {workflow,status}, a store-error counter so
// empty dashboards become an observable signal, and a gauge of open runs.

func setupWorkflowMeter(t *testing.T) *sdkmetric.ManualReader {
	t.Helper()
	r := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(r))
	prev := otel.GetMeterProvider()
	otel.SetMeterProvider(mp)
	t.Cleanup(func() { otel.SetMeterProvider(prev) })
	return r
}

func TestWorkflowMetricsRecordRun(t *testing.T) {
	reader := setupWorkflowMeter(t)
	m := newWorkflowMetrics()

	m.recordRun(context.Background(), &runstore.Run{Workflow: "alpha", DryRun: true}, runstore.StatusCompleted, 1500*time.Millisecond)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))

	var sawCounter, sawHistogram bool
	for _, sm := range rm.ScopeMetrics {
		for _, mm := range sm.Metrics {
			switch mm.Name {
			case "muster.workflow_runs":
				sawCounter = true
				sum, ok := mm.Data.(metricdata.Sum[int64])
				require.True(t, ok, "workflow_runs should be a Sum[int64]")
				require.Len(t, sum.DataPoints, 1)
				dp := sum.DataPoints[0]
				require.Equal(t, int64(1), dp.Value)
				wf, _ := dp.Attributes.Value("workflow")
				status, _ := dp.Attributes.Value("status")
				dry, _ := dp.Attributes.Value("dry_run")
				require.Equal(t, "alpha", wf.AsString())
				require.Equal(t, string(runstore.StatusCompleted), status.AsString())
				require.True(t, dry.AsBool(), "the run was dry")
			case "muster.workflow_run.duration":
				sawHistogram = true
				hist, ok := mm.Data.(metricdata.Histogram[float64])
				require.True(t, ok, "workflow_run.duration should be a Histogram[float64]")
				require.Len(t, hist.DataPoints, 1)
				require.Equal(t, uint64(1), hist.DataPoints[0].Count)
			}
		}
	}
	require.True(t, sawCounter, "expected muster.workflow_executions counter")
	require.True(t, sawHistogram, "expected muster.workflow_run.duration histogram")
}

func TestWorkflowMetricsRecordStoreError(t *testing.T) {
	reader := setupWorkflowMeter(t)
	m := newWorkflowMetrics()

	m.recordStoreError(context.Background(), "alpha")

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))

	var saw bool
	for _, sm := range rm.ScopeMetrics {
		for _, mm := range sm.Metrics {
			if mm.Name == "muster.workflow_run.store_errors" {
				saw = true
				sum, ok := mm.Data.(metricdata.Sum[int64])
				require.True(t, ok, "store_errors should be a Sum[int64]")
				require.Len(t, sum.DataPoints, 1)
				require.Equal(t, int64(1), sum.DataPoints[0].Value)
			}
		}
	}
	require.True(t, saw, "expected muster.workflow_run.store_errors counter")
}

// The run duration histogram carries unit "s", the shape
// observability.SecondsHistogramView matches on, and therefore aggregates with
// SecondsHistogramBoundaries rather than the SDK's millisecond defaults.
func TestWorkflowDurationHistogramUsesSecondsBuckets(t *testing.T) {
	r := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(r),
		sdkmetric.WithView(observability.SecondsHistogramView()),
	)
	prev := otel.GetMeterProvider()
	otel.SetMeterProvider(mp)
	t.Cleanup(func() { otel.SetMeterProvider(prev) })

	newWorkflowMetrics().recordRun(t.Context(), &runstore.Run{Workflow: "alpha"}, runstore.StatusCompleted, 90*time.Second)

	var rm metricdata.ResourceMetrics
	require.NoError(t, r.Collect(t.Context(), &rm))

	var seen bool
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "muster.workflow_run.duration" {
				continue
			}
			seen = true
			hist, ok := m.Data.(metricdata.Histogram[float64])
			require.True(t, ok)
			require.Len(t, hist.DataPoints, 1)
			require.Equal(t, observability.SecondsHistogramBoundaries(), hist.DataPoints[0].Bounds)
		}
	}
	require.True(t, seen, "expected muster.workflow_run.duration histogram")
}

func TestWorkflowMetricsOpenRunsGauge(t *testing.T) {
	reader := setupWorkflowMeter(t)
	m := newWorkflowMetrics()
	m.setOpenRuns([]runstore.OpenCount{
		{Namespace: "muster", Workflow: "alpha", Status: runstore.StatusWaiting, Count: 3},
		{Namespace: "org-a", Workflow: "alpha", Status: runstore.StatusWaiting, DryRun: true, Count: 2},
	})

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	var saw bool
	for _, sm := range rm.ScopeMetrics {
		for _, mm := range sm.Metrics {
			if mm.Name != "muster.workflow_runs.open" {
				continue
			}
			saw = true
			gauge, ok := mm.Data.(metricdata.Gauge[int64])
			require.True(t, ok, "workflow_runs.open should be a Gauge[int64]")
			require.Len(t, gauge.DataPoints, 2, "dry and live runs apart")
			byDry := map[bool]int64{}
			for _, dp := range gauge.DataPoints {
				status, _ := dp.Attributes.Value("status")
				require.Equal(t, "waiting", status.AsString())
				dry, _ := dp.Attributes.Value("dry_run")
				byDry[dry.AsBool()] = dp.Value
			}
			require.Equal(t, map[bool]int64{false: 3, true: 2}, byDry)
		}
	}
	require.True(t, saw, "expected muster.workflow_runs.open gauge")
}

func TestWorkflowMetricsHeldWrites(t *testing.T) {
	reader := setupWorkflowMeter(t)
	m := newWorkflowMetrics()
	m.recordHeldWrites(context.Background(), "alpha", 2)
	m.recordHeldWrites(context.Background(), "alpha", 0)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	var saw bool
	for _, sm := range rm.ScopeMetrics {
		for _, mm := range sm.Metrics {
			if mm.Name != "muster.workflow_run.held_writes" {
				continue
			}
			saw = true
			sum, ok := mm.Data.(metricdata.Sum[int64])
			require.True(t, ok)
			require.Len(t, sum.DataPoints, 1)
			require.Equal(t, int64(2), sum.DataPoints[0].Value)
		}
	}
	require.True(t, saw, "expected muster.workflow_run.held_writes counter")
}
