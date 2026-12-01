package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
	"github.com/giantswarm/muster/v5/pkg/logging"

	"github.com/mark3labs/mcp-go/mcp"
)

// Defaults of the driver.
const (
	// defaultLease is how long a replica holds a run it drives without
	// renewing; it renews every third of it.
	defaultLease = 30 * time.Second
	// defaultPoll is how often a worker looks for due runs, give or take
	// a fifth.
	defaultPoll = time.Second
	// DefaultRetention is how long ended runs and their history are kept.
	DefaultRetention = 30 * 24 * time.Hour
	// defaultMaxResumes bounds the runs one replica resumes at once.
	defaultMaxResumes = 16
	// pruneInterval is how often a worker deletes the runs past retention.
	pruneInterval = time.Hour
	// countInterval is how often a worker counts the open runs.
	countInterval = time.Minute
)

// driverConfig configures a driver.
type driverConfig struct {
	store    runstore.Store
	executor *WorkflowExecutor
	// namespace is muster's namespace, where its Workflows and their runs
	// are.
	namespace string
	// owner names this replica as the holder of leases.
	owner     string
	clock     clock.Clock
	lease     time.Duration
	poll      time.Duration
	retention time.Duration
	metrics   *workflowMetrics
	// missingTools returns the tools of workflow the caller of ctx cannot
	// call; nil checks nothing.
	missingTools func(ctx context.Context, workflow *api.Workflow) []string
	// toolHints maps the tools the caller of ctx sees to whether a repeat of
	// a call is safe (toolHints when nil).
	toolHints func(ctx context.Context) map[string]bool
	// ready reports whether tools can be called yet: the aggregator serves
	// (when nil).
	ready func() bool
	// lookup returns the workflow a workflow step starts a child run of.
	lookup func(ctx context.Context, name string) (*api.Workflow, error)
}

// driver runs every Workflow run on the run store, the same way whoever
// started it: a workflow_<name> call starts a run and drives it inline
// (start); a worker drives the runs due on any replica (worker.go).
type driver struct {
	cfg driverConfig

	wake chan struct{}
	// wakes counts the wakes no claim followed yet.
	wakes   atomic.Int64
	stop    func()
	done    chan struct{}
	resumes sync.WaitGroup
	slots   chan struct{}
	// ends tells who awaits a run that a run ended on this replica.
	ends endSignal
}

// newDriver returns a driver for cfg, with the defaults for what it leaves
// unset.
func newDriver(cfg driverConfig) *driver {
	if cfg.owner == "" {
		cfg.owner = "muster-" + uuid.NewString()
	}
	if cfg.clock == nil {
		cfg.clock = clock.Process()
	}
	if cfg.lease <= 0 {
		cfg.lease = defaultLease
	}
	if cfg.poll <= 0 {
		cfg.poll = defaultPoll
	}
	if cfg.retention <= 0 {
		cfg.retention = DefaultRetention
	}
	if cfg.metrics == nil {
		cfg.metrics = newWorkflowMetrics()
	}
	if cfg.toolHints == nil {
		cfg.toolHints = toolHints
	}
	if cfg.ready == nil {
		cfg.ready = func() bool { return api.GetAggregator() != nil }
	}
	return &driver{cfg: cfg, wake: make(chan struct{}, 1), slots: make(chan struct{}, defaultMaxResumes)}
}

// now is the driver's current time, as the stores keep it.
func (d *driver) now() time.Time {
	return d.cfg.clock.Now().UTC().Truncate(time.Microsecond)
}

// errStore marks a run the run store could not keep.
var errStore = errors.New("the workflow run store failed")

// storeFailure is the error of a run whose store failed, counted.
func (d *driver) storeFailure(ctx context.Context, workflow string, err error) error {
	logging.Error("WorkflowRuns", err, "The run store failed for workflow %s", workflow)
	d.cfg.metrics.recordStoreError(ctx, workflow)
	return fmt.Errorf("%w: %v", errStore, err)
}

