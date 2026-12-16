package aggregator

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	internalmcp "github.com/giantswarm/muster/v5/internal/mcpserver"
)

// Who sees which MCP events: a caller sees a server's events when it sees
// the server, by the rules its tools follow -- the caller's view of the
// servers (visibility.go), the toolsets bounding the request, and for a
// server reached as the person, the session's sign-in. An organization
// principal sees the events of a server of its namespace it holds a
// server:<name> grant for, and none of a server that needs a person.
// muster's own event sources are shown where muster's own services are.

// errEventServerHidden is the refusal of a server the caller may not see:
// its events do not exist for the caller.
var errEventServerHidden = errors.New("the server is not visible to the caller")

// eventAccess is the caller's access to the servers' events, read once per
// request: the caller's view and the toolsets bounding the request.
type eventAccess struct {
	ctx   context.Context
	view  api.ServerVisibility
	shows func(string) bool
}

// eventAccessOf reads the access of the caller of ctx.
func eventAccessOf(ctx context.Context) eventAccess {
	shows, _ := api.ToolsetShows(ctx)
	return eventAccess{ctx: ctx, view: api.CallerVisibility(ctx), shows: shows}
}

// refusal returns why the caller may not use the events of the server, nil
// when it may: errEventServerHidden for a server it does not see, another
// error for one it sees but may not subscribe to.
func (e eventAccess) refusal(info *ServerInfo) error {
	if p, ok := api.OrganizationPrincipalFromContext(e.ctx); ok {
		_, name := api.SplitMCPServerKey(info.Name)
		if api.MCPServerKey(p.Namespace, name, p.MusterNamespace) != info.Name {
			return errEventServerHidden
		}
		if !slices.Contains(p.Toolset, "server:"+name) {
			return fmt.Errorf("the events of %s require a server:%s grant", name, name)
		}
		if info.RequiresSessionAuth() {
			return fmt.Errorf("server %q is unavailable to the organization principal", name)
		}
	}
	if !e.view.Sees(info.Name) || !e.shows(info.Name) {
		return errEventServerHidden
	}
	return principalServerAccessRefusal(e.ctx, info)
}

// eventClient returns the connection the caller's events requests to the
// server go out on: the server's shared one, or for a server reached as the
// person the session's own (pooled, as a tool call opens it).
func (a *AggregatorServer) eventClient(ctx context.Context, info *ServerInfo) (eventsClient, error) {
	client, err := a.clientForRead(ctx, info.Name)
	if err != nil {
		return nil, err
	}
	ec, ok := client.(eventsClient)
	if !ok {
		return nil, internalmcp.ErrEventsUnsupported
	}
	if supported, _ := ec.SupportsEvents(); !supported {
		return nil, internalmcp.ErrEventsUnsupported
	}
	return ec, nil
}

// serverEventTypes returns the event types the server lists for the caller:
// the registry's for a shared server, the session's connection's listing
// for one reached as the person.
func (a *AggregatorServer) serverEventTypes(ctx context.Context, info *ServerInfo) ([]api.MCPEventType, error) {
	if !info.RequiresSessionAuth() {
		return info.EventTypes(), nil
	}
	ec, err := a.eventClient(ctx, info)
	if err != nil {
		return nil, err
	}
	return ec.ListEvents(ctx)
}

// eventTarget is what an exposed event name stands for: an event type of
// one of muster's own sources, or of a server behind it.
type eventTarget struct {
	exposed string
	// eventType is the exposed descriptor, nil when not known without
	// asking the server.
	eventType *api.MCPEventType
	source    api.MCPEventSource
	server    *ServerInfo
	// event is the server's own name of the event type.
	event string
}

// delivers refuses a delivery mode the event type does not offer, when its
// descriptor is known.
func (t *eventTarget) delivers(mode string) error {
	if t.eventType == nil || t.eventType.Delivers(mode) {
		return nil
	}
	return api.NewMCPEventError(api.MCPEventsUnsupported, fmt.Sprintf("event %s is not delivered by %s", t.exposed, mode),
		map[string]any{"feature": "deliveryMode", "value": mode})
}

// errEventNotFound answers a name the caller cannot subscribe to.
func errEventNotFound(name string) error {
	return api.NewMCPEventError(api.MCPEventsNotFound, "unknown event "+name, map[string]any{"kind": "event"})
}

