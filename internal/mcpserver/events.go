package mcpserver

import (
	"context"
	"errors"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/mcpevents"
)

// MCP events (SEP-3415) as a client of the server: muster lists the event
// types a server offers, polls them and holds push streams open, on the
// connection it negotiated, when the server declared the extension. The
// server's notifications/events/* reach the stream they belong to by their
// subscription ID (eventStreams) instead of the OnNotification handler.

// ErrEventsUnsupported is the answer of a connection whose server does not
// declare the events extension: the client must not send it events/*.
var ErrEventsUnsupported = errors.New("the server does not advertise the MCP events extension (" + api.MCPEventsExtension + ")")

// EventsClient is implemented by the clients of this package: the events
// extension on the negotiated connection.
type EventsClient interface {
	// SupportsEvents reports whether the server declared the extension, and
	// whether it sends notifications/events/list_changed.
	SupportsEvents() (supported, listChanged bool)
	// ListEvents returns every event type the server lists.
	ListEvents(ctx context.Context) ([]api.MCPEventType, error)
	// PollEventsTyped performs one events/poll.
	PollEventsTyped(ctx context.Context, req api.MCPEventPollRequest) (*api.MCPEventPollResult, error)
	// StreamEvents holds an events/stream open and hands what it delivers
	// to sink until it ends (mcpevents.Stream).
	StreamEvents(ctx context.Context, req api.MCPEventStreamRequest, sink api.MCPEventStreamSink) error
}

var (
	_ EventsClient = (*StdioClient)(nil)
	_ EventsClient = (*SSEClient)(nil)
	_ EventsClient = (*StreamableHTTPClient)(nil)
	_ EventsClient = (*DynamicAuthClient)(nil)
)

// eventTypeCache keeps the event types a connection listed: their
// x-mcp-header annotations become the Mcp-Param-* headers of its polls and
// streams.
type eventTypeCache struct {
	listedFor client.MCPClient
	types     map[string]api.MCPEventType
}

// SupportsEvents reports whether the connected server declared the events
// extension, and whether it sends notifications/events/list_changed.
func (b *baseMCPClient) SupportsEvents() (supported, listChanged bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if !b.connected {
		return false, false
	}
	return mcpevents.Supports(b.serverCapabilities)
}

// eventsConn returns the connection events requests go out on. Caller holds
// b.mu for reading.
func (b *baseMCPClient) eventsConn() (mcpevents.Conn, error) {
	if err := b.checkConnected(); err != nil {
		return mcpevents.Conn{}, err
	}
	if supported, _ := mcpevents.Supports(b.serverCapabilities); !supported {
		return mcpevents.Conn{}, ErrEventsUnsupported
	}
	c, ok := b.client.(interface{ GetTransport() transport.Interface })
	if !ok {
		return mcpevents.Conn{}, errors.New("the MCP client does not expose its transport for events")
	}
	return mcpevents.Conn{
		Transport:       c.GetTransport(),
		ProtocolVersion: b.negotiatedProtocolVersion,
		ClientInfo:      mcp.Implementation{Name: clientName, Version: clientVersion},
		StreamableHTTP:  b.streamableHTTP,
	}, nil
}

// ListEvents returns the event types the server lists, every page.
func (b *baseMCPClient) ListEvents(ctx context.Context) ([]api.MCPEventType, error) {
	return withSessionRecovery(b, ctx, func(ctx context.Context) ([]api.MCPEventType, error) {
		b.mu.RLock()
		defer b.mu.RUnlock()
		conn, err := b.eventsConn()
		if err != nil {
			return nil, err
		}
		types, err := mcpevents.ListAll(ctx, conn)
		if err != nil {
			return nil, err
		}
		b.rememberEventTypes(types)
		return types, nil
	})
}

// PollEventsTyped performs one events/poll. A server that refuses the
// request's Mcp-Param-* headers is listed again and the poll repeated once,
// as the extension asks of a client.
func (b *baseMCPClient) PollEventsTyped(ctx context.Context, req api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
	return withSessionRecovery(b, ctx, func(ctx context.Context) (*api.MCPEventPollResult, error) {
		b.mu.RLock()
		defer b.mu.RUnlock()
		conn, err := b.eventsConn()
		if err != nil {
			return nil, err
		}
		result, err := mcpevents.Poll(ctx, conn, req, b.eventTypeFor(ctx, conn, req.Name, false))
		if conn.StreamableHTTP && mcpevents.IsHeaderMismatch(err) {
			result, err = mcpevents.Poll(ctx, conn, req, b.eventTypeFor(ctx, conn, req.Name, true))
		}
		return result, err
	})
}

// StreamEvents holds an events/stream open until it ends; see
// mcpevents.Stream. The client lock is not held while the stream is open, so
// Close ends it. The stream must be confirmed within the client's timeout;
// after that, the server's heartbeats keep it alive.
func (b *baseMCPClient) StreamEvents(ctx context.Context, req api.MCPEventStreamRequest, sink api.MCPEventStreamSink) error {
	b.mu.RLock()
	conn, err := b.eventsConn()
	var eventType *api.MCPEventType
	if err == nil {
		eventType = b.eventTypeFor(ctx, conn, req.Name, false)
	}
	b.mu.RUnlock()
	if err != nil {
		return err
	}
	return mcpevents.Stream(ctx, conn, &b.eventStreams, req, eventType, sink, mcpevents.StreamOptions{ActivationTimeout: b.effectiveTimeout()})
}

// eventTypeFor returns the listed event type of name for the Mcp-Param-*
// headers of a Streamable HTTP request, listing the server's event types
// when this connection has not, or when refresh asks to. nil when there is
// nothing to mirror or the listing fails: the request then goes without,
// and the server judges it. Caller holds b.mu for reading.
func (b *baseMCPClient) eventTypeFor(ctx context.Context, conn mcpevents.Conn, name string, refresh bool) *api.MCPEventType {
	if !conn.StreamableHTTP || !mcp.IsModernProtocol(conn.ProtocolVersion) {
		return nil
	}
	b.eventTypesMu.Lock()
	cached := b.eventTypes
	b.eventTypesMu.Unlock()
	if refresh || cached.listedFor != b.client {
		opCtx, cancel, _ := b.operationContext(ctx)
		defer cancel()
		types, err := mcpevents.ListAll(opCtx, conn)
		if err != nil {
			return nil
		}
		cached = b.rememberEventTypes(types)
	}
	if et, ok := cached.types[name]; ok {
		return &et
	}
	return nil
}

// rememberEventTypes records a listing of the current connection. Caller
// holds b.mu for reading.
func (b *baseMCPClient) rememberEventTypes(types []api.MCPEventType) eventTypeCache {
	cache := eventTypeCache{listedFor: b.client, types: make(map[string]api.MCPEventType, len(types))}
	for _, et := range types {
		cache.types[et.Name] = et
	}
	b.eventTypesMu.Lock()
	b.eventTypes = cache
	b.eventTypesMu.Unlock()
	return cache
}

// forgetEventTypes drops the listing of a connection that is going away.
func (b *baseMCPClient) forgetEventTypes() {
	b.eventTypesMu.Lock()
	b.eventTypes = eventTypeCache{}
	b.eventTypesMu.Unlock()
}
