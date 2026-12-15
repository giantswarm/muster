package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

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
	// lease is the token of this drive's lease, which each of its writes
	// presents: a drive whose lease was taken writes nothing more.
	lease string
	// good is the state as of the start of the step running now, nothing in
	// flight: what a failed run keeps, so a retry goes on from that step.
	good json.RawMessage

	// woke is set until the first step this replica runs of the run: it
	// started, or woke, and cancelWhen is checked then.
	woke bool
	// stop cancels the calls of the step running now, with the cause the
	// lease was lost for; nil when nothing runs.
	stop context.CancelCauseFunc

	mu              sync.Mutex
	cancelRequested bool
	leaseLost       error
	// leaseUntil is when the lease runs out unless it is renewed, as the
	// store last granted it.
	leaseUntil time.Time
}

var _ runHooks = (*checkpointer)(nil)

// errLeaseGone is the cause a drive's calls are cancelled with when it
// lost its run's lease: the replica that resumes the run calls what is
// still to be called, its cleanup steps included.
var errLeaseGone = errors.New("the replica lost the lease of the workflow run")

// checkpointer returns the checkpointer of a drive of run, which this
// replica claimed or created: it holds the lease run names.
func (d *driver) checkpointer(run *runstore.Run, workflow *api.Workflow, recorded map[string]interface{}) *checkpointer {
	c := &checkpointer{d: d, run: run, workflow: workflow, recorded: recorded, lease: run.LeaseOwner}
	if run.LeaseUntil != nil {
		c.leaseUntil = *run.LeaseUntil
	}
	return c
}

// beforeStep implements runHooks: a run stops before its next step once
// someone asked to cancel it, once another replica took its lease, or when
// its cancelWhen holds.
func (c *checkpointer) beforeStep(ctx context.Context, st *runState) *runEnd {
	c.mu.Lock()
	cancel, lost := c.cancelRequested, c.leaseLost != nil
	c.mu.Unlock()
	switch {
	case lost:
		return c.lostEnd()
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
	if c.lost() {
		return c.lostEnd()
	}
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
	cancel, err := c.d.cfg.store.Checkpoint(context.WithoutCancel(ctx), c.lease, c.run, rows, nil)
	switch {
	case errors.Is(err, runstore.ErrLeaseLost):
		c.markLost(errMoved)
		return c.lostEnd()
	case err != nil:
		err = c.d.storeFailure(ctx, c.run.Workflow, err)
		return &runEnd{err: err, failed: true, failure: err.Error()}
	}
	c.good = good
	c.renewed(until, cancel)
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

// renewed notes the lease the store granted until until, and whether
// someone asked to cancel the run.
func (c *checkpointer) renewed(until time.Time, cancelRequested bool) {
	c.mu.Lock()
	c.leaseUntil = until
	c.mu.Unlock()
	c.setCancel(cancelRequested)
}

// Why a drive lost its run's lease.
var (
	// errMoved: another claim of the run took it.
	errMoved = errors.New("moved to another replica while this one ran it")
	// errLeaseRanOut: the store did not answer while the lease ran out,
	// so another claim of the run may take it at any moment.
	errLeaseRanOut = errors.New("stopped on this replica: its lease ran out while the run store did not answer, and the replica that claims the run next resumes it")
)

// markLost notes that the drive lost the run's lease, for why, and
// cancels the calls of the step running now: once a lease is lost, another
// claim of the run may drive it, so this drive neither calls nor writes
// anything more.
func (c *checkpointer) markLost(why error) {
	c.mu.Lock()
	first := c.leaseLost == nil
	if first {
		c.leaseLost = why
	}
	c.mu.Unlock()
	if first {
		logging.Warn("WorkflowRuns", "Run %s of workflow %s %v", c.run.ID, c.run.Workflow, why)
		if c.stop != nil {
			c.stop(fmt.Errorf("%w: %w", errLeaseGone, why))
		}
	}
}

// lost reports whether the drive lost the run's lease.
func (c *checkpointer) lost() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.leaseLost != nil
}

func (c *checkpointer) lostError() error {
	c.mu.Lock()
	why := c.leaseLost
	c.mu.Unlock()
	if why == nil {
		why = errMoved
	}
	return fmt.Errorf("workflow run %s %v: follow it with core_workflow_run_get", c.run.ID, why)
}

// lostEnd is the end of a drive that lost its run's lease.
func (c *checkpointer) lostEnd() *runEnd {
	err := c.lostError()
	return &runEnd{err: err, failed: true, failure: err.Error()}
}

// renew renews the run's lease every third of its duration until the
// returned function is called, and notes a cancel request on c. It marks
// the lease lost when the store refuses to renew it, and when renewals
// failed until the next would come after the lease ran out: the drive
// stops before another replica may take the run.
func (d *driver) renew(ctx context.Context, c *checkpointer) (stop func()) {
	interval := d.cfg.lease / 3
	ticker := d.cfg.clock.NewTicker(interval)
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
				until := d.now().Add(d.cfg.lease)
				cancel, err := d.cfg.store.Renew(context.WithoutCancel(ctx), c.run.ID, c.lease, until)
				switch {
				case errors.Is(err, runstore.ErrLeaseLost):
					c.markLost(errMoved)
					return
				case err != nil:
					logging.Warn("WorkflowRuns", "Failed to renew the lease of run %s: %v", c.run.ID, err)
					if c.runsOutBefore(d.now().Add(interval)) {
						c.markLost(errLeaseRanOut)
						return
					}
				default:
					c.renewed(until, cancel)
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

// runsOutBefore reports whether the lease runs out before at.
func (c *checkpointer) runsOutBefore(at time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.leaseUntil.After(at)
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