// start creates a run of workflow with args as the caller of ctx and drives
// it inline to its end or until it waits: the returned end is what the
// workflow_<name> call returns. The run is nil when the store could not
// create it.
func (d *driver) start(ctx context.Context, workflow *api.Workflow, args map[string]interface{}) (*runstore.Run, runEnd) {
	run, st, recorded, end := d.create(ctx, workflow, args)
	if st == nil {
		return run, end
	}
	return run, d.execute(ctx, run, workflow, st, recorded, false)
}

// create creates a run of workflow with args as the caller of ctx, holding
// its lease, and returns it with its state and recorded input to drive. A
// run whose arguments do not validate is created as failed: it is returned
// with its end and no state, as is a nil run the store could not create.
func (d *driver) create(ctx context.Context, workflow *api.Workflow, args map[string]interface{}) (*runstore.Run, *runState, map[string]interface{}, runEnd) {
	now := d.now()
	spec, err := json.Marshal(workflow)
	if err != nil {
		return nil, nil, nil, runEnd{err: fmt.Errorf("failed to keep the workflow's definition: %w", err), failed: true}
	}
	run := &runstore.Run{
		ID:        uuid.NewString(),
		Namespace: d.cfg.namespace,
		Workflow:  workflow.Name,
		Spec:      spec,
		ParentID:  runOf(ctx),
		Starter:   starterOf(ctx),
		CreatedAt: now,
		StartedAt: &now,
	}
	started := d.event(run, runstore.EventStarted, nil)

	if args == nil {
		args = map[string]interface{}{}
	}
	st, err := d.cfg.executor.begin(workflow, args)
	recorded, redacted := recordedInput(workflow, args)
	run.Input, run.Truncated = runstore.Cap(recorded)
	if err != nil {
		// Arguments that do not validate end the run before its first step.
		run.Status, run.EndedAt, run.Error = runstore.StatusFailed, &now, err.Error()
		end := runEnd{err: err, failed: true, failure: err.Error()}
		if createErr := d.cfg.store.Create(context.WithoutCancel(ctx), run, started, d.event(run, runstore.EventFailed, failureData(err.Error()))); createErr != nil {
			return nil, nil, nil, runEnd{err: d.storeFailure(ctx, workflow.Name, createErr), failed: true}
		}
		d.cfg.metrics.recordRun(ctx, workflow.Name, runstore.StatusFailed, 0)
		return run, nil, nil, end
	}
	st.RunID = run.ID
	st.Redacted = redacted
	st.InFlight = len(workflow.Steps) > 0
	if run.State, err = d.encodeState(st, recorded); err != nil {
		return nil, nil, nil, runEnd{err: err, failed: true}
	}
	leaseUntil := now.Add(d.cfg.lease)
	run.Status, run.LeaseOwner, run.LeaseUntil = runstore.StatusRunning, d.cfg.owner, &leaseUntil
	if err := d.cfg.store.Create(context.WithoutCancel(ctx), run, started); err != nil {
		return nil, nil, nil, runEnd{err: d.storeFailure(ctx, workflow.Name, err), failed: true}
	}
	return run, st, recorded, runEnd{}
}

// execute drives run from st to its end or until a step makes it wait,
// holding its lease, and keeps how it ended or what it waits for. A run
// that woke (not one just started) first reads the signals sent to it.
func (d *driver) execute(ctx context.Context, run *runstore.Run, workflow *api.Workflow, st *runState, recorded map[string]interface{}, woke bool) runEnd {
	c := &checkpointer{d: d, run: run, workflow: workflow, recorded: recorded, cancelRequested: run.CancelRequested, woke: true}
	c.good, _ = d.encodeState(st.settled(), recorded)
	stopRenewing := d.renew(ctx, c)
	var end runEnd
	if err := d.readSignalsOnWake(ctx, run.ID, st, woke); err != nil {
		end = runEnd{err: err, failed: true, failure: err.Error()}
	} else {
		end = d.cfg.executor.run(ctx, workflow, st, c)
	}
	if end.cancelled && !c.lost() {
		end = d.cancelled(ctx, c, st, end)
	}
	stopRenewing()
	if end.suspended != nil {
		return d.suspend(ctx, c, st, end)
	}
	return d.finish(ctx, c, st, end)
}

