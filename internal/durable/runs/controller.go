package runs

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/muster/v5/internal/durable/history"
	"github.com/giantswarm/muster/v5/internal/durable/leader"
	"github.com/giantswarm/muster/v5/internal/durable/triggers"
	api "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// Finalizer keeps a deleted run until its last history rows are written.
const Finalizer = "muster.giantswarm.io/history"

// The kinds of work Config.Track is told about.
const (
	TrackRun       = "procedure-run"
	TrackProcedure = "procedure"
	TrackTrigger   = "trigger"
	TrackQueue     = "queue"
)

// logSubsystem names the controller in muster's logs.
const logSubsystem = "ProcedureRuns"

// The error backoff of the work queue, on the process's own clock.
const (
	backoffBase = 100 * time.Millisecond
	backoffMax  = 5 * time.Minute
)

// workers is how many objects Run reconciles at a time.
const workers = 2

// Config configures a Controller.
type Config struct {
	MinPollInterval, MaxPollInterval time.Duration
	// DryRunTrustedServers lists the MCPServer names whose readOnlyHint a dry
	// run trusts. Every other server's tools count as writes in a dry run.
	DryRunTrustedServers []string
	// Client reads and writes Procedures, ProcedureRuns and their status.
	Client ctrlclient.Client
	// Namespace is muster's own namespace, where runs act as muster when no
	// organization principal is configured for it. Other namespaces are
	// reconciled when they have a configured organization principal.
	Namespace string
	// History is where the runs' history rows are appended.
	History history.Store
	// Revisions keeps every accepted revision's spec.
	Revisions RevisionStore
	// Tools resolves and calls downstream tools.
	Tools Tools
	// Fence is checked before every effectful call and every write.
	Fence leader.Fence
	// Clock is muster's clock: what "now" is for runs, and what their polls
	// and deadlines wait on. The process's own clock when nil.
	Clock clock.WithTickerAndDelayedExecution
	// Meter receives the controller's metrics; none when nil.
	Meter metric.Meter
	// Track, when set, is told when a reconcile, a call or a poll begins
	// and, through the function it returns, when it ends.
	Track func(kind string) (done func())
	// BusyProbe, when set, registers a probe that reports whether work is
	// queued; Run registers one while it leads.
	BusyProbe func(name string, probe func() (bool, string)) (unregister func())
}

// Requeue says when ReconcileRun wants the run reconciled again, besides on
// its next event or its scheduled wake.
type Requeue int

const (
	// RequeueNone: on the next event or wake only.
	RequeueNone Requeue = iota
	// RequeueNow: at once; a write conflicted with a newer object.
	RequeueNow
	// RequeueBackoff: after the work queue's backoff, on the process's own
	// clock; something failed that may succeed later.
	RequeueBackoff
)

// itemKind is the kind of object a queue item names.
type itemKind int

const (
	kindRun itemKind = iota
	kindProcedure
	kindTrigger
	kindQueue
	kindGate
	kindObservation
)

func (k itemKind) String() string {
	if k == kindObservation {
		return "observation"
	}
	if k == kindQueue {
		return "queue"
	}
	if k == kindGate {
		return "gate"
	}
	if k == kindTrigger {
		return "trigger"
	}
	if k == kindProcedure {
		return "procedure"
	}
	return "run"
}

// item is what the work queue holds.
type item struct {
	kind itemKind
	key  types.NamespacedName
}

type queue = workqueue.TypedRateLimitingInterface[item]

type queueHolder struct{ q queue }

// runMemory is what the controller keeps of one run between reconciles. None
// of it is needed to decide what the run does; losing it costs a repeated
// append or an early poll.
type runMemory struct {
	uid types.UID
	// flushed is the last history row confirmed written.
	flushed int64
	// written is the history sequence of the last status this process wrote.
	written int64
	// timer wakes the run for its next poll.
	timer clock.Timer
	// pollID names the wait the poll schedule is for; nextAt is when it
	// polls next.
	pollID             string
	nextAt             time.Time
	lastPoll           time.Time
	waitSourcesHealthy bool
	waitSourceFailed   bool
	waitReadings       map[string]sourceSchedule
	sources            map[string]sourceSchedule
	sourceWake         time.Time
}

