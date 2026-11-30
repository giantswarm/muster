package runs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/muster/v5/internal/durable/call"
	"github.com/giantswarm/muster/v5/internal/durable/engine"
	"github.com/giantswarm/muster/v5/internal/durable/triggers"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

type sourceSchedule struct {
	query   string
	next    time.Time
	reading triggers.Reading
	healthy bool
	// refused is the source's refusal, kept until it is read again.
	refused *triggers.SourceRefusedError
}

// refreshSources consumes one snapshot of the active state's dependencies.
// Shared reads get their wake from the observation. Only private task follows
// keep a per-run poll schedule.
func (c *Controller) refreshSources(ctx context.Context, run *v1.ProcedureRun, m *runMemory, rev *engine.Revision) (bool, Requeue, error) {
	current := engineRun(run)
	actions, err := engine.Sources(rev, current)
	if err != nil {
		return c.checkpoint(ctx, run, m, engine.ExpressionBug(rev, current, err, c.now()))
	}
	if st, changed := engine.ExpireSources(rev, current, actions, c.now()); changed {
		m.sources = nil
		return c.checkpoint(ctx, run, m, st)
	}
	if m.sources == nil {
		m.sources = map[string]sourceSchedule{}
	}
	m.sourceWake = time.Time{}
	deps, extra := engine.WaitDependencies(rev, current)
	waitSources := map[string]bool{}
	for _, name := range extra {
		waitSources[name] = true
	}
	for _, names := range deps {
		for _, name := range names {
			waitSources[name] = true
		}
	}
	var deadline time.Time
	if w := run.Status.Wait; w != nil {
		deadline = w.Deadline.Time
	}
	readings := map[string]sourceSchedule{}
	now := c.now()
	tasksFresh := false
	taskAnswers := map[string]time.Time{}
	dryRun := run.Status.Mode == v1.ProcedureModeDryRun
	var sourceRefused *triggers.SourceRefusedError
	notServed := ""
	for _, a := range actions {
		if notServed == "" && a.Tool != "" && !c.served(ctx, run.Namespace, a.Tool) {
			notServed = fmt.Sprintf("tool %s of source %s is not served in namespace %s; the run reads it again until it is",
				a.Tool, a.Step, run.Namespace)
		}
		var limit time.Time
		if waitSources[a.Step] {
			limit = deadline
		}
		q := m.sources[a.Step]
		if a.Shared() || q.query != a.QueryKey() || !now.Before(q.next) || (!limit.IsZero() && !now.Before(limit) && q.reading.At.Before(limit)) {
			if c.cfg.Fence.Check() != nil {
				return false, RequeueNone, nil
			}
			r, err := c.read(ctx, run.Namespace, a, limit, dryRun)
			if !a.Shared() && call.IsRefusal(err) {
				// The follow of the run's own task is refused, for example
				// as not visible to muster: recorded, as a call's refusal,
				// and not read again until its arguments change.
				c.failed(kindRun, keyOf(run), errRefused, err)
				current.Status = engine.RefuseRead(rev, current, a, err.Error(), now)
				delete(m.sources, a.Step)
				continue
			}
			lastAnswer := q.reading.LastAnswer
			if !a.Shared() {
				if err == nil {
					r.LastAnswer = r.At
				} else {
					r.LastAnswer = lastAnswer
				}
			}
			q = sourceSchedule{query: a.QueryKey(), reading: r, healthy: err == nil}
			var refused *triggers.SourceRefusedError
			if err == nil {
				a.Principal = r.Principal
				current.Status = engine.SourceReading(rev, current, a, r.Result, now)
			} else if errors.As(err, &refused) {
				q.refused = refused
				q.next = now.Add(DefaultPollInterval)
			} else if !a.Shared() {
				c.failed(kindRun, keyOf(run), errPoll, err)
			}
			if !a.Shared() {
				tasksFresh = true
				interval := r.Interval
				if cap := a.PollCap(); cap > 0 {
					interval = min(interval, cap)
				}
				q.next = now.Add(interval)
				m.sources[a.Step] = q
			}
		}
		if !a.Shared() {
			if q.healthy {
				taskAnswers[a.Step] = q.reading.At
			}
		}
		if sourceRefused == nil {
			sourceRefused = q.refused
		}
		readings[a.Step] = q
		if !q.next.IsZero() && (m.sourceWake.IsZero() || q.next.Before(m.sourceWake)) {
			m.sourceWake = q.next
		}
	}
	// Only this path sets SourceNotServed, so it always knows whether the
	// condition still holds.
	if notServed != "" {
		setCondition(&current.Status.Conditions, ConditionSourceNotServed, metav1.ConditionTrue, ReasonToolNotServed, notServed, run.Generation, now)
	} else {
		meta.RemoveStatusCondition(&current.Status.Conditions, ConditionSourceNotServed)
	}
	// One writer per reconcile: an inline wait's observe sets SourceRefused
	// from its own read and these sources together; otherwise this does.
	m.sourceRefused = sourceRefused
	if !engine.InlineWait(rev, current) && (sourceRefused != nil || len(actions) > 0) {
		sourceRefusedCondition(&current.Status, nil, sourceRefused, run.Generation, now)
	}
	healthy, failed := true, false
	for name := range waitSources {
		q, attempted := readings[name]
		// A refused follow is read no more: the wait counts it as failed, so
		// it is unobserved and stalls past its deadline, as a failing one.
		attempted = attempted || engine.FollowRefused(current, name)
		healthy = healthy && q.healthy
		failed = failed || (attempted && !q.healthy)
	}
	m.waitSourceFailed = failed
	m.waitSourcesHealthy = healthy
	m.waitReadings = readings
	if tasksFresh || len(waitSources) > 0 {
		current.Status = engine.Observed(rev, current, failed, tasksFresh, taskAnswers, now)
	}
	if w := current.Status.Wait; w != nil && len(waitSources) > 0 && !engine.InlineWait(rev, current) {
		setWaitReadings(w, deps, readings)
	}
	if healthy && current.Status.HistorySeq == run.Status.HistorySeq {
		current.Status = engine.SharedDeadline(rev, current, now)
	}
	// A wait with no active shared source (e.g. a child run) still has a deadline.
	if (len(waitSources) == 0 && !engine.InlineWait(rev, current) || !m.sourceWake.IsZero()) && deadline.After(now) && (m.sourceWake.IsZero() || deadline.Before(m.sourceWake)) {
		m.sourceWake = deadline
	}
	// A failed source may set no wake of its own (a refused follow is read
	// no more), so the wait is woken at its deadline and again once past the
	// grace, when it stalls.
	if failed && !deadline.IsZero() {
		at := deadline
		if !at.After(now) {
			at = deadline.Add(engine.DeadlineGrace)
		}
		if at.After(now) && (m.sourceWake.IsZero() || at.Before(m.sourceWake)) {
			m.sourceWake = at
		}
	}
	if !equality.Semantic.DeepEqual(current.Status, run.Status) {
		wrote, req, err := c.checkpoint(ctx, run, m, current.Status)
		if !wrote {
			m.sources = nil
		}
		return wrote, req, err
	}
	return false, RequeueNone, nil
}

