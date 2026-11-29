package runs

import (
	"context"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

const observerLabel = "muster.giantswarm.io/shared-observation"

func sourceLabels(ns string, spec v1.ObservationSpec) metric.MeasurementOption {
	return metric.WithAttributes(attribute.String("namespace", ns), attribute.String("server", spec.Server), attribute.String("tool", spec.Tool), attribute.String("event", spec.Event))
}

func newSourceReads(c *Controller) (*sourceReads, error) {
	s := &sourceReads{c: c, previous: map[types.NamespacedName]v1.ObservationStatus{}, dirtyTriggers: map[item]bool{}, entries: map[types.NamespacedName]*observation{}, readers: map[item]map[types.NamespacedName]bool{}}
	var err error
	s.polls, err = c.cfg.Meter.Int64Counter("muster.observation.polls", metric.WithDescription("Upstream observation polls by source."))
	if err != nil {
		return nil, err
	}
	age, err := c.cfg.Meter.Float64ObservableGauge("muster.observation.freshness", metric.WithUnit("s"), metric.WithDescription("Age of the oldest last answer for active observations of a source."))
	if err != nil {
		return nil, err
	}
	missing, err := c.cfg.Meter.Int64ObservableGauge("muster.observation.unobserved", metric.WithDescription("Active observation keys whose latest poll failed."))
	if err != nil {
		return nil, err
	}
	_, err = c.cfg.Meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		type source struct{ ns, server, tool, event string }
		type sample struct {
			oldest time.Time
			failed int64
		}
		series := map[source]sample{}
		s.mu.Lock()
		for key, e := range s.entries {
			k := source{key.Namespace, e.spec.Server, e.spec.Tool, e.spec.Event}
			v := series[k]
			if e.err != nil {
				v.failed++
			}
			if at := e.status.LastAnswerAt; at != nil && (v.oldest.IsZero() || at.Time.Before(v.oldest)) {
				v.oldest = at.Time
			}
			series[k] = v
		}
		s.mu.Unlock()
		for k, v := range series {
			attrs := sourceLabels(k.ns, v1.ObservationSpec{Server: k.server, Tool: k.tool, Event: k.event})
			o.ObserveInt64(missing, v.failed, attrs)
			if !v.oldest.IsZero() {
				o.ObserveFloat64(age, max(0, c.now().Sub(v.oldest).Seconds()), attrs)
			}
		}
		return nil
	}, age, missing)
	return s, err
}

// Publish metadata only. Run checkpoints already hold the values needed for
// replay. Losing a term's cache requires a new authorized read.
func (s *sourceReads) reconcile(ctx context.Context, key types.NamespacedName) error {
	defer s.c.cfg.Track("observation")()
	s.mu.Lock()
	var desired *v1.Observation
	if e := s.entries[key]; e != nil {
		desired = &v1.Observation{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, Labels: map[string]string{observerLabel: "true"}}, Spec: e.spec, Status: *e.status.DeepCopy()}
		desired.Status.Readers = len(e.readers)
		if !e.due.IsZero() && !s.c.now().Before(e.due) {
			for reader := range e.readers {
				if reader.key.Name != "" {
					s.wakeReader(reader)
				}
			}
		}
	}
	s.mu.Unlock()
	if err := s.c.cfg.Fence.Check(); err != nil {
		return err
	}
	var obj v1.Observation
	err := s.c.cfg.Client.Get(ctx, key, &obj)
	if apierrors.IsNotFound(err) {
		if desired == nil {
			return nil
		}
		if err = s.c.cfg.Fence.Check(); err != nil {
			return err
		}
		if err = s.c.cfg.Client.Create(ctx, desired); err != nil {
			return err
		}
		// The status subresource ignores a create's status.
		s.c.enqueue(item{kindObservation, key})
		return nil
	}
	if err != nil {
		return err
	}
	if obj.Labels[observerLabel] != "true" {
		return fmt.Errorf("observation %s is not controller-managed", key)
	}
	if err = s.c.cfg.Fence.Check(); err != nil {
		return err
	}
	if desired == nil {
		return client.IgnoreNotFound(s.c.cfg.Client.Delete(ctx, &obj, client.Preconditions{UID: &obj.UID, ResourceVersion: &obj.ResourceVersion}))
	}
	if !equality.Semantic.DeepEqual(obj.Spec, desired.Spec) {
		return fmt.Errorf("observation %s has a different source", key)
	}
	if equality.Semantic.DeepEqual(obj.Status, desired.Status) {
		return nil
	}
	obj.Status = desired.Status
	return s.c.cfg.Client.Status().Update(ctx, &obj)
}

// Reconcile orphaned resources too, e.g. a last reader deleted between terms,
// in muster's namespace and every organization namespace the controller
// drives. An Observation stays in its namespace: no other namespace's reader
// ever subscribes to it.
func (s *sourceReads) restore(ctx context.Context) error {
	var old v1.ObservationList
	if err := s.c.cfg.Client.List(ctx, &old, client.MatchingLabels{observerLabel: "true"}); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range old.Items {
		if !s.c.reconcilesNamespace(o.Namespace) {
			continue
		}
		s.previous[keyOf(&o)] = o.Status
		s.c.enqueue(item{kindObservation, keyOf(&o)})
	}
	return nil
}
