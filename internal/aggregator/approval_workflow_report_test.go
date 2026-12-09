package aggregator

import (
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

// fakeClock is a settable clock for the report cache.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (f *fakeClock) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.t
}

func (f *fakeClock) advance(d time.Duration) {
	f.mu.Lock()
	f.t = f.t.Add(d)
	f.mu.Unlock()
}

// countingLookup returns definitions whose description numbers the read
// that produced them, counting the reads per name.
type countingLookup struct {
	mu    sync.Mutex
	reads map[string]int
}

func (l *countingLookup) lookup(name string) (*api.Workflow, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.reads == nil {
		l.reads = map[string]int{}
	}
	l.reads[name]++
	return &api.Workflow{Name: name, Description: strconv.Itoa(l.reads[name])}, nil
}

func (l *countingLookup) count(name string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.reads[name]
}

func TestReportedWorkflows_ReusesAFreshDefinition(t *testing.T) {
	clk := &fakeClock{t: time.Unix(0, 0)}
	cache := &reportedWorkflows{now: clk.now}
	lookups := &countingLookup{}

	first, err := cache.get("triage", lookups.lookup)
	require.NoError(t, err)
	clk.advance(workflowReportTTL - time.Second)
	again, err := cache.get("triage", lookups.lookup)
	require.NoError(t, err)

	assert.Same(t, first, again)
	assert.Equal(t, 1, lookups.count("triage"))
}

// Concurrent listings that need a definition never read share one read.
func TestReportedWorkflows_ConcurrentFirstReadsShareOneRead(t *testing.T) {
	cache := &reportedWorkflows{now: (&fakeClock{t: time.Unix(0, 0)}).now}
	release := make(chan struct{})
	var reads atomic.Int32
	lookup := func(name string) (*api.Workflow, error) {
		reads.Add(1)
		<-release
		return &api.Workflow{Name: name}, nil
	}

	const callers = 8
	var started, finished sync.WaitGroup
	started.Add(callers)
	finished.Add(callers)
	for range callers {
		go func() {
			defer finished.Done()
			started.Done()
			workflow, err := cache.get("triage", lookup)
			assert.NoError(t, err)
			assert.Equal(t, "triage", workflow.Name)
		}()
	}
	started.Wait()
	// The callers that reach get before the read finishes join it; any
	// that arrive afterwards find the cached entry. Either way, one read.
	close(release)
	finished.Wait()

	assert.Equal(t, int32(1), reads.Load())
}

// A read in progress for one workflow does not hold up another's: the cache
// does not keep its lock while it reads.
func TestReportedWorkflows_ASlowReadDoesNotBlockOtherNames(t *testing.T) {
	cache := &reportedWorkflows{now: (&fakeClock{t: time.Unix(0, 0)}).now}
	release := make(chan struct{})
	slowStarted := make(chan struct{})
	lookup := func(name string) (*api.Workflow, error) {
		if name == "slow" {
			close(slowStarted)
			<-release
		}
		return &api.Workflow{Name: name}, nil
	}

	slowDone := make(chan struct{})
	go func() {
		defer close(slowDone)
		_, _ = cache.get("slow", lookup)
	}()
	<-slowStarted

	workflow, err := cache.get("fast", lookup)
	require.NoError(t, err)
	assert.Equal(t, "fast", workflow.Name)

	close(release)
	<-slowDone
}

// heldRefreshes collects the cache's background reads instead of starting
// them, so a test runs each when it chooses.
type heldRefreshes struct {
	mu   sync.Mutex
	runs []func()
}

func (h *heldRefreshes) spawn(run func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.runs = append(h.runs, run)
}

func (h *heldRefreshes) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.runs)
}

// runAll runs the held reads in order and forgets them.
func (h *heldRefreshes) runAll() {
	h.mu.Lock()
	runs := h.runs
	h.runs = nil
	h.mu.Unlock()
	for _, run := range runs {
		run()
	}
}

// A stale definition is answered from the cache at once while one read
// replaces it; the next caller gets the new definition.
func TestReportedWorkflows_AnswersAStaleDefinitionWhileItRefreshes(t *testing.T) {
	clk := &fakeClock{t: time.Unix(0, 0)}
	held := &heldRefreshes{}
	cache := &reportedWorkflows{now: clk.now, spawn: held.spawn}
	lookups := &countingLookup{}

	_, err := cache.get("triage", lookups.lookup)
	require.NoError(t, err)
	clk.advance(workflowReportTTL)

	stale, err := cache.get("triage", lookups.lookup)
	require.NoError(t, err)
	assert.Equal(t, "1", stale.Description, "a stale definition is answered without waiting")
	assert.Equal(t, 1, held.count(), "the stale entry starts one refresh")

	held.runAll()
	fresh, err := cache.get("triage", lookups.lookup)
	require.NoError(t, err)
	assert.Equal(t, "2", fresh.Description)
	assert.Equal(t, 2, lookups.count("triage"))
}

