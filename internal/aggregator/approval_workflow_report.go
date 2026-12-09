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
// readers of one name share one read, and a definition past its TTL is
// answered from the cache while one read replaces it in the background. Only
// a name never read before makes its listing wait for the read.
type reportedWorkflows struct {
	mu      sync.Mutex
	entries map[string]reportedWorkflow
	reads   singleflight.Group

	// now is the clock; nil for the process clock.
	now func() time.Time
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
	c.mu.Unlock()
	if cached {
		if c.clockNow().Sub(entry.readAt) >= workflowReportTTL {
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

// refresh replaces name's entry with a fresh read in the background; a read
// of name already running is not started again.
func (c *reportedWorkflows) refresh(name string, lookup func(string) (*api.Workflow, error)) {
	done := clock.Track("workflow report refresh")
	ch := c.reads.DoChan(name, func() (any, error) {
		return c.read(name, lookup), nil
	})
	go func() {
		defer done()
		<-ch
	}()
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
	c.mu.Unlock()
	return entry
}

func (c *reportedWorkflows) clockNow() time.Time {
	if c.now != nil {
		return c.now()
	}
	return clock.Now()
}
