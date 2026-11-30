package runs

import (
	"context"
	"errors"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

type holdLabel struct{ limit, gate string }
type queueSample struct {
	counts map[holdLabel]int64
	oldest time.Time
}

func (m *metrics) initQueues(meter metric.Meter) error {
	var e1, e2, e3, e4 error
	m.queues = map[types.NamespacedName]queueSample{}
	m.evaluations, e1 = meter.Int64Counter("muster.queue_admission_evaluations", metric.WithDescription("Evaluations of a queue's admission policy."))
	m.admissions, e2 = meter.Int64Counter("muster.queue_admissions", metric.WithDescription("New leases committed to the queue ledger."))
	m.held, e3 = meter.Int64ObservableGauge("muster.queue_held", metric.WithDescription("Queued runs by the first limit or gate holding them."))
	m.queueAge, e4 = meter.Float64ObservableGauge("muster.queue_age", metric.WithUnit("s"), metric.WithDescription("Age of the oldest waiting run."))
	if err := errors.Join(e1, e2, e3, e4); err != nil {
		return err
	}
	_, err := meter.RegisterCallback(m.collectQueues, m.held, m.queueAge)
	return err
}

func queueAttrs(k types.NamespacedName) metric.MeasurementOption {
	return metric.WithAttributes(attribute.String("namespace", k.Namespace), attribute.String("queue", k.Name))
}

func (m *metrics) evaluated(ctx context.Context, k types.NamespacedName) {
	m.evaluations.Add(ctx, 1, queueAttrs(k))
}
func (m *metrics) admitted(ctx context.Context, k types.NamespacedName, n int) {
	if n > 0 {
		m.admissions.Add(ctx, int64(n), queueAttrs(k))
	}
}

func (m *metrics) observeQueue(key types.NamespacedName, st api.QueueStatus, entries []api.QueueEntry) {
	s := queueSample{counts: map[holdLabel]int64{}}
	for _, e := range entries {
		h, ok := st.Holds[e.UID]
		if !ok {
			continue
		}
		s.counts[holdLabel{h.Limit, h.Gate}]++
		if s.oldest.IsZero() || e.Since.Time.Before(s.oldest) {
			s.oldest = e.Since.Time
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.queues[key] = s
}

func (m *metrics) forgetQueue(key types.NamespacedName) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.queues, key)
}

func (m *metrics) collectQueues(_ context.Context, o metric.Observer) error {
	now := m.clock.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, s := range m.queues {
		for l, n := range s.counts {
			o.ObserveInt64(m.held, n, queueAttrs(k), metric.WithAttributes(attribute.String("limit", l.limit), attribute.String("gate", l.gate)))
		}
		var age float64
		if !s.oldest.IsZero() {
			age = max(0, now.Sub(s.oldest).Seconds())
		}
		o.ObserveFloat64(m.queueAge, age, queueAttrs(k))
	}
	return nil
}
