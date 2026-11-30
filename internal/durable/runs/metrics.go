package runs

import (
	"context"
	"fmt"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"

	"github.com/giantswarm/muster/v5/internal/durable/engine"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// stateBuckets are the histogram buckets of the time a run spends in a
// state, in seconds: from a second to a week.
var stateBuckets = []float64{1, 10, 60, 300, 900, 3600, 4 * 3600, 12 * 3600, 86400, 3 * 86400, 7 * 86400}

// openRun is what the metrics know of one open run.
type openRun struct {
	namespace, procedure, state, mode string
	enteredAt                         time.Time
	// deadline is the deadline of the wait the run is in; zero for none.
	deadline time.Time
	// stalled says whether the run has a true Stalled condition.
	stalled bool
}

// metrics publishes the controller's view of the runs, with no label per
// run:
//
//   - muster_procedure_runs{namespace,procedure,state,mode}: open runs.
//   - muster_procedure_run_state_age_seconds{namespace,procedure,state,mode}:
//     how long the oldest of them has been in its state.
//   - muster_procedure_state_duration_seconds{procedure,state,mode}: how long
//     runs spent in a state, recorded as they leave it.
//   - muster_procedure_reconcile_errors_total{kind,reason}.
//   - muster_procedure_waits_past_deadline{namespace,procedure}: open waits
//     whose deadline has passed, 0 for every Procedure known.
//   - muster_procedure_stalls{namespace,procedure}: open runs stalled on a
//     silent heartbeat or a wait past its deadline, 0 for every Procedure
//     known.
//
// Ages and deadlines are measured on the injected clock.
type metrics struct {
	clock                   clock.PassiveClock
	queues                  map[types.NamespacedName]queueSample
	evaluations, admissions metric.Int64Counter
	held                    metric.Int64ObservableGauge
	queueAge                metric.Float64ObservableGauge

	mu         sync.Mutex
	runs       map[types.NamespacedName]openRun
	procedures map[types.NamespacedName]struct{}

	runsGauge  metric.Int64ObservableGauge
	ageGauge   metric.Float64ObservableGauge
	pastGauge  metric.Int64ObservableGauge
	stallGauge metric.Int64ObservableGauge
	duration   metric.Float64Histogram
	errors     metric.Int64Counter
	bugs       metric.Int64Counter
	heldWrites metric.Int64Counter
}

func newMetrics(meter metric.Meter, clk clock.PassiveClock) (*metrics, error) {
	m := &metrics{clock: clk, runs: map[types.NamespacedName]openRun{}, procedures: map[types.NamespacedName]struct{}{}}
	var err error
	if m.runsGauge, err = meter.Int64ObservableGauge("muster.procedure_runs",
		metric.WithDescription("Open durable runs by Procedure, state and mode.")); err != nil {
		return nil, fmt.Errorf("failed to create the procedure runs gauge: %w", err)
	}
	if m.ageGauge, err = meter.Float64ObservableGauge("muster.procedure_run_state_age",
		metric.WithDescription("How long the oldest open run in each state has been in it."), metric.WithUnit("s")); err != nil {
		return nil, fmt.Errorf("failed to create the procedure run state age gauge: %w", err)
	}
	if m.pastGauge, err = meter.Int64ObservableGauge("muster.procedure_waits_past_deadline",
		metric.WithDescription("Open waits whose deadline has passed, by Procedure; 0 for every Procedure known.")); err != nil {
		return nil, fmt.Errorf("failed to create the waits past deadline gauge: %w", err)
	}
	if m.stallGauge, err = meter.Int64ObservableGauge("muster.procedure_stalls",
		metric.WithDescription("Open runs stalled on a silent heartbeat or a wait past its deadline, by Procedure; 0 for every Procedure known.")); err != nil {
		return nil, fmt.Errorf("failed to create the procedure stalls gauge: %w", err)
	}
	if m.duration, err = meter.Float64Histogram("muster.procedure_state_duration",
		metric.WithDescription("Time durable runs spent in a state, recorded when they left it."), metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(stateBuckets...)); err != nil {
		return nil, fmt.Errorf("failed to create the procedure state duration histogram: %w", err)
	}
	if m.bugs, err = meter.Int64Counter("muster.procedure_bugs", metric.WithDescription("New ProcedureRun bug conditions.")); err != nil {
		return nil, err
	}
	if m.heldWrites, err = meter.Int64Counter("muster.procedure_held_writes",
		metric.WithDescription("Writes held by dry runs without being executed, by namespace, Procedure and mode.")); err != nil {
		return nil, fmt.Errorf("failed to create the procedure held writes counter: %w", err)
	}
	if m.errors, err = meter.Int64Counter("muster.procedure_reconcile_errors",
		metric.WithDescription("Errors reconciling Procedures and ProcedureRuns, by kind and reason."), metric.WithUnit("{error}")); err != nil {
		return nil, fmt.Errorf("failed to create the procedure reconcile errors counter: %w", err)
	}
	if _, err := meter.RegisterCallback(m.observe, m.runsGauge, m.ageGauge, m.pastGauge, m.stallGauge); err != nil {
		return nil, fmt.Errorf("failed to register the procedure run gauges: %w", err)
	}
	if err := m.initQueues(meter); err != nil {
		return nil, err
	}
	return m, nil
}

type stateKey struct{ namespace, procedure, state, mode string }

type procedureKey struct{ namespace, procedure string }

// observe reports the gauges; the SDK calls it on each collection.
func (m *metrics) observe(_ context.Context, o metric.Observer) error {
	now := m.clock.Now()
	m.mu.Lock()
	count := map[stateKey]int64{}
	oldest := map[stateKey]time.Time{}
	past := map[procedureKey]int64{}
	stalls := map[procedureKey]int64{}
	for key := range m.procedures {
		past[procedureKey{key.Namespace, key.Name}] = 0
	}
	for _, r := range m.runs {
		k := stateKey{r.namespace, r.procedure, r.state, r.mode}
		count[k]++
		if t, ok := oldest[k]; !ok || r.enteredAt.Before(t) {
			oldest[k] = r.enteredAt
		}
		pk := procedureKey{r.namespace, r.procedure}
		if r.stalled {
			stalls[pk]++
		}
		if !r.deadline.IsZero() && r.deadline.Before(now) {
			past[pk]++
		} else if _, ok := past[pk]; !ok {
			past[pk] = 0
		}
	}
	m.mu.Unlock()
	for k, n := range count {
		attrs := metric.WithAttributes(attribute.String("namespace", k.namespace), attribute.String("procedure", k.procedure),
			attribute.String("state", k.state), attribute.String("mode", k.mode))
		o.ObserveInt64(m.runsGauge, n, attrs)
		age := 0.0
		if t := oldest[k]; !t.IsZero() {
			age = max(now.Sub(t).Seconds(), 0)
		}
		o.ObserveFloat64(m.ageGauge, age, attrs)
	}
	for k, n := range past {
		attrs := metric.WithAttributes(attribute.String("namespace", k.namespace), attribute.String("procedure", k.procedure))
		o.ObserveInt64(m.pastGauge, n, attrs)
		o.ObserveInt64(m.stallGauge, stalls[k], attrs)
	}
	return nil
}

// observeRun records what the run is now: open, or gone from the gauges
// once it ended.
func (m *metrics) observeRun(run *musterv1alpha1.ProcedureRun) {
	key := keyOf(run)
	st := run.Status
	m.mu.Lock()
	defer m.mu.Unlock()
	if st.Ended || st.State == "" {
		delete(m.runs, key)
		return
	}
	r := openRun{namespace: run.Namespace, procedure: run.Spec.Procedure, state: st.State, mode: string(st.Mode),
		stalled: meta.IsStatusConditionTrue(st.Conditions, engine.ConditionStalled)}
	if st.EnteredAt != nil {
		r.enteredAt = st.EnteredAt.Time
	}
	if st.Wait != nil {
		r.deadline = st.Wait.Deadline.Time
	}
	m.runs[key] = r
}

// left records how long the run spent in its state when next leaves it: for
// another state, a new attempt of it, or the run's end.
func (m *metrics) left(run *musterv1alpha1.ProcedureRun, next *musterv1alpha1.ProcedureRunStatus) {
	prev := run.Status
	if prev.State == "" || prev.Ended || prev.EnteredAt == nil {
		return
	}
	if next.State == prev.State && next.Attempts[prev.State] == prev.Attempts[prev.State] && !next.Ended {
		return
	}
	spent := m.clock.Now().Sub(prev.EnteredAt.Time).Seconds()
	m.duration.Record(context.Background(), max(spent, 0), metric.WithAttributes(
		attribute.String("procedure", run.Spec.Procedure), attribute.String("state", prev.State),
		attribute.String("mode", string(prev.Mode))))
}

func (m *metrics) reconcileError(kind, reason string) {
	m.errors.Add(context.Background(), 1, metric.WithAttributes(attribute.String("kind", kind), attribute.String("reason", reason)))
}

func (m *metrics) forgetRun(key types.NamespacedName) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.runs, key)
}

func (m *metrics) knowProcedure(key types.NamespacedName) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.procedures[key] = struct{}{}
}

func (m *metrics) forgetProcedure(key types.NamespacedName) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.procedures, key)
}

// reset forgets every run and Procedure, as a follower knows none.
func (m *metrics) reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runs = map[types.NamespacedName]openRun{}
	m.procedures = map[types.NamespacedName]struct{}{}
	m.queues = map[types.NamespacedName]queueSample{}
}
