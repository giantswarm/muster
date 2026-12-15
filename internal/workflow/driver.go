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
	// namespaces returns the namespaces whose runs the caller of ctx sees;
	// muster's when nil.
	namespaces func(ctx context.Context) []string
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
	// lookup returns the workflow of a namespace a workflow step starts a
	// child run of.
	lookup func(ctx context.Context, namespace, name string) (*api.Workflow, error)
	// workflows lists the Workflows whose subscriptions subscribe, and
	// says why it could not list those of the namespaces it names; nil,
	// none.
	workflows func(ctx context.Context) ([]api.Workflow, map[string]error)
	// storeClock makes the driver time its runs by the store's clock
	// (runstore.Store.Now), which every replica shares, rather than by its
	// own: set when the clock is the system's.
	storeClock bool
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
	// subs are the Workflows' subscriptions this replica polls.
	subs *subscriptions

	// leases counts the leases this replica took: each claim or creation
	// of a run gets a token of its own (newLease).
	leases atomic.Uint64
	// driving are the runs this replica drives now: it never claims them
	// again, whatever their lease says.
	drivingMu sync.Mutex
	driving   map[string]struct{}
	// offset is how far the store's clock is ahead of the driver's
	// (storeClock), in nanoseconds.
	offset atomic.Int64
}

// newDriver returns a driver for cfg, with the defaults for what it leaves
// unset.
func newDriver(cfg driverConfig) *driver {
	if cfg.owner == "" {
		cfg.owner = "muster-" + uuid.NewString()
	}
	if cfg.clock == nil {
		cfg.clock = clock.Process()
		cfg.storeClock = !clock.Controlled()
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
	d := &driver{cfg: cfg, wake: make(chan struct{}, 1), slots: make(chan struct{}, defaultMaxResumes), driving: map[string]struct{}{}}
	d.subs = newSubscriptions(d)
	return d
}

// now is the driver's current time, as the stores keep it: the store's
// clock when the driver follows it (syncClock).
func (d *driver) now() time.Time {
	return d.cfg.clock.Now().Add(time.Duration(d.offset.Load())).UTC().Truncate(time.Microsecond)
}

// syncClock measures how far the store's clock is from the driver's, when
// the driver follows the store's clock: the store's time is taken to be
// halfway through the call that read it. A store that does not answer
// leaves the last measure.
func (d *driver) syncClock(ctx context.Context) {
	if !d.cfg.storeClock {
		return
	}
	sent := d.cfg.clock.Now()
	storeNow, err := d.cfg.store.Now(ctx)
	if err != nil {
		logging.Warn("WorkflowRuns", "Failed to read the run store's clock: %v", err)
		return
	}
	received := d.cfg.clock.Now()
	local := sent.Add(received.Sub(sent) / 2)
	d.offset.Store(int64(storeNow.Sub(local)))
}

// newLease is a new lease token of this replica: the lease of one claim or
// creation of a run, which every write of that drive presents.
func (d *driver) newLease() string {
	return fmt.Sprintf("%s/%d", d.cfg.owner, d.leases.Add(1))
}

// drive notes that this replica drives run id until release is called:
// its worker does not claim the run meanwhile.
func (d *driver) drive(id string) (release func()) {
	d.drivingMu.Lock()
	d.driving[id] = struct{}{}
	d.drivingMu.Unlock()
	return func() {
		d.drivingMu.Lock()
		delete(d.driving, id)
		d.drivingMu.Unlock()
	}
}

// driven are the runs this replica drives now.
func (d *driver) driven() []string {
	d.drivingMu.Lock()
	defer d.drivingMu.Unlock()
	ids := make([]string, 0, len(d.driving))
	for id := range d.driving {
		ids = append(ids, id)
	}
	return ids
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
	defer d.drive(run.ID)()
	return run, d.execute(ctx, run, workflow, st, recorded, false)
}

// execute drives run from st to its end or until a step makes it wait,
// holding its lease, and keeps how it ended or what it waits for. A run
// that woke (not one just started) first reads the signals sent to it. A
// lease lost while a step runs cancels the step's calls.
func (d *driver) execute(ctx context.Context, run *runstore.Run, workflow *api.Workflow, st *runState, recorded map[string]interface{}, woke bool) runEnd {
	c := d.checkpointer(run, workflow, recorded)
	c.cancelRequested, c.woke = run.CancelRequested, true
	c.good, _ = d.encodeState(st.settled(), recorded)
	runCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	c.stop = stop
	stopRenewing := d.renew(ctx, c)
	var end runEnd
	if err := d.readSignalsOnWake(runCtx, run.ID, st, woke); err != nil {
		end = runEnd{err: err, failed: true, failure: err.Error()}
	} else {
		end = d.cfg.executor.run(runCtx, workflow, st, c)
	}
	if end.cancelled && !c.lost() {
		end = d.cancelled(runCtx, c, st, end)
	}
	stopRenewing()
	if c.lost() {
		// The step's end, or the run's, is the resuming replica's to keep.
		return runEnd{err: c.lostError(), failed: true, failure: c.lostError().Error()}
	}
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
	rows := c.rows(ctx, st, end.records, st.attempt())
	if status == runstore.StatusFailed {
		// A retry goes on from the step that failed, with what the steps
		// before it produced, numbering its step rows on.
		run.State = c.goodState(st.StepSeq)
	}
	run.Status, run.EndedAt, run.LeaseOwner, run.LeaseUntil = status, &now, "", nil
	// A caller that went away does not keep the run from being kept. The
	// same write makes a parent waiting for this child due.
	if _, err := d.cfg.store.Checkpoint(context.WithoutCancel(ctx), c.lease, run, rows, []runstore.Event{d.event(run, eventType, data)}); err != nil {
		if !errors.Is(err, runstore.ErrLeaseLost) {
			err = d.storeFailure(ctx, run.Workflow, err)
		}
		// The run keeps its lease until it expires; this replica's worker,
		// or another's, then claims it and goes on from its last checkpoint.
		logging.Error("WorkflowRuns", err, "Failed to keep the end of run %s of workflow %s", run.ID, run.Workflow)
		return end
	}
	var took time.Duration
	if run.StartedAt != nil {
		took = now.Sub(*run.StartedAt)
	}
	d.cfg.metrics.recordRun(ctx, run, status, took)
	d.ends.broadcast()
	if run.ParentID != "" {
		// The parent the end made due is claimed without waiting for a poll.
		d.wakeWorker()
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
