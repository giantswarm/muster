package api

import (
	"context"
	"sort"
	"sync"
)

// MCPEventSource is a source of muster's own MCP events: event types muster
// serves to its clients next to those of the servers behind it, under their
// own names. muster serves events/list, events/poll and events/stream for a
// source from these three methods; push is polling driven by WatchEvents.
//
// Every method runs as the caller of ctx: a source lists, and answers polls
// of, only what that caller may see, and refuses the rest with an
// MCPEventError (MCPEventsForbidden, MCPEventsNotFound).
type MCPEventSource interface {
	// ListEventTypes returns the event types the caller may subscribe to.
	ListEventTypes(ctx context.Context) ([]MCPEventType, error)
	// PollEvents answers an events/poll of one of its event types. It sets
	// each occurrence's Cursor to the position after it: events/stream
	// pushes them with it, events/poll answers leave it out.
	PollEvents(ctx context.Context, req MCPEventPollRequest) (*MCPEventPollResult, error)
	// WatchEvents returns a channel that receives a value whenever a poll of
	// the event type with these arguments may find something new, until ctx
	// ends. A source that cannot tell returns nil: its streams poll at the
	// interval its poll results recommend.
	WatchEvents(ctx context.Context, name string, args map[string]any) <-chan struct{}
}

var (
	mcpEventSourcesMu sync.RWMutex
	mcpEventSources   = map[string]MCPEventSource{}
)

// RegisterMCPEventSource registers a source of muster's own MCP events under
// a name of its own; nil removes it.
func RegisterMCPEventSource(name string, source MCPEventSource) {
	mcpEventSourcesMu.Lock()
	defer mcpEventSourcesMu.Unlock()
	if source == nil {
		delete(mcpEventSources, name)
		return
	}
	mcpEventSources[name] = source
}

// MCPEventSources returns the registered sources, ordered by their names.
func MCPEventSources() []MCPEventSource {
	mcpEventSourcesMu.RLock()
	defer mcpEventSourcesMu.RUnlock()
	names := make([]string, 0, len(mcpEventSources))
	for name := range mcpEventSources {
		names = append(names, name)
	}
	sort.Strings(names)
	sources := make([]MCPEventSource, 0, len(names))
	for _, name := range names {
		sources = append(sources, mcpEventSources[name])
	}
	return sources
}

// MCPEventPoller polls the MCP event types muster serves its clients, as
// the caller of ctx: its own sources' and the servers', named as
// events/list names them for that caller and with the same visibility. The
// Workflows' subscriptions poll through it as their principal.
type MCPEventPoller interface {
	PollMCPEvents(ctx context.Context, req MCPEventPollRequest) (*MCPEventPollResult, error)
}

var (
	mcpEventPollerMu sync.RWMutex
	mcpEventPoller   MCPEventPoller
)

// RegisterMCPEventPoller registers the poller of muster's MCP events; nil
// removes it.
func RegisterMCPEventPoller(p MCPEventPoller) {
	mcpEventPollerMu.Lock()
	defer mcpEventPollerMu.Unlock()
	mcpEventPoller = p
}

// GetMCPEventPoller returns the registered poller, or nil.
func GetMCPEventPoller() MCPEventPoller {
	mcpEventPollerMu.RLock()
	defer mcpEventPollerMu.RUnlock()
	return mcpEventPoller
}
