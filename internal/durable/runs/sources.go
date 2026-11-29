package runs

import (
	"context"
	"fmt"
	"time"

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
	healthy := true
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
			name, read, ok := c.cfg.Tools.Resolve(splitTool(a.Tool))
			if ok && read {
				if err := c.cfg.Fence.Check(); err != nil {
					return false, RequeueNone, nil
				}
				res, err := trackedTools{c}.CallTool(ctx, name, a.Args)
				schedule.next = now.Add(pollInterval(res))
				if err == nil && res != nil && !res.IsError {
					schedule.healthy = true
					current.Status = engine.SourceReading(rev, current, a, answerOf(res), now)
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
	if healthy {
		current.Status = engine.SharedDeadline(rev, current, c.now())
	}
	if current.Status.HistorySeq != run.Status.HistorySeq {
		wrote, req, err := c.checkpoint(ctx, run, m, current.Status)
		if !wrote {
			m.sources = nil
		}
		return wrote, req, err
	}
	return false, RequeueNone, nil
}