// Controller reconciles Procedures and ProcedureRuns.
type Controller struct {
	gateReads      gateObservations
	cfg            Config
	trustedServers map[string]bool
	metrics        *metrics
	revs           *revisionCache
	triggers       *triggers.Controller
	sources        *sourceReads
	triggerTimers  map[types.NamespacedName]clock.Timer
	queue          atomic.Pointer[queueHolder]
	// callPause overrides call.Caller's pause between retries; tests set it.
	callPause func(int) time.Duration

	mu           sync.Mutex
	triggersByNS map[string]*triggers.Controller
	reservations map[types.NamespacedName][]api.QueueReservation
	policies     map[types.NamespacedName]compiledQueue
	runs         map[types.NamespacedName]*runMemory
}

// New returns a Controller for cfg.
func New(cfg Config) (*Controller, error) {
	switch {
	case cfg.Client == nil:
		return nil, errors.New("the durable-run controller needs a Kubernetes client")
	case cfg.Namespace == "":
		return nil, errors.New("the durable-run controller needs muster's namespace")
	case cfg.History == nil:
		return nil, errors.New("the durable-run controller needs a history store")
	case cfg.Revisions == nil:
		return nil, errors.New("the durable-run controller needs a revision store")
	case cfg.Tools == nil:
		return nil, errors.New("the durable-run controller needs its tools")
	case cfg.Fence == nil:
		return nil, errors.New("the durable-run controller needs the leader's fence")
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.RealClock{}
	}
	if cfg.Meter == nil {
		cfg.Meter = noop.NewMeterProvider().Meter("")
	}
	if cfg.Track == nil {
		cfg.Track = func(string) func() { return func() {} }
	}
	if cfg.BusyProbe == nil {
		cfg.BusyProbe = func(string, func() (bool, string)) func() { return func() {} }
	}
	if cfg.MinPollInterval == 0 {
		cfg.MinPollInterval = MinPollInterval
	}
	if cfg.MaxPollInterval == 0 {
		cfg.MaxPollInterval = 10 * time.Minute
	}
	if cfg.MinPollInterval < time.Second || cfg.MaxPollInterval < cfg.MinPollInterval {
		return nil, errors.New("observations.interval requires 1s <= min <= max")
	}
	trusted := make(map[string]bool, len(cfg.DryRunTrustedServers))
	for _, s := range cfg.DryRunTrustedServers {
		if s != "" {
			trusted[s] = true
		}
	}
	c := &Controller{cfg: cfg, trustedServers: trusted, revs: newRevisionCache(), runs: map[types.NamespacedName]*runMemory{}}
	m, err := newMetrics(cfg.Meter, cfg.Clock)
	if err != nil {
		return nil, err
	}
	c.metrics = m
	c.sources, err = newSourceReads(c)
	if err != nil {
		return nil, err
	}
	c.triggers, err = triggers.New(cfg.Client, cfg.Namespace, cfg.Fence, cfg.Clock, c.sources, cfg.Meter)
	if err != nil {
		return nil, err
	}
	c.triggers.SetProcedureMode(c.procedureMode)
	c.triggerTimers = map[types.NamespacedName]clock.Timer{}
	c.queue.Store(&queueHolder{q: newQueue()})
	return c, nil
}

func (c *Controller) isTrustedServer(server string) bool {
	return server == "muster" || c.trustedServers[server]
}

func newQueue() queue {
	return workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.NewTypedItemExponentialFailureRateLimiter[item](backoffBase, backoffMax),
		workqueue.TypedRateLimitingQueueConfig[item]{},
	)
}

func (c *Controller) now() time.Time { return c.cfg.Clock.Now() }

// enqueue adds an item to the current work queue. It takes no lock of the
// controller's, so a clock may call it from a timer while holding its own.
func (c *Controller) enqueue(it item) {
	if h := c.queue.Load(); h != nil {
		h.q.Add(it)
	}
}

// memory returns what the controller keeps of the run, fresh when the run
// is new to it or was deleted and created again under the same name.
func (c *Controller) memory(key types.NamespacedName, uid types.UID) *runMemory {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.runs[key]
	if m == nil || m.uid != uid {
		if m != nil && m.timer != nil {
			m.timer.Stop()
		}
		m = &runMemory{uid: uid}
		c.runs[key] = m
	}
	return m
}

