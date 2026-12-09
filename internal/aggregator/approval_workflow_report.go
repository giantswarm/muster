package aggregator

import (
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
)

// workflowReportTTL is how long a definition read for reporting is reused:
// listings are frequent and must not read every workflow each time. What a
// run does is decided on a fresh read (gateWorkflow); only the report can be
// this much behind a changed definition, plus the one read that replaces it.
const workflowReportTTL = 30 * time.Second

// reportedWorkflows caches definitions read for reporting. A listing reports
// every workflow, hundreds on a busy installation, and listings run in
// parallel, so the cache never holds its lock while it reads: concurrent
// readers of a name never read share one read, and a definition past its TTL
// is answered from the cache while one read per name replaces it in the
// background. Only a name never read before makes its listing wait for the
// read.
type reportedWorkflows struct {
	mu      sync.Mutex
	entries map[string]reportedWorkflow
	// refreshing holds the names whose background read is running: at most
	// one per name, however many callers find its entry stale.
	refreshing map[string]bool
	// reads shares the first read of a name among its concurrent callers.
	reads singleflight.Group
	// now is the clock; nil for the process clock.
	now func() time.Time
	// spawn runs a background read; nil for a new goroutine.
	spawn func(func())
}

type reportedWorkflow struct {
	workflow *api.Workflow
	err      error
	readAt   time.Time
}

// reportedWorkflow reads a workflow's definition for reporting, at most once
// per workflowReportTTL.
func (a *AggregatorServer) reportedWorkflow(name string) (*api.Workflow, error) {
	return a.workflowReports.get(name, lookupWorkflow)
}

// get returns name's definition as lookup reads it: from the cache while it
// is fresh, from the cache while one read in the background replaces it once
// it is stale, and from a read shared by every concurrent caller when there
// is none.
func (c *reportedWorkflows) get(name string, lookup func(string) (*api.Workflow, error)) (*api.Workflow, error) {
	c.mu.Lock()
	entry, cached := c.entries[name]
	// Whether the entry is stale and whether a refresh of it runs are decided
	// together under the lock, so a caller holding an entry another refresh
	// has replaced meanwhile cannot start a read of its own.
	refresh := cached && c.clockNow().Sub(entry.readAt) >= workflowReportTTL && !c.refreshing[name]
	if refresh {
		if c.refreshing == nil {
			c.refreshing = map[string]bool{}
		}
		c.refreshing[name] = true
	}
	c.mu.Unlock()
	if cached {
		if refresh {
			c.refresh(name, lookup)
		}
		return entry.workflow, entry.err
	}
	result, _, _ := c.reads.Do(name, func() (any, error) {
		// A read that finished between the check above and this one
		// stored its answer: use it rather than read again.
		c.mu.Lock()
		entry, cached := c.entries[name]
		c.mu.Unlock()
		if cached {
			return entry, nil
		}
		return c.read(name, lookup), nil
	})
	read := result.(reportedWorkflow)
	return read.workflow, read.err
}

// refresh replaces name's entry with a read in the background. Its caller
// has claimed name in refreshing; the read releases it when it stores the
// answer.
func (c *reportedWorkflows) refresh(name string, lookup func(string) (*api.Workflow, error)) {
	done := clock.Track("workflow report refresh")
	run := func() {
		defer done()
		c.read(name, lookup)
	}
	if c.spawn != nil {
		c.spawn(run)
		return
	}
	go run()
}

// read reads name and stores the answer, an error included: a workflow that
// cannot be read is reported so until the next read.
func (c *reportedWorkflows) read(name string, lookup func(string) (*api.Workflow, error)) reportedWorkflow {
	readAt := c.clockNow()
	workflow, err := lookup(name)
	entry := reportedWorkflow{workflow: workflow, err: err, readAt: readAt}
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[string]reportedWorkflow{}
	}
	c.entries[name] = entry
	delete(c.refreshing, name)
	c.mu.Unlock()
	return entry
}

func (c *reportedWorkflows) clockNow() time.Time {
	if c.now != nil {
		return c.now()
	}
	return clock.Now()
}
