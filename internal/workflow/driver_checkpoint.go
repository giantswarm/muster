package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sync"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// checkpointer keeps the progress of a run the driver drives: it is the
// run's runHooks. After every top-level step it commits the step's rows and
// the run's state, with the next step marked in flight, before that step
// starts.
type checkpointer struct {
	d        *driver
	run      *runstore.Run
	workflow *api.Workflow
	recorded map[string]interface{}
	// good is the state as of the start of the step running now, nothing in
	// flight: what a failed run keeps, so a retry goes on from that step.
	good json.RawMessage

	// woke is set until the first step this replica runs of the run: it
	// started, or woke, and cancelWhen is checked then.
	woke bool

	mu              sync.Mutex
	cancelRequested bool
	leaseLost       bool
}

var _ runHooks = (*checkpointer)(nil)

// beforeStep implements runHooks: a run stops before its next step once
// someone asked to cancel it, once another replica took its lease, or when
// its cancelWhen holds.
func (c *checkpointer) beforeStep(ctx context.Context, st *runState) *runEnd {
	c.mu.Lock()
	cancel, lost := c.cancelRequested, c.leaseLost
	c.mu.Unlock()
	switch {
	case lost:
		return &runEnd{err: c.lostError(), failed: true, failure: c.lostError().Error()}
	case cancel:
		step := ""
		if st.Next < len(c.workflow.Steps) {
			step = c.workflow.Steps[st.Next].ID
		}
		failure := fmt.Sprintf("workflow run %s was cancelled before step %s", c.run.ID, step)
		return &runEnd{err: errors.New(failure), cancelled: true, failure: failure}
	}
	return c.checkCancelWhen(ctx, st)
}

// afterStep implements runHooks.
func (c *checkpointer) afterStep(ctx context.Context, st *runState, records []stepMetadata, attempt int) *runEnd {
	st.InFlight = st.Next < len(c.workflow.Steps)
	rows := c.rows(ctx, st, records, attempt)
	good, err := c.d.encodeState(st.settled(), c.recorded)
	if err == nil {
		c.run.State, err = c.d.encodeState(st, c.recorded)
	}
	if err != nil {
		return &runEnd{err: err, failed: true, failure: err.Error()}
	}
	until := c.d.now().Add(c.d.cfg.lease)
	c.run.LeaseUntil = &until
	c.run.Subscriptions = st.subscriptions()
	cancel, err := c.d.cfg.store.Checkpoint(context.WithoutCancel(ctx), c.d.cfg.owner, c.run, rows, nil)
	switch {
	case errors.Is(err, runstore.ErrLeaseLost):
		c.markLost()
		return &runEnd{err: c.lostError(), failed: true, failure: c.lostError().Error()}
	case err != nil:
		err = c.d.storeFailure(ctx, c.run.Workflow, err)
		return &runEnd{err: err, failed: true, failure: err.Error()}
	}
	c.good = good
	c.setCancel(cancel)
	return nil
}

// rows are the step rows of records, numbered on from the run's last one;
// the writes a dry run held among them are counted.
func (c *checkpointer) rows(ctx context.Context, st *runState, records []stepMetadata, attempt int) []runstore.Step {
	rows := make([]runstore.Step, 0, len(records))
	held := 0
	for _, r := range records {
		st.StepSeq++
		key := r.ResultKey
		if key == "" {
			key = r.ID
		}
		row := runstore.Step{
			RunID:     c.run.ID,
			Seq:       st.StepSeq,
			StepID:    r.ID,
			Tool:      r.Tool,
			Status:    r.Status,
			Attempt:   attempt,
			StartedAt: r.StartedAt,
			EndedAt:   r.EndedAt,
			Error:     r.Error,
			StoredAs:  key,
		}
		var inputCut, resultCut bool
		if r.Input != nil {
			row.Input, inputCut = runstore.Cap(redactedArgs(r.Tool, r.Input))
		}
		if r.Status != statusSkipped {
			result := r.result
			if result == nil {
				result = st.Results[key]
			}
			row.Result, resultCut = runstore.Cap(result)
		}
		if r.Held != nil {
			row.Held, _ = runstore.Cap(r.Held)
			held++
		}
		row.Truncated = inputCut || resultCut
		c.run.Truncated = c.run.Truncated || row.Truncated
		rows = append(rows, row)
	}
	c.d.cfg.metrics.recordHeldWrites(ctx, c.run.Workflow, held)
	return rows
}

