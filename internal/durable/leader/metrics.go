package leader

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Instrument exports the elector's metrics on meter:
//
//   - muster_procedure_controller_leader{lease}: 1 while this replica leads
//     and its fence is open, else 0. A replica that follows reports 0, so an
//     alert can tell "no replica leads" from "no replica reports".
//   - muster_procedure_controller_leader_decisions_total{lease,decision}:
//     the decisions this replica took (acquired, lost, released, fenced).
//
// It must be called before Run.
func (e *Elector) Instrument(meter metric.Meter) error {
	lease := attribute.String("lease", e.cfg.Name)
	decisions, err := meter.Int64Counter("muster.procedure_controller_leader_decisions",
		metric.WithDescription("Leadership decisions of this replica for the durable-run controller's Lease: acquired, lost, released, fenced."),
		metric.WithUnit("{decision}"),
	)
	if err != nil {
		return fmt.Errorf("failed to create the leader decisions counter: %w", err)
	}
	gauge, err := meter.Int64ObservableGauge("muster.procedure_controller_leader",
		metric.WithDescription("1 while this replica leads the durable-run controller and can prove it, else 0."),
	)
	if err != nil {
		return fmt.Errorf("failed to create the leader gauge: %w", err)
	}
	if _, err := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		var v int64
		if e.fence.open() {
			v = 1
		}
		o.ObserveInt64(gauge, v, metric.WithAttributes(lease))
		return nil
	}, gauge); err != nil {
		return fmt.Errorf("failed to register the leader gauge: %w", err)
	}
	next := e.cfg.OnDecision
	e.cfg.OnDecision = func(d Decision, detail string) {
		decisions.Add(context.Background(), 1, metric.WithAttributes(lease, attribute.String("decision", string(d))))
		if next != nil {
			next(d, detail)
		}
	}
	return nil
}
