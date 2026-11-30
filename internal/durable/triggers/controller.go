package triggers

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/metric"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/muster/v5/internal/durable/leader"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

const (
	observing    = "Observing"
	unobserved   = "Unobserved"
	gapCondition = "Gap"

	// ConditionSourceRefused is set on a Trigger whose source tool is not
	// read-only or is untrusted during a dry run.
	ConditionSourceRefused = "SourceRefused"
	// ReasonNotReadOnly says a source tool does not declare readOnlyHint: true.
	ReasonNotReadOnly = "NotReadOnly"
	// ReasonHintNotTrusted says a source tool's server is not trusted for dry runs.
	ReasonHintNotTrusted = "HintNotTrusted"
)

// SourceRefusedError reports that a source tool may not be polled because its
// readOnlyHint is false or its server is not trusted for dry runs.
type SourceRefusedError struct {
	Reason  string
	Tool    string
	Message string
}

func (e *SourceRefusedError) Error() string { return e.Message }

// Source identifies the observation in an organization's namespace. Event
// cursors are protocol parameters. A list tool's cursor is in its arguments.
type Source struct {
	Namespace, Tool, Server, Event, Cursor string
	Reader                                 string
	Arguments                              map[string]any
	MinInterval, MaxInterval               time.Duration
	// NotBefore schedules a fresh read at a wait's deadline.
	NotBefore time.Time
	// RequireTrusted requires the tool's server to be in the installation's
	// dry-run trusted server list before trusting readOnlyHint.
	RequireTrusted bool
}

// Bounds clamps the source's pacing to this reader's interval.
func (s Source) Bounds(delay time.Duration) time.Duration {
	if delay <= 0 {
		delay = time.Minute
	}
	if s.MaxInterval > 0 {
		delay = min(delay, s.MaxInterval)
	}
	return max(time.Second, s.MinInterval, delay)
}

// Reading is one source answer and the source's suggested delay.
type Reading struct {
	Principal                            string // subject that made the read, empty for muster
	Result                               map[string]any
	At                                   time.Time
	Interval                             time.Duration
	More                                 bool
	Ref                                  string
	Started, LastAnswer, UnobservedSince time.Time
}

// Sources reads as the namespace's organization principal. A read-only
// observation can be shared with any other reader of the same source.
// Notify delivers a gap call as that same principal with an idempotency key.
type Sources interface {
	Observe(context.Context, Source) (Reading, error)
	Release(namespace, name string)
	Notify(ctx context.Context, namespace, tool string, args map[string]any, key string) error
}

type Controller struct {
	client               client.Client
	namespace            string
	fence                leader.Fence
	clock                clock.PassiveClock
	sources              Sources
	procMode             func(ctx context.Context, namespace, name string) v1.ProcedureMode
	polls, gaps, started metric.Int64Counter
}

// SetProcedureMode overrides how the trigger controller resolves a target
// Procedure's effective mode (for example from its accepted current revision).
func (c *Controller) SetProcedureMode(fn func(ctx context.Context, namespace, name string) v1.ProcedureMode) {
	c.procMode = fn
}

func (c *Controller) procedureMode(ctx context.Context, ns, name string) v1.ProcedureMode {
	if c.procMode != nil {
		return c.procMode(ctx, ns, name)
	}
	var proc v1.Procedure
	if err := c.client.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &proc); err != nil {
		return ""
	}
	if proc.Status.CurrentRevision > 0 && proc.Status.CurrentRevision != proc.Generation {
		return ""
	}
	if proc.Spec.Mode == "" {
		return v1.ProcedureModeDryRun
	}
	return proc.Spec.Mode
}

func New(kube client.Client, namespace string, fence leader.Fence, clk clock.PassiveClock, sources Sources, meter metric.Meter) (*Controller, error) {
	c := &Controller{client: kube, namespace: namespace, fence: fence, clock: clk, sources: sources}
	var err error
	for _, m := range []struct {
		name   string
		target *metric.Int64Counter
	}{
		{"muster.trigger.polls", &c.polls}, {"muster.trigger.gaps", &c.gaps}, {"muster.trigger.runs_started", &c.started},
	} {
		*m.target, err = meter.Int64Counter(m.name)
		if err != nil {
			return nil, err
		}
	}
	return c, nil
}