// readSignalsOnWake reads the signals of a run that woke.
func (d *driver) readSignalsOnWake(ctx context.Context, id string, st *runState, woke bool) error {
	if !woke {
		return nil
	}
	return d.readSignals(ctx, id, st)
}

// finish keeps how the run ended: its status, result or error, the rows of
// the steps that ran since the last checkpoint and its event. The run gives
// up its lease. A run whose lease another replica took is left to it.
func (d *driver) finish(ctx context.Context, c *checkpointer, st *runState, end runEnd) runEnd {
	run := c.run
	if c.lost() {
		return end
	}
	now := d.now()
	status, eventType, data := runstore.StatusCompleted, runstore.EventCompleted, json.RawMessage(nil)
	run.State, run.Error, run.Result = nil, "", nil
	switch {
	case end.cancelled:
		status, eventType = runstore.StatusCancelled, runstore.EventCancelled
		run.Error = end.failure
	case end.failed:
		status, eventType, data = runstore.StatusFailed, runstore.EventFailed, failureData(end.failure)
		run.Error = end.failure
	default:
		var truncated bool
		run.Result, truncated = runstore.Cap(resultValue(end.result))
		run.Truncated = run.Truncated || truncated
	}
	rows := c.rows(st, end.records, st.attempt())
	if status == runstore.StatusFailed {
		// A retry goes on from the step that failed, with what the steps
		// before it produced, numbering its step rows on.
		run.State = c.goodState(st.StepSeq)
	}
	run.Status, run.EndedAt, run.LeaseOwner, run.LeaseUntil = status, &now, "", nil
	// A caller that went away does not keep the run from being kept.
	if _, err := d.cfg.store.Checkpoint(context.WithoutCancel(ctx), d.cfg.owner, run, rows, []runstore.Event{d.event(run, eventType, data)}); err != nil {
		if !errors.Is(err, runstore.ErrLeaseLost) {
			err = d.storeFailure(ctx, run.Workflow, err)
		}
		logging.Error("WorkflowRuns", err, "Failed to keep the end of run %s of workflow %s", run.ID, run.Workflow)
	}
	var took time.Duration
	if run.StartedAt != nil {
		took = now.Sub(*run.StartedAt)
	}
	d.cfg.metrics.recordRun(ctx, run.Workflow, status, took)
	d.ends.broadcast()
	if run.ParentID != "" {
		// A parent waiting for this child goes on.
		d.wakeRun(ctx, run.ParentID)
	}
	return end
}

// event is an event of run.
func (d *driver) event(run *runstore.Run, t runstore.EventType, data json.RawMessage) runstore.Event {
	return runstore.Event{RunID: run.ID, Namespace: run.Namespace, Workflow: run.Workflow, Type: t, At: d.now(), Data: data}
}

// failureData is the data of a failed run's event.
func failureData(failure string) json.RawMessage {
	data, _ := runstore.Cap(map[string]string{api.FieldError: failure})
	return data
}

// encodeState returns st as the run keeps it: with the recorded input,
// which holds no value passed to a sensitive argument.
func (d *driver) encodeState(st *runState, recorded map[string]interface{}) (json.RawMessage, error) {
	kept := *st
	kept.Input = recorded
	return kept.encode()
}

// settled is a copy of st as it is between steps: nothing in flight, and a
// wait, repeat or workflow step not begun.
func (st *runState) settled() *runState {
	c := *st
	c.InFlight, c.Progress, c.Waiting = false, nil, nil
	return &c
}

// resultValue is a tool result as a run keeps it: each text content parsed
// as JSON (the text itself when it is not), one value for one content.
func resultValue(result *mcp.CallToolResult) interface{} {
	if result == nil || len(result.Content) == 0 {
		return nil
	}
	values := make([]interface{}, 0, len(result.Content))
	for _, content := range result.Content {
		text, ok := content.(mcp.TextContent)
		if !ok {
			values = append(values, content)
			continue
		}
		var parsed interface{}
		if err := json.Unmarshal([]byte(text.Text), &parsed); err != nil {
			parsed = text.Text
		}
		values = append(values, parsed)
	}
	if len(values) == 1 {
		return values[0]
	}
	return values
}