// forgetRun drops what the controller keeps of a run that is gone.
func (c *Controller) forgetRun(key types.NamespacedName) {
	c.mu.Lock()
	m := c.runs[key]
	delete(c.runs, key)
	c.mu.Unlock()
	if m != nil && m.timer != nil {
		m.timer.Stop()
	}
	c.sources.retain(item{kindRun, key}, nil)
	c.metrics.forgetRun(key)
}

// forgetAll drops everything kept in memory, as a restart would.
func (c *Controller) forgetAll() {
	c.mu.Lock()
	runs, timers := c.runs, c.triggerTimers
	c.runs, c.triggerTimers = map[types.NamespacedName]*runMemory{}, map[types.NamespacedName]clock.Timer{}
	c.reservations = nil
	c.policies = nil
	c.mu.Unlock()
	for _, m := range runs {
		if m.timer != nil {
			m.timer.Stop()
		}
	}
	for _, t := range timers {
		t.Stop()
	}
	c.sources.reset()
	c.revs.reset()
	c.gateReads.reset()
}

// wakeAt schedules the run's next reconcile at at, on the injected clock,
// replacing the run's earlier wake.
func (c *Controller) wakeAt(key types.NamespacedName, m *runMemory, at time.Time) {
	c.stopWake(m)
	if !m.sourceWake.IsZero() && m.sourceWake.Before(at) {
		at = m.sourceWake
	}
	m.timer = c.wake(item{kind: kindRun, key: key}, at)
}

// wake enqueues it at at, on the injected clock: at once when at has
// passed, else through the timer it returns.
func (c *Controller) wake(it item, at time.Time) clock.Timer {
	d := at.Sub(c.now())
	if d <= 0 {
		c.enqueue(it)
		return nil
	}
	return c.cfg.Clock.AfterFunc(d, func() { c.enqueue(it) })
}

// reconcilesNamespace reports whether the controller drives resources in ns:
// muster's own namespace always (acting as muster when no organization
// principal is configured for it), and any other namespace that has an
// organization principal configured.
func (c *Controller) reconcilesNamespace(ns string) bool {
	if ns == "" {
		return false
	}
	if ns == c.cfg.Namespace {
		return true
	}
	_, ok := c.cfg.Tools.Principal(ns)
	return ok
}

// triggerController returns the triggers.Controller scoped to ns, creating one
// on demand for organization namespaces without changing the triggers package.
func (c *Controller) triggerController(ns string) (*triggers.Controller, error) {
	if ns == c.cfg.Namespace {
		return c.triggers, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if tc := c.triggersByNS[ns]; tc != nil {
		return tc, nil
	}
	tc, err := triggers.New(c.cfg.Client, ns, c.cfg.Fence, c.cfg.Clock, c.sources, c.cfg.Meter)
	if err != nil {
		return nil, err
	}
	if c.triggersByNS == nil {
		c.triggersByNS = map[string]*triggers.Controller{}
	}
	c.triggersByNS[ns] = tc
	return tc, nil
}

// reconcileTrigger reconciles a Trigger and wakes it when its next poll or
// due time comes, replacing its earlier wake.
func (c *Controller) reconcileTrigger(ctx context.Context, it item) error {
	defer c.cfg.Track(TrackTrigger)()
	if !c.reconcilesNamespace(it.key.Namespace) {
		return nil
	}
	tc, err := c.triggerController(it.key.Namespace)
	if err != nil {
		return err
	}
	at, err := tc.ReconcileSource(ctx, it.key, c.sources.consumeWake(it))
	c.mu.Lock()
	defer c.mu.Unlock()
	if t := c.triggerTimers[it.key]; t != nil {
		t.Stop()
		delete(c.triggerTimers, it.key)
	}
	// A tool or event source owns its poll timer. Immediate wakes still drain
	// a cursor page or deliver a pending gap. Schedule triggers own their timer.
	if err == nil && !at.IsZero() && (!at.After(c.now()) || !c.sources.subscribed(it)) {
		if t := c.wake(it, at); t != nil {
			c.triggerTimers[it.key] = t
		}
	}
	return err
}

func (c *Controller) stopWake(m *runMemory) {
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
}