// served reports whether a server of the namespace serves the tool now.
func (c *Controller) served(ctx context.Context, ns, ref string) bool {
	server, name := splitTool(ref)
	_, ok := c.cfg.Tools.Resolve(ctx, ns, server, name)
	return ok
}

func readingTime(at time.Time) *metav1.Time {
	if at.IsZero() {
		return nil
	}
	t := metav1.NewTime(at.UTC().Truncate(time.Second))
	return &t
}

func markFailure(w *v1.ProcedureRunWait, r triggers.Reading) {
	if at := readingTime(r.UnobservedSince); at != nil && (w.UnobservedSince == nil || at.Before(w.UnobservedSince)) {
		w.UnobservedSince = at
	}
}

func addInlineReadings(w *v1.ProcedureRunWait, r triggers.Reading, rev *engine.Revision, a engine.Action) {
	// Single-condition inline waits link to the shared freshness via Ref;
	// unchanged polls need only update the Observation.
	for _, name := range w.Unmet {
		if !a.ReadsInline(rev, name) {
			continue
		}
		if w.Readings == nil {
			w.Readings = map[string]map[string]v1.ProcedureWaitReading{}
		}
		if w.Readings[name] == nil {
			w.Readings[name] = map[string]v1.ProcedureWaitReading{}
		}
		w.Readings[name][r.Ref] = v1.ProcedureWaitReading{LastAnswerAt: readingTime(r.LastAnswer)}
	}
	for name := range w.Readings {
		if !slices.Contains(w.Unmet, name) {
			delete(w.Readings, name)
		}
	}
}

func setWaitReadings(w *v1.ProcedureRunWait, deps map[string][]string, readings map[string]sourceSchedule) {
	unmet := w.Unmet
	if len(unmet) == 0 {
		unmet = []string{w.On}
	}
	var ages map[string]map[string]v1.ProcedureWaitReading
	for _, condition := range unmet {
		for _, source := range deps[condition] {
			q := readings[source]
			if ages == nil {
				ages = map[string]map[string]v1.ProcedureWaitReading{}
			}
			if ages[condition] == nil {
				ages[condition] = map[string]v1.ProcedureWaitReading{}
			}
			at := q.reading.LastAnswer
			if q.healthy && at.IsZero() {
				at = q.reading.At
			}
			ages[condition][source] = v1.ProcedureWaitReading{LastAnswerAt: readingTime(at)}
		}
	}
	w.Readings = ages
	var oldest time.Time
	for _, names := range deps {
		for _, name := range names {
			r := readings[name].reading
			markFailure(w, r)
			if at := r.LastAnswer; !at.IsZero() && (oldest.IsZero() || at.Before(oldest)) {
				oldest = at
			}
		}
	}
	if len(deps) > 0 && w.Ref == "" {
		w.ObservedAt = readingTime(oldest)
	}
}

// sample fixes the deadline of a wait estimated from the durations of the
// same wait in earlier runs of the Procedure.
func (c *Controller) sample(ctx context.Context, run *v1.ProcedureRun, m *runMemory, rev *engine.Revision, a engine.Action) (bool, Requeue, error) {
	d, err := c.cfg.History.WaitDuration(ctx, run.Namespace, rev.ProcedureUID, a.State, a.Step, string(run.UID), a.SampleQuantile())
	if err != nil {
		c.failed(kindRun, keyOf(run), errHistory, fmt.Errorf("the earlier durations of wait %s can't be read: %w", a.Step, err))
		return false, RequeueBackoff, nil
	}
	return c.checkpoint(ctx, run, m, engine.SampledDeadline(rev, engineRun(run), a, d, c.now()))
}

// sourceRefusedCondition sets SourceRefused from the wait's own refused read,
// else from the state's refused sources, and removes it when neither is
// refused. It reports whether the conditions changed.
func sourceRefusedCondition(st *v1.ProcedureRunStatus, own, sources *triggers.SourceRefusedError, generation int64, now time.Time) bool {
	refused := own
	if refused == nil {
		refused = sources
	}
	if refused == nil {
		return meta.RemoveStatusCondition(&st.Conditions, ConditionSourceRefused)
	}
	return setCondition(&st.Conditions, ConditionSourceRefused, metav1.ConditionTrue, refused.Reason, refused.Error(), generation, now)
}