// Reconcile returns the next wake on the injected clock. API or delivery
// failures are retried by the caller. Deleted triggers have no wake.
func (c *Controller) Reconcile(ctx context.Context, key client.ObjectKey) (time.Time, error) {
	return c.ReconcileSource(ctx, key, false)
}

// ReconcileSource also consumes an answer delivered early by a shared observation.
func (c *Controller) ReconcileSource(ctx context.Context, key client.ObjectKey, fresh bool) (time.Time, error) {
	if key.Namespace != c.namespace {
		return time.Time{}, nil
	}
	var t v1.Trigger
	if err := c.client.Get(ctx, key, &t); err != nil {
		if client.IgnoreNotFound(err) == nil {
			c.sources.Release(key.Namespace, key.Name)
		}
		return time.Time{}, client.IgnoreNotFound(err)
	}
	if !t.DeletionTimestamp.IsZero() {
		c.sources.Release(key.Namespace, key.Name)
		return time.Time{}, nil
	}
	now := c.clock.Now().UTC()
	if t.Generation != t.Status.ObservedGeneration {
		// Expressions and the cursor belong to this generation's source.
		t.Status = v1.TriggerStatus{ObservedGeneration: t.Generation, GapCount: t.Status.GapCount}
	}
	st := &t.Status
	if st.PendingGap == nil && st.NextPollAt != nil && st.NextPollAt.After(now) && (!fresh || t.Spec.Source.Schedule != nil) {
		return st.NextPollAt.Time, nil
	}
	d, err := compile(t.Spec)
	if err != nil {
		c.sources.Release(key.Namespace, key.Name)
		condition(st, unobserved, err.Error(), now)
		st.NextPollAt = stamp(now.Add(time.Minute))
		return c.checkpoint(ctx, &t)
	}
	if st.PendingGap != nil {
		return c.deliver(ctx, &t, d)
	}
	if d.schedule != nil {
		c.sources.Release(key.Namespace, key.Name)
		return c.scheduled(ctx, &t, d, now)
	}
	return c.poll(ctx, &t, d)
}

func stamp(at time.Time) *metav1.Time {
	t := metav1.NewTime(at.UTC())
	return &t
}

func condition(st *v1.TriggerStatus, kind, reason string, at time.Time) {
	if st.Condition == nil || st.Condition.Type != kind {
		if kind == unobserved && st.LastAnswerAt != nil {
			at = st.LastAnswerAt.Time
		}
		st.Condition = &v1.TriggerCondition{Type: kind, Since: *stamp(at)}
	}
	st.Condition.Reason = reason
}

func (c *Controller) checkpoint(ctx context.Context, t *v1.Trigger) (time.Time, error) {
	if err := c.fence.Check(); err != nil {
		return time.Time{}, err
	}
	if err := c.client.Status().Update(ctx, t); err != nil {
		return time.Time{}, err
	}
	if t.Status.PendingGap != nil {
		return c.clock.Now(), nil
	}
	if t.Status.NextPollAt == nil {
		return time.Time{}, nil
	}
	return t.Status.NextPollAt.Time, nil
}

func (c *Controller) scheduled(ctx context.Context, t *v1.Trigger, d *definition, now time.Time) (time.Time, error) {
	st := &t.Status
	base := now
	if st.NextPollAt != nil {
		base = st.NextPollAt.Time
		due := base.UTC().Format(time.RFC3339)
		s, err := d.subjectFor(t.Spec, map[string]any{"due": due})
		if err != nil {
			return time.Time{}, err
		}
		if err := c.startBatch(ctx, t.Namespace, t.Spec.Procedure, []subject{s}); err != nil {
			return time.Time{}, err
		}
		st.Seen = map[string]string{s.key: s.spec.Version}
		st.LastAnswerAt = stamp(now)
	}
	next := d.schedule.Next(base)
	if next.IsZero() {
		return time.Time{}, errors.New("the schedule has no next occurrence")
	}
	st.NextPollAt = stamp(next)
	condition(st, observing, "", now)
	return c.checkpoint(ctx, t)
}

