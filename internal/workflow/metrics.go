package workflow

import (
	"context"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
	"github.com/giantswarm/muster/v5/pkg/logging"
	"github.com/giantswarm/muster/v5/pkg/observability"
)

// workflowMetrics holds the OTel instruments of workflow runs. Exported via
// the Prometheus OTEL exporter these become muster_workflow_runs_total,
// muster_workflow_run_duration_seconds, muster_workflow_run_store_errors_total,
// muster_workflow_runs_open, muster_workflow_run_wait_timeouts_total,
// muster_workflow_run_signals_total, muster_workflow_run_children_total and
// muster_workflow_run_held_writes_total. The run metrics carry dry_run.
type workflowMetrics struct {
	runs         metric.Int64Counter
	duration     metric.Float64Histogram
	storeErrors  metric.Int64Counter
	waitTimeouts metric.Int64Counter
	signals      metric.Int64Counter
	children     metric.Int64Counter
	heldWrites   metric.Int64Counter
	events       *eventMetrics

	mu   sync.Mutex
	open []runstore.OpenCount
}

// newWorkflowMetrics creates the instruments of workflow runs. Instrument
// creation failures are logged and leave the affected instrument nil;
// recording on a nil instrument is a no-op, so tracking never fails.
func newWorkflowMetrics() *workflowMetrics {
	m := otel.Meter(observability.TracerName)
	wm := &workflowMetrics{events: newEventMetrics()}

	var err error
	wm.runs, err = m.Int64Counter("muster.workflow_runs",
		metric.WithDescription("Number of workflow runs that ended, by workflow and status."),
		metric.WithUnit("{run}"),
	)
	if err != nil {
		logging.Warn("WorkflowRuns", "create muster.workflow_runs counter: %v", err)
	}

	wm.duration, err = m.Float64Histogram("muster.workflow_run.duration",
		metric.WithDescription("Duration of workflow runs from their start to their end."),
		metric.WithUnit("s"),
	)
	if err != nil {
		logging.Warn("WorkflowRuns", "create muster.workflow_run.duration histogram: %v", err)
	}

	wm.storeErrors, err = m.Int64Counter("muster.workflow_run.store_errors",
		metric.WithDescription("Number of times the workflow run store failed to keep a run."),
		metric.WithUnit("{error}"),
	)
	if err != nil {
		logging.Warn("WorkflowRuns", "create muster.workflow_run.store_errors counter: %v", err)
	}

	wm.waitTimeouts = counter(m, "muster.workflow_run.wait_timeouts", "Number of waits that reached their timeout, by workflow.", "{wait}")
	wm.signals = counter(m, "muster.workflow_run.signals", "Number of signals sent to workflow runs, by workflow.", "{signal}")
	wm.children = counter(m, "muster.workflow_run.children", "Number of child runs workflow steps started, by the child's workflow.", "{run}")
	wm.heldWrites = counter(m, "muster.workflow_run.held_writes", "Number of writes dry runs held instead of making, by workflow.", "{write}")

	_, err = m.Int64ObservableGauge("muster.workflow_runs.open",
		metric.WithDescription("Number of open workflow runs (queued, running, waiting), by workflow, status and dry_run, as last counted."),
		metric.WithUnit("{run}"),
		metric.WithInt64Callback(wm.observeOpen),
	)
	if err != nil {
		logging.Warn("WorkflowRuns", "create muster.workflow_runs.open gauge: %v", err)
	}
	return wm
}

// recordRun records a run that ended, keyed by its workflow, status and
// whether it was dry.
func (m *workflowMetrics) recordRun(ctx context.Context, run *runstore.Run, status runstore.Status, d time.Duration) {
	attrs := metric.WithAttributes(
		attribute.String(fieldWorkflow, run.Workflow),
		attribute.String("status", string(status)),
		attribute.Bool(attrDryRun, run.DryRun),
	)
	if m.runs != nil {
		m.runs.Add(ctx, 1, attrs)
	}
	if m.duration != nil {
		m.duration.Record(ctx, d.Seconds(), attrs)
	}
}

// recordStoreError counts a failure of the run store for workflow, so
// persistence failures become an observable signal.
func (m *workflowMetrics) recordStoreError(ctx context.Context, workflow string) {
	if m.storeErrors != nil {
		m.storeErrors.Add(ctx, 1, metric.WithAttributes(attribute.String(fieldWorkflow, workflow)))
	}
}

// counter creates a counter, nil (a no-op) when that fails.
func counter(m metric.Meter, name, description, unit string) metric.Int64Counter {
	c, err := m.Int64Counter(name, metric.WithDescription(description), metric.WithUnit(unit))
	if err != nil {
		logging.Warn("WorkflowRuns", "create %s counter: %v", name, err)
	}
	return c
}

// add counts one for workflow on c.
func add(ctx context.Context, c metric.Int64Counter, workflow string) {
	if c != nil {
		c.Add(ctx, 1, metric.WithAttributes(attribute.String(fieldWorkflow, workflow)))
	}
}

// recordWaitTimeout counts a wait of workflow that reached its timeout.
func (m *workflowMetrics) recordWaitTimeout(ctx context.Context, workflow string) {
	add(ctx, m.waitTimeouts, workflow)
}

// recordSignal counts a signal sent to a run of workflow.
func (m *workflowMetrics) recordSignal(ctx context.Context, workflow string) {
	add(ctx, m.signals, workflow)
}

// recordChild counts a child run of workflow a workflow step started.
func (m *workflowMetrics) recordChild(ctx context.Context, workflow string) {
	add(ctx, m.children, workflow)
}

// recordHeldWrites counts n writes a dry run of workflow held.
func (m *workflowMetrics) recordHeldWrites(ctx context.Context, workflow string, n int) {
	addBy(ctx, m.heldWrites, fieldWorkflow, workflow, n)
}

// setOpenRuns replaces the open run counts the gauge reports.
func (m *workflowMetrics) setOpenRuns(counts []runstore.OpenCount) {
	m.mu.Lock()
	m.open = counts
	m.mu.Unlock()
}

// observeOpen reports the open run counts last set, by workflow, status and
// dry_run. The runs' namespace is no label: it would clash with the
// namespace label the scrape adds.
func (m *workflowMetrics) observeOpen(_ context.Context, o metric.Int64Observer) error {
	type key struct {
		workflow string
		status   runstore.Status
		dry      bool
	}
	m.mu.Lock()
	sums := map[key]int64{}
	for _, c := range m.open {
		sums[key{c.Workflow, c.Status, c.DryRun}] += c.Count
	}
	m.mu.Unlock()
	for k, n := range sums {
		o.Observe(n, metric.WithAttributes(
			attribute.String(fieldWorkflow, k.workflow),
			attribute.String("status", string(k.status)),
			attribute.Bool(attrDryRun, k.dry),
		))
	}
	return nil
}

// attrDryRun is the label of the run metrics that says whether a run is dry.
const attrDryRun = "dry_run"
