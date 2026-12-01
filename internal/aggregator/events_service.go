package aggregator

import (
	"context"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/mcpevents"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// muster serves the MCP events extension (SEP-3415) to its clients on the
// Streamable HTTP transport: events/list, events/poll and events/stream for
// the event types of the servers behind it, named and filtered per caller
// like their tools and relayed as the caller (events_access.go), and for its
// own event sources (api.MCPEventSources). Webhook delivery is refused in
// both directions: muster takes no inbound calls. Event payloads pass
// through unchanged; the outbound guard and the approval gate govern tool
// calls, not reads of events.

// eventsService answers the events requests of muster's clients.
type eventsService struct {
	a *AggregatorServer
}

var (
	_ mcpevents.Service   = eventsService{}
	_ mcpevents.Describer = eventsService{}
)

// advertiseEvents declares the events extension in a 2026-07-28 discover
// result when muster serves it: on the Streamable HTTP transport. muster
// sends no notifications/events/list_changed (listChanged false).
func (a *AggregatorServer) advertiseEvents(capabilities *mcp.ServerCapabilities) {
	if a.config.Transport == config.MCPTransportSSE || a.config.Transport == config.MCPTransportStdio {
		return
	}
	if capabilities.Extensions == nil {
		capabilities.Extensions = map[string]any{}
	}
	capabilities.Extensions[api.MCPEventsExtension] = map[string]any{}
}

// eventsHandler serves events/* in front of the Streamable HTTP server.
func (a *AggregatorServer) eventsHandler(next http.Handler) http.Handler {
	return mcpevents.Handler(next, eventsService{a: a}, mcpevents.Options{
		ContextFunc:  httpRequestContext,
		MaxBodyBytes: maxRequestBodyBytes,
	})
}

// ListEvents lists every event type the caller may subscribe to, in one
// page: muster's own, then the servers' by server name.
func (s eventsService) ListEvents(ctx context.Context, cursor string) (*api.MCPEventList, error) {
	if cursor != "" {
		return nil, api.NewMCPEventError(mcp.INVALID_PARAMS, "unknown cursor: events/list answers in one page", nil)
	}
	a := s.a
	list := &api.MCPEventList{Events: []api.MCPEventType{}}
	seen := map[string]bool{}
	add := func(et api.MCPEventType, origin string) {
		if len(et.Delivery) == 0 {
			return
		}
		if seen[et.Name] {
			logging.Debug("Aggregator", "Event type %s of %s left out: the name is taken", et.Name, origin)
			return
		}
		seen[et.Name] = true
		list.Events = append(list.Events, et)
	}
	if api.ToolsetShowsCore(ctx) {
		for _, source := range api.MCPEventSources() {
			types, err := source.ListEventTypes(ctx)
			if err != nil {
				logging.Debug("Aggregator", "An event source failed to list its event types: %v", err)
				continue
			}
			for _, et := range types {
				add(exposedEventType(et, et.Name), "muster")
			}
		}
	}

	servers := a.registry.GetAllServers()
	names := make([]string, 0, len(servers))
	for name := range servers {
		names = append(names, name)
	}
	sort.Strings(names)
	var connected map[string]bool
	access := eventAccessOf(ctx)
	for _, name := range names {
		info := servers[name]
		if access.refusal(info) != nil {
			continue
		}
		if info.RequiresSessionAuth() {
			if connected == nil {
				connected = map[string]bool{}
				for server := range sessionCapabilities(ctx, a.capabilityStore, getSessionIDFromContext(ctx)) {
					connected[server] = true
				}
			}
			if !connected[name] {
				continue
			}
		}
		types, err := a.serverEventTypes(ctx, info)
		if err != nil {
			logging.DebugWithAttrs("Aggregator", "Event types of a server not listed",
				slog.String("server", name), slog.Any("error", err))
			continue
		}
		for _, et := range types {
			add(exposedEventType(et, a.registry.ExposedEventName(name, et.Name)), name)
		}
	}
	return list, nil
}

// PollEvents answers an events/poll: a source's own answer, or the server's
// answer to the same poll made as the caller, with the events named as
// muster exposes them. nextPollMs, the cursor and truncation pass through.
func (s eventsService) PollEvents(ctx context.Context, req api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
	target, err := s.a.resolveEvent(ctx, req.Name, true)
	if err != nil {
		return nil, err
	}
	if err := target.delivers(api.MCPEventDeliveryPoll); err != nil {
		return nil, err
	}
	if target.source != nil {
		return countedPoll(target.source)(ctx, req)
	}
	ec, err := s.a.eventClient(ctx, target.server)
	if err != nil {
		return nil, relayedEventError(target.server.Name, req.Name, err)
	}
	backend := req
	backend.Name = target.event
	result, err := ec.PollEventsTyped(ctx, backend)
	if err != nil {
		return nil, relayedEventError(target.server.Name, req.Name, err)
	}
	result.Events = slices.Clone(result.Events)
	for i := range result.Events {
		result.Events[i].Name = req.Name
	}
	result.Meta = relayedResultMeta(result.Meta)
	return result, nil
}

// PollMCPEvents answers an events/poll as the caller of ctx, as muster
// answers its clients' (api.MCPEventPoller): the Workflows' subscriptions
// poll through it.
func (a *AggregatorServer) PollMCPEvents(ctx context.Context, req api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
	return eventsService{a: a}.PollEvents(ctx, req)
}

// relayedResultMeta keeps the application entries of a server's result
// _meta; the protocol's own (io.modelcontextprotocol/serverInfo) describe
// that server, not muster.
func relayedResultMeta(meta map[string]any) map[string]any {
	maps.DeleteFunc(meta, func(key string, _ any) bool {
		return strings.HasPrefix(key, "io.modelcontextprotocol/")
	})
	if len(meta) == 0 {
		return nil
	}
	return meta
}

// StreamEvents serves an events/stream: a source's events pushed as its
// polls find them, or the server's stream relayed (relayEventStream).
func (s eventsService) StreamEvents(ctx context.Context, req api.MCPEventStreamRequest, sink api.MCPEventStreamSink) error {
	target, err := s.a.resolveEvent(ctx, req.Name, true)
	if err != nil {
		return err
	}
	if err := target.delivers(api.MCPEventDeliveryPush); err != nil {
		return err
	}
	if target.source != nil {
		wake := target.source.WatchEvents(ctx, req.Name, req.Arguments)
		return mcpevents.PollStream(ctx, req, countedPoll(target.source), wake, sink, mcpevents.PollStreamOptions{})
	}
	return s.a.relayEventStream(ctx, target, req, sink)
}

// DescribeEvent returns the descriptor of an event type known without
// asking a server, for checking a request's Mcp-Param-* headers.
func (s eventsService) DescribeEvent(ctx context.Context, name string) (*api.MCPEventType, bool) {
	target, err := s.a.resolveEvent(ctx, name, false)
	if err != nil || target.eventType == nil {
		return nil, false
	}
	return target.eventType, true
}