// resolveEvent returns what an exposed event name stands for, for the caller
// of ctx. Without live listings (live false) a name several servers could
// own resolves to none.
func (a *AggregatorServer) resolveEvent(ctx context.Context, exposed string, live bool) (*eventTarget, error) {
	if api.ToolsetShowsCore(ctx) {
		for _, source := range api.MCPEventSources() {
			types, err := source.ListEventTypes(ctx)
			if err != nil {
				continue
			}
			for _, et := range types {
				if et.Name == exposed {
					et = exposedEventType(et, exposed)
					return &eventTarget{exposed: exposed, eventType: &et, source: source}, nil
				}
			}
		}
	}
	var matches []*eventTarget
	var refusal error
	var access *eventAccess
	for _, c := range a.registry.EventCandidates(exposed) {
		info, ok := a.registry.GetServerInfo(c.server)
		if !ok {
			continue
		}
		if access == nil {
			e := eventAccessOf(ctx)
			access = &e
		}
		if err := access.refusal(info); err != nil {
			if !errors.Is(err, errEventServerHidden) {
				refusal = err
			}
			continue
		}
		target := &eventTarget{exposed: exposed, server: info, event: c.event}
		if !info.RequiresSessionAuth() {
			target.eventType = findEventType(info.EventTypes(), c.event, exposed)
		}
		matches = append(matches, target)
	}
	switch {
	case len(matches) == 1:
		return matches[0], nil
	case len(matches) == 0 && refusal != nil:
		return nil, api.NewMCPEventError(api.MCPEventsForbidden, refusal.Error(), nil)
	case len(matches) == 0:
		return nil, errEventNotFound(exposed)
	}
	// Several servers, or two names on one server (a name that carried the
	// server's prefix is exposed without repeating it): the one whose
	// event type is known wins.
	for _, m := range matches {
		if m.eventType != nil {
			return m, nil
		}
		if !live || !m.server.RequiresSessionAuth() {
			continue
		}
		types, err := a.serverEventTypes(ctx, m.server)
		if err != nil {
			continue
		}
		if m.eventType = findEventType(types, m.event, exposed); m.eventType != nil {
			return m, nil
		}
	}
	if live && sameServer(matches) {
		// Known to none: the server answers for its own name.
		return matches[0], nil
	}
	return nil, errEventNotFound(exposed)
}

// sameServer reports whether every target is of one server.
func sameServer(targets []*eventTarget) bool {
	for _, t := range targets[1:] {
		if t.server != targets[0].server {
			return false
		}
	}
	return true
}

// findEventType returns the event type named event, exposed under exposed.
func findEventType(types []api.MCPEventType, event, exposed string) *api.MCPEventType {
	for _, et := range types {
		if et.Name == event {
			et = exposedEventType(et, exposed)
			return &et
		}
	}
	return nil
}

// exposedEventType is an event type as muster lists it: under its exposed
// name, delivered by poll and push only (muster takes no webhook
// subscriptions).
func exposedEventType(et api.MCPEventType, exposed string) api.MCPEventType {
	et.Name = exposed
	et.Delivery = slices.DeleteFunc(slices.Clone(et.Delivery), func(mode string) bool {
		return mode != api.MCPEventDeliveryPoll && mode != api.MCPEventDeliveryPush
	})
	return et
}

// relayedEventError is what the caller is answered for a failed events
// request to a server: the server's own refusal, a missing sign-in as
// Forbidden, an event type the server no longer offers as NotFound, and
// anything else as an internal error naming the server.
func relayedEventError(server, exposed string, err error) error {
	if e, ok := api.AsMCPEventError(err); ok {
		switch e.Code {
		case mcp.INVALID_PARAMS, api.MCPEventsNotFound, api.MCPEventsForbidden, api.MCPEventsResourceExhausted, api.MCPEventsUnsupported:
			return e
		}
		return api.NewMCPEventError(mcp.INTERNAL_ERROR, fmt.Sprintf("server %s: %s", server, e.Message), nil)
	}
	if errors.Is(err, internalmcp.ErrEventsUnsupported) {
		return errEventNotFound(exposed)
	}
	var signIn *sessionNotAuthenticatedError
	if errors.As(err, &signIn) {
		return api.NewMCPEventError(api.MCPEventsForbidden, fmt.Sprintf("sign in to server %s first (core_auth_login)", server), nil)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return api.NewMCPEventError(mcp.INTERNAL_ERROR, fmt.Sprintf("server %s: %v", server, err), nil)
}
