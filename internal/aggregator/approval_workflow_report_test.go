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

// A stale definition is answered from the cache at once while one read
// replaces it; the next caller gets the new definition.
func TestReportedWorkflows_AnswersAStaleDefinitionWhileItRefreshes(t *testing.T) {
	clk := &fakeClock{t: time.Unix(0, 0)}
	cache := &reportedWorkflows{now: clk.now}
	var reads atomic.Int32
	refreshing := make(chan struct{})
	release := make(chan struct{})
	lookup := func(name string) (*api.Workflow, error) {
		n := reads.Add(1)
		if n == 2 {
			close(refreshing)
			<-release
		}
		return &api.Workflow{Name: name, Description: map[int32]string{1: "old", 2: "new"}[n]}, nil
	}

	_, err := cache.get("triage", lookup)
	require.NoError(t, err)
	clk.advance(workflowReportTTL)

	stale, err := cache.get("triage", lookup)
	require.NoError(t, err)
	assert.Equal(t, "old", stale.Description, "a stale definition is answered without waiting")
	<-refreshing

	// While the refresh runs, callers keep getting the stale definition and
	// start no second read.
	stale, err = cache.get("triage", lookup)
	require.NoError(t, err)
	assert.Equal(t, "old", stale.Description)

	close(release)
	// Join the refresh in flight to wait for it to finish.
	_, _, _ = cache.reads.Do("triage", func() (any, error) { return nil, nil })

	fresh, err := cache.get("triage", lookup)
	require.NoError(t, err)
	assert.Equal(t, "new", fresh.Description)
	assert.Equal(t, int32(2), reads.Load())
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
