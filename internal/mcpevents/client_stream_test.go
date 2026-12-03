package mcpevents

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/giantswarm/muster/v5/internal/api"
)

// recordingSink records what a stream delivers. block, when set, holds
// Event until it is closed.
type recordingSink struct {
	mu         sync.Mutex
	active     []api.MCPEventStreamActive
	events     []api.MCPEventOccurrence
	heartbeats []*string
	errors     []api.MCPEventError
	block      chan struct{}
	fail       error
}

func (s *recordingSink) Active(a api.MCPEventStreamActive) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active = append(s.active, a)
	return s.fail
}

func (s *recordingSink) Event(o api.MCPEventOccurrence) error {
	if s.block != nil {
		<-s.block
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, o)
	return s.fail
}

func (s *recordingSink) Heartbeat(cursor *string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heartbeats = append(s.heartbeats, cursor)
	return s.fail
}

func (s *recordingSink) Error(e api.MCPEventError) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errors = append(s.errors, e)
	return s.fail
}

// heldStream is a transport whose events/stream stays open until the test
// answers it.
type heldStream struct {
	*fakeTransport
	started chan transport.JSONRPCRequest
	finish  chan *transport.JSONRPCResponse
}

func newHeldStream() *heldStream {
	h := &heldStream{started: make(chan transport.JSONRPCRequest, 1), finish: make(chan *transport.JSONRPCResponse, 1)}
	h.fakeTransport = &fakeTransport{answer: func(ctx context.Context, r transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
		h.started <- r
		select {
		case res := <-h.finish:
			if res == nil {
				return nil, errors.New("the connection dropped")
			}
			res.ID = r.ID
			return res, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	return h
}

func notification(method string, id any, params map[string]any) mcp.JSONRPCNotification {
	return mcp.JSONRPCNotification{JSONRPC: mcp.JSONRPC_VERSION, Notification: mcp.Notification{
		Method: method,
		Params: mcp.NotificationParams{Meta: map[string]any{mcp.MetaKeySubscriptionID: id}, AdditionalFields: params},
	}}
}

// openStream starts Stream and returns the request it sent and its result.
func openStream(t *testing.T, ctx context.Context, conn Conn, router *Router, held *heldStream, sink *recordingSink, opts StreamOptions) (string, <-chan error) {
	t.Helper()
	cursor := "c0"
	heartbeat := int64(1000)
	done := make(chan error, 1)
	go func() {
		done <- Stream(ctx, conn, router, api.MCPEventStreamRequest{Name: "mail.received", Cursor: &cursor, HeartbeatMs: &heartbeat}, nil, sink, opts)
	}()
	r := <-held.started
	require.Equal(t, MethodStream, r.Method)
	params := r.Params.(map[string]any)
	require.Equal(t, int64(1000), params["heartbeatMs"])
	return r.ID.Value().(string), done
}

func TestStreamDeliversInOrderAndEndsWithTheServersAnswer(t *testing.T) {
	held := newHeldStream()
	router := &Router{}
	sink := &recordingSink{}
	id, done := openStream(t, t.Context(), modernConn(held), router, held, sink, StreamOptions{})

	require.True(t, router.Route(notification(NotificationActive, id, map[string]any{"cursor": "c0", "truncated": false, "heartbeatMs": 1000})))
	require.True(t, router.Route(notification(NotificationEvent, id, map[string]any{"eventId": "e1", "name": "mail.received", "timestamp": "2026-01-01T00:00:00Z", "data": map[string]any{"a": 1}, "cursor": "c1"})))
	require.True(t, router.Route(notification(NotificationError, id, map[string]any{"error": map[string]any{"code": -32603, "message": "upstream 503"}})))
	require.True(t, router.Route(notification(NotificationHeartbeat, id, map[string]any{"cursor": "c1"})))
	held.finish <- &transport.JSONRPCResponse{Result: []byte(`{"resultType":"complete"}`)}
	require.NoError(t, <-done)

	require.Len(t, sink.active, 1)
	require.Equal(t, int64(1000), sink.active[0].HeartbeatMs)
	require.Len(t, sink.events, 1)
	require.Equal(t, "c1", *sink.events[0].Cursor)
	require.Nil(t, sink.events[0].Meta, "the subscription ID is the stream's, not the event's")
	require.Equal(t, "upstream 503", sink.errors[0].Message)
	require.Equal(t, "c1", *sink.heartbeats[0])
	require.False(t, router.Route(notification(NotificationEvent, nil, nil)), "no subscription ID, not a stream's")
	require.True(t, router.Route(notification(NotificationEvent, id, nil)), "an ended stream's notification is taken and dropped")
	require.False(t, router.Route(mcp.JSONRPCNotification{Notification: mcp.Notification{Method: "notifications/tools/list_changed"}}))
}

func TestStreamTerminatedEndsWithItsErrorAndCancelsOnStdio(t *testing.T) {
	held := newHeldStream()
	router := &Router{}
	conn := modernConn(held)
	conn.StreamableHTTP = false
	id, done := openStream(t, t.Context(), conn, router, held, &recordingSink{}, StreamOptions{})
	router.Route(notification(NotificationActive, id, map[string]any{"cursor": nil, "heartbeatMs": 1000}))
	router.Route(notification(NotificationTerminated, id, map[string]any{"error": map[string]any{"code": api.MCPEventsForbidden, "message": "Forbidden", "data": map[string]any{"reason": "revoked"}}}))
	err := <-done
	e, ok := api.AsMCPEventError(err)
	require.True(t, ok)
	require.Equal(t, api.MCPEventsForbidden, e.Code)
	require.Len(t, held.notifications, 1)
	require.Equal(t, string(mcp.MethodNotificationCancelled), held.notifications[0].Method)
	require.Equal(t, id, held.notifications[0].Params.AdditionalFields["requestId"].(mcp.RequestId).Value())
}

func TestStreamRefusedBeforeActive(t *testing.T) {
	held := newHeldStream()
	sink := &recordingSink{}
	_, done := openStream(t, t.Context(), modernConn(held), &Router{}, held, sink, StreamOptions{})
	held.finish <- &transport.JSONRPCResponse{Error: &mcp.JSONRPCErrorDetails{Code: api.MCPEventsNotFound, Message: "unknown event"}}
	e, ok := api.AsMCPEventError(<-done)
	require.True(t, ok)
	require.Equal(t, api.MCPEventsNotFound, e.Code)
	require.Empty(t, sink.active)
	require.Empty(t, held.notifications, "the server answered: nothing to cancel")
}

func TestStreamDroppedConnection(t *testing.T) {
	held := newHeldStream()
	_, done := openStream(t, t.Context(), modernConn(held), &Router{}, held, &recordingSink{}, StreamOptions{})
	held.finish <- nil
	require.ErrorContains(t, <-done, "dropped")
}

func TestStreamDeadAfterThreeQuietHeartbeatIntervals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		held := newHeldStream()
		router := &Router{}
		id, done := openStream(t, t.Context(), modernConn(held), router, held, &recordingSink{}, StreamOptions{})
		start := time.Now()
		router.Route(notification(NotificationActive, id, map[string]any{"cursor": "c0", "heartbeatMs": 1000}))
		require.ErrorIs(t, <-done, ErrStreamDead)
		require.Equal(t, 3*time.Second, time.Since(start))
	})
}