func (c *Controller) poll(ctx context.Context, t *v1.Trigger, d *definition) (time.Time, error) {
	src := t.Spec.Source
	st := &t.Status
	s := Source{
		Reader: t.Name, Namespace: t.Namespace, Tool: src.Tool,
		MinInterval: d.min, MaxInterval: d.max,
		RequireTrusted: src.Tool != "" && c.procedureMode(ctx, t.Namespace, t.Spec.Procedure) != v1.ProcedureModeLive,
	}
	if src.Events != nil {
		s.Server, s.Event, s.Cursor = src.Events.Server, src.Events.Name, st.Cursor
	}
	args, err := d.args.Render(map[string]any{"cursor": st.Cursor})
	var r Reading
	if err == nil {
		s.Arguments, _ = args.(map[string]any)
		if err = c.fence.Check(); err != nil {
			return time.Time{}, err
		}
		c.polls.Add(ctx, 1)
		r, err = c.sources.Observe(ctx, s)
	}
	var b batch
	if err == nil {
		b, err = d.decode(t.Spec, r.Result)
	}
	delay := r.Interval
	if delay <= 0 {
		delay = time.Minute
		if st.LastAnswerAt != nil && st.NextPollAt != nil && st.Condition != nil && st.Condition.Type != unobserved {
			delay = st.NextPollAt.Sub(st.LastAnswerAt.Time)
		}
	}
	now := c.clock.Now().UTC()
	at := r.At
	if at.IsZero() {
		at = now
	}
	nextPoll := at.Add(s.Bounds(delay))
	// metav1.Time serializes whole seconds. Round up to keep the wake at
	// or after expiration, including on a second reader's cached answer.
	if nextPoll.Nanosecond() != 0 {
		nextPoll = nextPoll.Truncate(time.Second).Add(time.Second)
	}
	st.NextPollAt = stamp(nextPoll)
	if err != nil {
		var refused *SourceRefusedError
		if errors.As(err, &refused) {
			c.sources.Release(t.Namespace, t.Name)
			condition(st, ConditionSourceRefused, refused.Error(), now)
		} else {
			condition(st, unobserved, err.Error(), now)
		}
		return c.checkpoint(ctx, t)
	}
	if r.More && b.cursor != "" && st.Cursor != b.cursor {
		st.NextPollAt = stamp(now)
	}
	seen := make(map[string]string, len(b.subjects))
	if err := c.startBatch(ctx, t.Namespace, t.Spec.Procedure, b.subjects); err != nil {
		return time.Time{}, err
	}
	for _, s := range b.subjects {
		seen[s.key] = s.spec.Version
	}
	st.Seen = seen
	if r.At.IsZero() {
		r.At = now
	}
	st.LastAnswerAt = stamp(r.At)
	newGap := b.gap && !st.GapOpen
	if b.gap {
		condition(st, gapCondition, "source reported a truncated answer", now)
		if newGap {
			st.GapCount++
			if len(t.Spec.OnGap) > 0 {
				st.PendingGap = &v1.TriggerGapDelivery{Cursor: st.Cursor}
			}
		}
	} else {
		condition(st, observing, "", now)
	}
	st.Cursor, st.GapOpen = b.cursor, b.gap
	next, err := c.checkpoint(ctx, t)
	if newGap && err == nil {
		c.gaps.Add(ctx, 1)
	}
	return next, err
}

func (c *Controller) deliver(ctx context.Context, t *v1.Trigger, d *definition) (time.Time, error) {
	p := t.Status.PendingGap
	i := p.Step
	if i < 0 || i >= len(t.Spec.OnGap) {
		return time.Time{}, fmt.Errorf("invalid pending onGap step %d", i)
	}
	args, err := d.gapArgs[i].Render(map[string]any{"gap": map[string]any{"cursor": p.Cursor}})
	if err != nil {
		return time.Time{}, err
	}
	key := fmt.Sprintf("%s/gap/%d/%d", t.UID, t.Status.GapCount, i)
	if err := c.fence.Check(); err != nil {
		return time.Time{}, err
	}
	obj, _ := args.(map[string]any)
	if err := c.sources.Notify(ctx, t.Namespace, t.Spec.OnGap[i].Call, obj, key); err != nil {
		return time.Time{}, err
	}
	p.Step++
	if p.Step == len(t.Spec.OnGap) {
		t.Status.PendingGap = nil
	}
	return c.checkpoint(ctx, t)
}
