package mcpserver

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// recentListingTTL bounds how long a listing is reused when no change to a
// definition reaches the adapter. Changes normally do: the reconciler reads
// every server on each watch event, and a read that finds a server new,
// deleted or with another generation drops the listing at once.
const recentListingTTL = 10 * time.Second

// recentListingTimeout bounds the shared read, which runs past the request
// that started it.
const recentListingTimeout = 30 * time.Second

// recentListing keeps the last successful listing of the served MCPServer
// objects for the readers that only report from it.
//
// Every discovery call (list_tools, filter_tools, describe_tool,
// list_core_tools) lists the session's catalogue, and the catalogue reports
// each server's approval settings: the listing read every MCPServer object
// from the API server, about a second on an installation with a hundred of
// them, and a burst of calls read them once each. It reads them as muster,
// not as the caller, so one listing serves every caller.
type recentListing struct {
	mu     sync.Mutex
	infos  []api.MCPServerInfo
	readAt time.Time
	// changes is observedServers.changes when the read began.
	changes uint64
	flights singleflight.Group
	// waiting is called when a caller has joined the shared read (tests).
	waiting func()
	// refreshed is called when a read kept its answer (tests).
	refreshed func()
	// readFailed is called when a background read failed (tests).
	readFailed func()
}

// recentListingMaxStale bounds how old a listing may be and still be
// answered while it is read again in the background: past recentListingTTL a
// caller gets the listing it has at once, and the next callers the new one
// once the read lands. A change the adapter has seen is never answered from
// an older listing; the age bounds a change none of its reads saw (a watch
// that lags or broke), which a report shows up to a minute late.
const recentListingMaxStale = time.Minute

// RecentMCPServers implements api.MCPServerRecentListing: the served
// MCPServer objects as a listing newer than every change to a definition the
// adapter has seen, read once for all concurrent callers. A listing older
// than recentListingTTL is answered once more while it is read again, up to
// recentListingMaxStale. A failed read is returned and not kept. The servers
// are the caller's copy; the approvals they point to are shared and
// read-only.
func (a *Adapter) RecentMCPServers(ctx context.Context) ([]api.MCPServerInfo, error) {
	r := &a.recent
	now := a.observed.clockNow()
	changes := a.observed.changes.Load()
	r.mu.Lock()
	if r.infos != nil && r.changes == changes && !now.Before(r.readAt) {
		age := now.Sub(r.readAt)
		if age < recentListingMaxStale {
			infos := slices.Clone(r.infos)
			r.mu.Unlock()
			if age >= recentListingTTL {
				// The read outlives this caller; its answer is kept for
				// the next ones.
				r.flights.DoChan("list", a.readRecentInBackground(ctx))
			}
			return infos, nil
		}
	}
	r.mu.Unlock()

	// A caller that comes after a change can join a read that began before
	// it and get the listing without the change, for that call only: the
	// read leaves the count behind the change, so the next caller reads
	// again. The listing only reports settings; call_tool decides on a live
	// read of its server.
	read := r.flights.DoChan("list", a.readRecent(ctx))
	if r.waiting != nil {
		r.waiting()
	}
	select {
	case result := <-read:
		if result.Err != nil {
			return nil, result.Err
		}
		infos, _ := result.Val.([]api.MCPServerInfo)
		return slices.Clone(infos), nil
	case <-ctx.Done():
		return nil, fmt.Errorf("list MCPServers: %w", ctx.Err())
	}
}

// readRecentInBackground is readRecent started for callers answered with the
// listing they have, which nobody waits for: a failure is logged, once per
// read however many callers it served.
func (a *Adapter) readRecentInBackground(ctx context.Context) func() (any, error) {
	read := a.readRecent(ctx)
	return func() (any, error) {
		infos, err := read()
		if err != nil {
			logging.Warn("MCPServer", "Reading the MCPServers again for the approval reports failed; the listing they have is answered until a read succeeds, for up to %s: %v",
				recentListingMaxStale, err)
			if hook := a.recent.readFailed; hook != nil {
				hook()
			}
		}
		return infos, err
	}
}

// readRecent is the shared read of the listing, which keeps its answer.
func (a *Adapter) readRecent(ctx context.Context) func() (any, error) {
	r := &a.recent
	return func() (any, error) {
		// The read outlives a caller that leaves, so the callers still
		// waiting and the next ones get its answer.
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recentListingTimeout)
		defer cancel()
		startedAt := a.observed.clockNow()
		// The count before the read: a change seen while it runs may be
		// missing from its answer, so it leaves the count past this one and
		// the listing is read again. A change the listing counted itself is
		// in its answer.
		before := a.observed.changes.Load()
		infos, changed, err := a.listAndObserve(readCtx)
		if err != nil {
			return nil, err
		}
		if changed {
			before++
		}
		r.mu.Lock()
		r.infos, r.readAt, r.changes = infos, startedAt, before
		r.mu.Unlock()
		if r.refreshed != nil {
			r.refreshed()
		}
		return infos, nil
	}
}