// goodState is the good state with the run's step rows numbered up to
// stepSeq.
func (c *checkpointer) goodState(stepSeq int) json.RawMessage {
	st, err := decodeRunState(c.good)
	if err != nil {
		return c.good
	}
	st.StepSeq = stepSeq
	raw, err := st.encode()
	if err != nil {
		return c.good
	}
	return raw
}

// setCancel notes that someone asked to cancel the run.
func (c *checkpointer) setCancel(requested bool) {
	if !requested {
		return
	}
	c.mu.Lock()
	c.cancelRequested = true
	c.mu.Unlock()
}

// markLost notes that another replica took the run's lease.
func (c *checkpointer) markLost() {
	c.mu.Lock()
	c.leaseLost = true
	c.mu.Unlock()
}

// lost reports whether another replica took the run's lease.
func (c *checkpointer) lost() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.leaseLost
}

func (c *checkpointer) lostError() error {
	return fmt.Errorf("workflow run %s moved to another replica while this one ran it: follow it with core_workflow_run_get", c.run.ID)
}

// renew renews the run's lease every third of its duration until the
// returned function is called, and notes a cancel request or the lease's
// loss on c.
func (d *driver) renew(ctx context.Context, c *checkpointer) (stop func()) {
	ticker := d.cfg.clock.NewTicker(d.cfg.lease / 3)
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			case <-ticker.C():
				cancel, err := d.cfg.store.Renew(context.WithoutCancel(ctx), c.run.ID, d.cfg.owner, d.now().Add(d.cfg.lease))
				switch {
				case errors.Is(err, runstore.ErrLeaseLost):
					c.markLost()
					return
				case err != nil:
					logging.Warn("WorkflowRuns", "Failed to renew the lease of run %s: %v", c.run.ID, err)
				default:
					c.setCancel(cancel)
				}
			}
		}
	}()
	return func() {
		close(done)
		ticker.Stop()
		wg.Wait()
	}
}

// redactedArgs returns a step's arguments as a run keeps them: the
// arguments its tool marks sensitive replaced by api.RedactedValue.
func redactedArgs(tool string, args map[string]interface{}) map[string]interface{} {
	sensitive := api.SensitiveToolArgs(tool)
	if len(sensitive) == 0 {
		return args
	}
	kept := maps.Clone(args)
	for _, name := range sensitive {
		if _, ok := kept[name]; ok {
			kept[name] = api.RedactedValue
		}
	}
	return kept
}

// starterOf is who the caller of ctx is, as a run started by the call keeps
// it.
func starterOf(ctx context.Context) runstore.Starter {
	if p, ok := api.OrganizationPrincipalFromContext(ctx); ok {
		return runstore.Starter{Kind: runstore.StarterPrincipal, Subject: p.Subject(), Namespace: p.Namespace}
	}
	subject, session := api.GetSubjectFromContext(ctx), api.GetSessionIDFromContext(ctx)
	if identity := api.GetWorkflowRunIdentity(); identity != nil {
		subject, session = identity.CallerOf(ctx)
	}
	if subject == "" {
		return runstore.Starter{}
	}
	return runstore.Starter{Kind: runstore.StarterPerson, Subject: subject, SessionID: session}
}

// actAs returns ctx acting as the starter of a run, for a run this replica
// resumes: an organization principal as its namespace's principal, a person
// as their session. It fails when muster cannot act as them any more: it
// never acts as anyone else.
func actAs(ctx context.Context, s runstore.Starter) (context.Context, error) {
	switch s.Kind {
	case runstore.StarterPrincipal:
		principals := api.GetOrganizationPrincipals()
		if principals == nil {
			return nil, fmt.Errorf("the run was started by %s, and this muster has no organization principals", s.Subject)
		}
		asPrincipal, err := principals.ActAs(ctx, s.Namespace)
		if err != nil {
			return nil, fmt.Errorf("cannot act as %s, who started the run: %w", s.Subject, err)
		}
		return asPrincipal, nil
	case runstore.StarterPerson:
		identity := api.GetWorkflowRunIdentity()
		if identity == nil {
			return api.WithSessionID(api.WithSubject(ctx, s.Subject), s.SessionID), nil
		}
		asPerson, err := identity.ContextFor(ctx, s.Subject, s.SessionID)
		if err != nil {
			return nil, fmt.Errorf("cannot act as %s, who started the run: %w", s.Subject, err)
		}
		return asPerson, nil
	default:
		return ctx, nil
	}
}
