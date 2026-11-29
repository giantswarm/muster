package runs

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"

	"github.com/giantswarm/muster/v5/internal/durable/engine"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

type sourceSchedule struct {
	query      string
	next, last time.Time
	healthy    bool
}

// refreshSources polls due sources before choosing the run's next effect.
// Timers are disposable. The readings used to choose calls survive restart.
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
	healthy, polled := true, false
	var deadline time.Time
	if run.Status.Wait != nil {
		deadline = run.Status.Wait.Deadline.Time
	}
	for _, a := range actions {
		query := a.QueryKey()
		schedule := m.sources[a.Step]
		now := c.now()
		dueForDeadline := !deadline.IsZero() && !now.Before(deadline) && schedule.last.Before(deadline)
		if schedule.query != query || !now.Before(schedule.next) || dueForDeadline {
			schedule = sourceSchedule{query: query, last: now, next: now.Add(DefaultPollInterval)}
			_, read, ok := c.cfg.Tools.Resolve(splitTool(a.Tool))
			if ok && read {
				if err := c.cfg.Fence.Check(); err != nil {
					return false, RequeueNone, nil
				}
				r, err := c.read(ctx, run.Namespace, a, deadline)
				polled = true
				interval := r.Interval
				if limit := a.PollCap(); limit > 0 {
					interval = min(interval, limit)
				}
				// A shared answer goes stale an interval after it was read.
				if schedule.next = r.At.Add(interval); !schedule.next.After(now) {
					schedule.next = now.Add(interval)
				}
				if err == nil {
					schedule.healthy = true
					current.Status = engine.SourceReading(rev, current, a, r.Result, now)
				}
			}
			if !schedule.healthy {
				c.failed(kindRun, keyOf(run), errPoll, fmt.Errorf("no successful read-only observation from %s", a.Tool))
			}
			m.sources[a.Step] = schedule
		}
		healthy = healthy && schedule.healthy
		if m.sourceWake.IsZero() || schedule.next.Before(m.sourceWake) {
			m.sourceWake = schedule.next
		}
	}
	if deadline.After(c.now()) && (m.sourceWake.IsZero() || deadline.Before(m.sourceWake)) {
		m.sourceWake = deadline
	}
	if polled {
		// Only a fresh answer reports a silent heartbeat or an unobserved wait.
		current.Status = engine.Observed(rev, current, healthy, c.now())
	}
	if healthy {
		current.Status = engine.SharedDeadline(rev, current, c.now())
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
