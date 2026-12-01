package aggregator

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/giantswarm/muster/v5/internal/api"
	internalmcp "github.com/giantswarm/muster/v5/internal/mcpserver"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// The MCP event types of the servers behind muster, as the registry keeps
// them: listed with the server's tools (refreshServerCapabilities) when the
// server declares the events extension, so on registration, after a
// reconnect, on every list change of its tools and on each capability poll.
// muster does not yet opt in to notifications/events/list_changed, which
// arrives on a subscriptions/listen stream mcp-go cannot ask for.
//
// An event type is exposed under the name a tool of the same name would get
// on that server, {musterPrefix}_{serverPrefix}_{event}. Family grouping does
// not apply: an event type is always the one server's.

// UpdateEvents replaces the server's cached event types.
func (s *ServerInfo) UpdateEvents(events []api.MCPEventType) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Events = events
}

// EventTypes returns the server's cached event types.
func (s *ServerInfo) EventTypes() []api.MCPEventType {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.Events)
}

// eventsClient is a backend connection that speaks the events extension.
type eventsClient = internalmcp.EventsClient

// listEventTypes lists the event types of a server that declares the
// extension; nil for one that does not, or whose listing failed.
func listEventTypes(ctx context.Context, serverName string, client MCPClient) []api.MCPEventType {
	ec, ok := client.(eventsClient)
	if !ok {
		return nil
	}
	if supported, _ := ec.SupportsEvents(); !supported {
		return nil
	}
	events, err := ec.ListEvents(ctx)
	if err != nil {
		if !errors.Is(err, internalmcp.ErrEventsUnsupported) {
			logging.Debug("Aggregator", "Failed to list event types for %s: %v", serverName, err)
		}
		return nil
	}
	return events
}

// ExposedEventName returns the name muster exposes a server's event type
// under; it records nothing.
func (r *ServerRegistry) ExposedEventName(serverName, eventName string) string {
	return r.PreviewExposedToolName(serverName, eventName)
}

// eventCandidate is a server whose exposed event names the name could be,
// and the event's name on that server.
type eventCandidate struct {
	server string
	event  string
}

// EventCandidates returns the servers an exposed event name may belong to,
// with the event's own name on each: those whose exposed prefix it starts
// with. The prefix is left off a name that already carried it
// (buildExposedNameLocked), so such a server is a candidate for both names.
// Ordered by server name; the caller tells candidates apart.
func (r *ServerRegistry) EventCandidates(exposed string) []eventCandidate {
	r.mu.RLock()
	servers := make([]string, 0, len(r.servers))
	for name := range r.servers {
		servers = append(servers, name)
	}
	r.mu.RUnlock()
	slices.Sort(servers)

	r.nameMu.RLock()
	defer r.nameMu.RUnlock()
	var out []eventCandidate
	for _, server := range servers {
		prefix := r.serverPrefixes[server]
		if prefix == "" {
			prefix = api.MCPServerExposedPrefix(server, "")
		}
		rest, ok := strings.CutPrefix(exposed, r.musterPrefix+"_"+prefix+"_")
		if !ok || rest == "" {
			continue
		}
		for _, event := range []string{rest, prefix + "_" + rest} {
			if r.buildExposedNameLocked(server, event) == exposed {
				out = append(out, eventCandidate{server: server, event: event})
			}
		}
	}
	return out
}