func TestStreamHeartbeatsKeepItAlive(t *testing.T) {
	clk := clocktesting.NewFakeClock(time.Now())
	held := newHeldStream()
	router := &Router{}
	sink := &recordingSink{}
	ctx, cancel := context.WithCancel(t.Context())
	id, done := openStream(t, ctx, modernConn(held), router, held, sink, StreamOptions{Clock: clk})
	router.Route(notification(NotificationActive, id, map[string]any{"cursor": "c0", "heartbeatMs": 1000}))
	require.Eventually(t, clk.HasWaiters, 5*time.Second, time.Millisecond, "the watchdog is armed by the confirmation")
	for i := range 5 {
		clk.Step(2 * time.Second)
		router.Route(notification(NotificationHeartbeat, id, map[string]any{"cursor": "c0"}))
		require.Eventually(t, func() bool {
			sink.mu.Lock()
			defer sink.mu.Unlock()
			return len(sink.heartbeats) == i+1
		}, 5*time.Second, time.Millisecond)
	}
	select {
	case err := <-done:
		t.Fatalf("a stream with heartbeats ended: %v", err)
	default:
	}
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

func TestStreamNotActivatedInTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		held := newHeldStream()
		_, done := openStream(t, t.Context(), modernConn(held), &Router{}, held, &recordingSink{}, StreamOptions{ActivationTimeout: 5 * time.Second})
		require.ErrorIs(t, <-done, ErrNotActivated)
	})
}

func TestStreamCancelledByTheCaller(t *testing.T) {
	held := newHeldStream()
	conn := modernConn(held)
	conn.StreamableHTTP = false
	ctx, cancel := context.WithCancel(t.Context())
	_, done := openStream(t, ctx, conn, &Router{}, held, &recordingSink{}, StreamOptions{})
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.Len(t, held.notifications, 1, "stdio has no request to abort: notifications/cancelled")
}

func TestStreamSinkFailureEndsIt(t *testing.T) {
	held := newHeldStream()
	router := &Router{}
	gone := errors.New("client gone")
	id, done := openStream(t, t.Context(), modernConn(held), router, held, &recordingSink{fail: gone}, StreamOptions{})
	router.Route(notification(NotificationActive, id, map[string]any{"cursor": "c0", "heartbeatMs": 1000}))
	require.ErrorIs(t, <-done, gone)
}

func TestStreamOverrun(t *testing.T) {
	held := newHeldStream()
	router := &Router{}
	sink := &recordingSink{block: make(chan struct{})}
	id, done := openStream(t, t.Context(), modernConn(held), router, held, sink, StreamOptions{})
	for i := range inboxSize + 2 {
		router.Route(notification(NotificationEvent, id, map[string]any{"eventId": fmt.Sprint(i), "data": map[string]any{}}))
	}
	close(sink.block)
	require.ErrorIs(t, <-done, ErrStreamOverrun)
}

func TestRouterKeysNumericSubscriptionIDs(t *testing.T) {
	router := &Router{}
	in := router.open("7")
	require.True(t, router.Route(notification(NotificationHeartbeat, float64(7), map[string]any{"cursor": nil})))
	require.Len(t, in.notifications, 1)
	router.close("7")
}