// However many callers find an entry stale, concurrently or one after
// another, one background read per name runs until it has stored its answer:
// callers that find it running neither read nor wait for it.
func TestReportedWorkflows_RunsOneRefreshPerName(t *testing.T) {
	clk := &fakeClock{t: time.Unix(0, 0)}
	held := &heldRefreshes{}
	cache := &reportedWorkflows{now: clk.now, spawn: held.spawn}
	lookups := &countingLookup{}

	for _, name := range []string{"triage", "deploy"} {
		_, err := cache.get(name, lookups.lookup)
		require.NoError(t, err)
	}
	clk.advance(workflowReportTTL)

	const callers = 50
	var finished sync.WaitGroup
	finished.Add(callers)
	for range callers {
		go func() {
			defer finished.Done()
			stale, err := cache.get("triage", lookups.lookup)
			assert.NoError(t, err)
			assert.Equal(t, "1", stale.Description)
		}()
	}
	finished.Wait()
	_, err := cache.get("deploy", lookups.lookup)
	require.NoError(t, err)

	assert.Equal(t, 2, held.count(), "one refresh each for triage and deploy")
	held.runAll()
	assert.Equal(t, 2, lookups.count("triage"))
	assert.Equal(t, 2, lookups.count("deploy"))
}

// A refresh that has stored its answer leaves a fresh entry: callers after
// it, including those that found the entry stale before it finished, start
// no further read within the TTL.
func TestReportedWorkflows_AFinishedRefreshStartsNoOther(t *testing.T) {
	clk := &fakeClock{t: time.Unix(0, 0)}
	held := &heldRefreshes{}
	cache := &reportedWorkflows{now: clk.now, spawn: held.spawn}
	lookups := &countingLookup{}

	_, err := cache.get("triage", lookups.lookup)
	require.NoError(t, err)
	clk.advance(workflowReportTTL)
	_, err = cache.get("triage", lookups.lookup)
	require.NoError(t, err)
	held.runAll()

	for range 10 {
		fresh, err := cache.get("triage", lookups.lookup)
		require.NoError(t, err)
		assert.Equal(t, "2", fresh.Description)
	}
	assert.Zero(t, held.count(), "a fresh entry starts no refresh")
	assert.Equal(t, 2, lookups.count("triage"))

	// Once the new entry is stale in turn, one refresh replaces it.
	clk.advance(workflowReportTTL)
	_, err = cache.get("triage", lookups.lookup)
	require.NoError(t, err)
	assert.Equal(t, 1, held.count())
	// Run it, so its clock.Track is done.
	held.runAll()
}

// A background read that does not return holds one goroutine for its name
// and blocks no caller: they are answered from the stale entry.
func TestReportedWorkflows_AStuckRefreshBlocksNoCaller(t *testing.T) {
	clk := &fakeClock{t: time.Unix(0, 0)}
	cache := &reportedWorkflows{now: clk.now}
	var reads atomic.Int32
	refreshing := make(chan struct{})
	release := make(chan struct{})
	refreshed := make(chan struct{})
	cache.spawn = func(run func()) {
		go func() {
			defer close(refreshed)
			run()
		}()
	}
	lookup := func(name string) (*api.Workflow, error) {
		if reads.Add(1) == 2 {
			close(refreshing)
			<-release
		}
		return &api.Workflow{Name: name}, nil
	}

	_, err := cache.get("triage", lookup)
	require.NoError(t, err)
	clk.advance(workflowReportTTL)
	_, err = cache.get("triage", lookup)
	require.NoError(t, err)
	<-refreshing

	for range 20 {
		_, err := cache.get("triage", lookup)
		require.NoError(t, err)
	}
	assert.Equal(t, int32(2), reads.Load(), "callers do not read while the refresh runs")

	close(release)
	<-refreshed
}

// A workflow that cannot be read is reported so until its next read.
func TestReportedWorkflows_CachesAFailedRead(t *testing.T) {
	cache := &reportedWorkflows{now: (&fakeClock{t: time.Unix(0, 0)}).now}
	var reads atomic.Int32
	lookup := func(string) (*api.Workflow, error) {
		reads.Add(1)
		return nil, errors.New("not found")
	}

	_, err := cache.get("gone", lookup)
	require.Error(t, err)
	_, err = cache.get("gone", lookup)
	require.Error(t, err)
	assert.Equal(t, int32(1), reads.Load())
}
