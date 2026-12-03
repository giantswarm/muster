package workflow

import (
	"context"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
	"github.com/giantswarm/muster/v5/pkg/logging"
	"github.com/giantswarm/muster/v5/pkg/observability"
)

// eventMetrics holds the instruments of event subscriptions and admission:
// muster_workflow_subscriptions (by condition, as last counted),
// muster_workflow_subscription_occurrences_total and _gaps_total (by event),
// muster_workflow_runs_started_by_events_total and
// muster_workflow_runs_held_total (by workflow), and
// muster_workflow_run_deliveries_total (occurrences delivered to open runs,
// by event).
type eventMetrics struct {
	occurrences metric.Int64Counter
	gaps        metric.Int64Counter
	started     metric.Int64Counter
	held        metric.Int64Counter
	deliveries  metric.Int64Counter

	mu         sync.Mutex
	conditions map[string]int64
}

// newEventMetrics creates the instruments; one that cannot be created is
// nil, and recording on it does nothing.
func newEventMetrics() *eventMetrics {
	m := otel.Meter(observability.TracerName)
	em := &eventMetrics{
		occurrences: counter(m, "muster.workflow_subscription.occurrences", "Number of new occurrences the event subscriptions received, by event.", "{occurrence}"),
		gaps:        counter(m, "muster.workflow_subscription.gaps", "Number of polls of an event subscription that came back truncated: occurrences were lost, by event.", "{gap}"),
		started:     counter(m, "muster.workflow_runs.started_by_events", "Number of workflow runs started by event occurrences, by workflow.", "{run}"),
		held:        counter(m, "muster.workflow_runs.held", "Number of workflow runs a concurrency limit held when they were created, by workflow.", "{run}"),
		deliveries:  counter(m, "muster.workflow_run.deliveries", "Number of event occurrences delivered to open workflow runs, by event.", "{occurrence}"),
	}
	_, err := m.Int64ObservableGauge("muster.workflow_subscriptions",
		metric.WithDescription("Number of event subscriptions, by condition (observing, unobserved, gap), as last counted."),
		metric.WithUnit("{subscription}"),
		metric.WithInt64Callback(em.observeConditions),
	)
	if err != nil {
		logging.Warn("WorkflowRuns", "create muster.workflow_subscriptions gauge: %v", err)
	}
	return em
}

// addBy counts n on c with one attribute.
func addBy(ctx context.Context, c metric.Int64Counter, key, value string, n int) {
	if c != nil && n > 0 {
		c.Add(ctx, int64(n), metric.WithAttributes(attribute.String(key, value)))
	}
}

// recordHeld counts a run of workflow a limit held when it was created.
func (m *workflowMetrics) recordHeld(ctx context.Context, workflow string) {
	addBy(ctx, m.events.held, fieldWorkflow, workflow, 1)
}

// recordDelivered counts what a poll of a subscription to event delivered.
func (m *workflowMetrics) recordDelivered(ctx context.Context, event string, out runstore.Delivered, gap bool) {
	addBy(ctx, m.events.occurrences, "event", event, out.Occurrences)
	addBy(ctx, m.events.deliveries, "event", event, out.Received)
	if gap {
		addBy(ctx, m.events.gaps, "event", event, 1)
	}
	for _, run := range out.Started {
		addBy(ctx, m.events.started, fieldWorkflow, run.Workflow, 1)
		if run.Held != "" {
			m.recordHeld(ctx, run.Workflow)
		}
	}
}

// setSubscriptions replaces the subscription counts the gauge reports.
func (m *workflowMetrics) setSubscriptions(subs []*runstore.Subscription) {
	counts := map[string]int64{runstore.SubscriptionObserving: 0, runstore.SubscriptionUnobserved: 0, runstore.SubscriptionGap: 0}
	for _, s := range subs {
		counts[s.Condition]++
	}
	m.events.mu.Lock()
	m.events.conditions = counts
	m.events.mu.Unlock()
}

// observeConditions reports the subscription counts last set.
func (m *eventMetrics) observeConditions(_ context.Context, o metric.Int64Observer) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for condition, n := range m.conditions {
		o.Observe(n, metric.WithAttributes(attribute.String("condition", condition)))
	}
	return nil
}
