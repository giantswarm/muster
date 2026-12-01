package mcpserver

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/mcpevents"
)

// eventsServer is a transport answering the events methods; an
// events/stream stays open until its context ends, after handing the
// request to opened.
type eventsServer struct {
	transport.Interface
	mu       sync.Mutex
	requests []transport.JSONRPCRequest
	types    []api.MCPEventType
	poll     func(transport.JSONRPCRequest) *transport.JSONRPCResponse
	opened   chan transport.JSONRPCRequest
}

func (s *eventsServer) SendRequest(ctx context.Context, r transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	s.mu.Lock()
	s.requests = append(s.requests, r)
	s.mu.Unlock()
	switch r.Method {
	case mcpevents.MethodList:
		raw, _ := json.Marshal(api.MCPEventList{Events: s.types})
		return &transport.JSONRPCResponse{ID: r.ID, Result: raw}, nil
	case mcpevents.MethodPoll:
		return s.poll(r), nil
	case mcpevents.MethodStream:
		s.opened <- r
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, nil
}

func (s *eventsServer) methods() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, r := range s.requests {
		out = append(out, r.Method)
	}
	return out
}

// transportClient is an mcp-go client exposing a fixed transport.
type transportClient struct {
	client.MCPClient
	tr transport.Interface
}

func (c *transportClient) GetTransport() transport.Interface { return c.tr }

func newEventsClient(s *eventsServer, streamableHTTP bool) *baseMCPClient {
	return &baseMCPClient{
		connected:                 true,
		client:                    &transportClient{tr: s},
		negotiatedProtocolVersion: mcp.ProtocolVersion20260728,
		serverCapabilities:        mcp.ServerCapabilities{Extensions: map[string]any{api.MCPEventsExtension: map[string]any{"listChanged": true}}},
		streamableHTTP:            streamableHTTP,
	}
}

var regionType = api.MCPEventType{Name: "incident.created", Delivery: []string{"poll", "push"},
	InputSchema: json.RawMessage(`{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Region"}}}`)}

func TestEventsNeedTheDeclaredExtension(t *testing.T) {
	b := newEventsClient(&eventsServer{}, true)
	supported, changed := b.SupportsEvents()
	require.True(t, supported)
	require.True(t, changed)

	b.serverCapabilities = mcp.ServerCapabilities{}
	_, err := b.ListEvents(t.Context())
	require.ErrorIs(t, err, ErrEventsUnsupported)
	_, err = b.PollEventsTyped(t.Context(), api.MCPEventPollRequest{Name: "x"})
	require.ErrorIs(t, err, ErrEventsUnsupported)
	require.ErrorIs(t, b.StreamEvents(t.Context(), api.MCPEventStreamRequest{Name: "x"}, nil), ErrEventsUnsupported)

	b.connected = false
	supported, _ = b.SupportsEvents()
	require.False(t, supported)
}

func TestPollMirrorsParamHeadersAndRetriesAfterAMismatch(t *testing.T) {
	polls := 0
	s := &eventsServer{types: []api.MCPEventType{regionType}, poll: func(r transport.JSONRPCRequest) *transport.JSONRPCResponse {
		polls++
		if polls == 1 {
			return &transport.JSONRPCResponse{ID: r.ID, Error: &mcp.JSONRPCErrorDetails{Code: mcp.HEADER_MISMATCH, Message: "Mcp-Param-Region"}}
		}
		require.Equal(t, "eu", r.Header.Get("Mcp-Param-Region"))
		require.Equal(t, regionType.Name, r.Header.Get(mcp.HeaderName))
		return &transport.JSONRPCResponse{ID: r.ID, Result: []byte(`{"events":[],"cursor":"c1","truncated":false,"hasMore":false,"nextPollMs":2500}`)}
	}}
	b := newEventsClient(s, true)
	result, err := b.PollEventsTyped(t.Context(), api.MCPEventPollRequest{Name: regionType.Name, Arguments: map[string]any{"region": "eu"}})
	require.NoError(t, err)
	require.Equal(t, int64(2500), *result.NextPollMs)
	require.Equal(t, []string{mcpevents.MethodList, mcpevents.MethodPoll, mcpevents.MethodList, mcpevents.MethodPoll}, s.methods(),
		"listed once for the headers, again after the mismatch")

	_, err = b.PollEventsTyped(t.Context(), api.MCPEventPollRequest{Name: regionType.Name, Arguments: map[string]any{"region": "eu"}})
	require.NoError(t, err)
	require.Len(t, s.methods(), 5, "the listing is kept for the connection")

	b.mu.Lock()
	b.clearHandshake()
	b.mu.Unlock()
	require.Nil(t, b.eventTypes.listedFor, "a closed connection's listing is forgotten")
}

func TestListEventsAndTheMapPoll(t *testing.T) {
	s := &eventsServer{types: []api.MCPEventType{regionType}, poll: func(r transport.JSONRPCRequest) *transport.JSONRPCResponse {
		return &transport.JSONRPCResponse{ID: r.ID, Result: []byte(`{"events":[{"eventId":"e","name":"x","timestamp":"t","data":{"n":1}}],"cursor":"c2","truncated":false,"hasMore":false}`)}
	}}
	b := newEventsClient(s, false)
	types, err := b.ListEvents(t.Context())
	require.NoError(t, err)
	require.Equal(t, []api.MCPEventType{regionType}, types)

	result, err := b.PollEvents(t.Context(), "x", nil, "c1")
	require.NoError(t, err)
	require.Equal(t, "c2", result["cursor"])
	require.Equal(t, "e", result["events"].([]any)[0].(map[string]any)["eventId"])
	require.Equal(t, []string{mcpevents.MethodList, mcpevents.MethodPoll}, s.methods(), "stdio mirrors no headers: nothing listed for them")
}

func TestStreamNotificationsReachTheirStreamNotTheHandler(t *testing.T) {
	s := &eventsServer{types: []api.MCPEventType{regionType}, opened: make(chan transport.JSONRPCRequest, 1)}
	b := newEventsClient(s, true)
	var handled []string
	b.onNotification(func(n mcp.JSONRPCNotification) { handled = append(handled, n.Method) })

	sink := &recordingEventSink{active: make(chan api.MCPEventStreamActive, 1)}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- b.StreamEvents(ctx, api.MCPEventStreamRequest{Name: regionType.Name, Arguments: map[string]any{"region": "eu"}}, sink)
	}()
	r := <-s.opened
	require.Equal(t, "eu", r.Header.Get("Mcp-Param-Region"))
	b.dispatchNotification(mcp.JSONRPCNotification{Notification: mcp.Notification{
		Method: mcpevents.NotificationActive,
		Params: mcp.NotificationParams{Meta: map[string]any{mcp.MetaKeySubscriptionID: r.ID.Value()}, AdditionalFields: map[string]any{"cursor": "c0", "heartbeatMs": 1000}},
	}})
	active := <-sink.active
	require.Equal(t, "c0", *active.Cursor)
	b.dispatchNotification(mcp.JSONRPCNotification{Notification: mcp.Notification{Method: "notifications/tools/list_changed"}})
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.Equal(t, []string{"notifications/tools/list_changed"}, handled)
}

type recordingEventSink struct {
	active chan api.MCPEventStreamActive
}

func (s *recordingEventSink) Active(a api.MCPEventStreamActive) error { s.active <- a; return nil }
func (s *recordingEventSink) Event(api.MCPEventOccurrence) error      { return nil }
func (s *recordingEventSink) Heartbeat(*string) error                 { return nil }
func (s *recordingEventSink) Error(api.MCPEventError) error           { return nil }
