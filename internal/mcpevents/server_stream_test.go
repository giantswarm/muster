package mcpevents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/giantswarm/muster/v5/internal/api"
)

// syncRecorder is a ResponseWriter a test reads while the handler writes.
type syncRecorder struct {
	mu      sync.Mutex
	header  http.Header
	status  int
	body    bytes.Buffer
	failing bool
}

func newSyncRecorder() *syncRecorder { return &syncRecorder{header: http.Header{}} }

func (r *syncRecorder) Header() http.Header { return r.header }

func (r *syncRecorder) WriteHeader(status int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status = status
}

func (r *syncRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failing {
		return 0, errors.New("broken pipe")
	}
	return r.body.Write(p)
}

func (r *syncRecorder) Flush() {}

// frames returns the JSON-RPC messages of the SSE frames written so far.
func (r *syncRecorder) frames(t *testing.T) []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []map[string]any
	for _, frame := range strings.Split(strings.TrimSpace(r.body.String()), "\n\n") {
		if frame == "" {
			continue
		}
		lines := strings.Split(frame, "\n")
		require.Equal(t, "event: message", lines[0])
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(lines[1], "data: ")), &m))
		out = append(out, m)
	}
	return out
}

func params(m map[string]any) map[string]any { return m["params"].(map[string]any) }

func subscription(m map[string]any) any {
	if p, ok := m["params"].(map[string]any); ok {
		return p["_meta"].(map[string]any)[mcp.MetaKeySubscriptionID]
	}
	return m["result"].(map[string]any)["_meta"].(map[string]any)[mcp.MetaKeySubscriptionID]
}

func streamRequest(t *testing.T) *http.Request {
	return eventsRequest(t, MethodStream, map[string]any{"name": "mail.received", "cursor": nil, "heartbeatMs": 2000})
}

func TestStreamAnswersWithSSEAndAFinalResult(t *testing.T) {
	cursor := "c1"
	svc := fakeService{stream: func(_ context.Context, req api.MCPEventStreamRequest, sink api.MCPEventStreamSink) error {
		require.Equal(t, int64(2000), *req.HeartbeatMs)
		require.ErrorIs(t, sink.Event(api.MCPEventOccurrence{}), errBeforeActive)
		require.NoError(t, sink.Active(api.MCPEventStreamActive{HeartbeatMs: 2000}))
		require.NoError(t, sink.Event(api.MCPEventOccurrence{EventID: "e1", Name: req.Name, Data: json.RawMessage(`{"n":1}`), Cursor: &cursor, Meta: map[string]any{"com.example/k": "v"}}))
		require.NoError(t, sink.Error(api.MCPEventError{Code: mcp.INTERNAL_ERROR, Message: "upstream 503"}))
		require.NoError(t, sink.Heartbeat(&cursor))
		return nil
	}}
	rec := newSyncRecorder()
	Handler(&nextHandler{}, svc, Options{}).ServeHTTP(rec, streamRequest(t))
	require.Equal(t, http.StatusOK, rec.status)
	require.Equal(t, "text/event-stream", rec.header.Get("Content-Type"))
	frames := rec.frames(t)
	require.Len(t, frames, 5)
	for i, method := range []string{NotificationActive, NotificationEvent, NotificationError, NotificationHeartbeat} {
		require.Equal(t, method, frames[i]["method"])
		require.Equal(t, float64(1), subscription(frames[i]), "every notification carries the request ID")
	}
	require.Equal(t, float64(2000), params(frames[0])["heartbeatMs"])
	require.Nil(t, params(frames[0])["cursor"])
	require.Equal(t, "c1", params(frames[1])["cursor"])
	require.Equal(t, "v", params(frames[1])["_meta"].(map[string]any)["com.example/k"])
	require.Equal(t, "upstream 503", params(frames[2])["error"].(map[string]any)["message"])
	final := frames[4]
	require.Equal(t, float64(1), final["id"])
	require.Equal(t, "complete", final["result"].(map[string]any)["resultType"])
	require.Equal(t, float64(1), subscription(final))
}

func TestStreamFailureAfterActiveTerminates(t *testing.T) {
	svc := fakeService{stream: func(_ context.Context, _ api.MCPEventStreamRequest, sink api.MCPEventStreamSink) error {
		require.NoError(t, sink.Active(api.MCPEventStreamActive{}))
		return api.NewMCPEventError(api.MCPEventsNotFound, "NotFound", map[string]any{"kind": "event"})
	}}
	rec := newSyncRecorder()
	Handler(&nextHandler{}, svc, Options{}).ServeHTTP(rec, streamRequest(t))
	frames := rec.frames(t)
	require.Len(t, frames, 3)
	require.Equal(t, float64(30000), params(frames[0])["heartbeatMs"], "no grant from the source: the default")
	require.Equal(t, NotificationTerminated, frames[1]["method"])
	require.Equal(t, float64(api.MCPEventsNotFound), params(frames[1])["error"].(map[string]any)["code"])
	require.Contains(t, frames[2], "result")
}

func TestStreamRefusedBeforeActiveIsAJSONAnswer(t *testing.T) {
	for _, err := range []error{api.NewMCPEventError(api.MCPEventsForbidden, "Forbidden", nil), nil} {
		svc := fakeService{stream: func(context.Context, api.MCPEventStreamRequest, api.MCPEventStreamSink) error { return err }}
		_, a, _ := serve(t, svc, streamRequest(t))
		require.NotNil(t, a.Error)
		if err != nil {
			require.Equal(t, api.MCPEventsForbidden, a.Error.Code)
		}
	}
}

func TestStreamToAClientThatWentAwayWritesNothingMore(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	svc := fakeService{stream: func(_ context.Context, _ api.MCPEventStreamRequest, sink api.MCPEventStreamSink) error {
		require.NoError(t, sink.Active(api.MCPEventStreamActive{}))
		cancel()
		return context.Canceled
	}}
	rec := newSyncRecorder()
	Handler(&nextHandler{}, svc, Options{}).ServeHTTP(rec, streamRequest(t).WithContext(ctx))
	require.Len(t, rec.frames(t), 1, "no terminated, no final result")
}

func TestStreamWriteFailureEndsTheServicesStream(t *testing.T) {
	rec := newSyncRecorder()
	svc := fakeService{stream: func(ctx context.Context, _ api.MCPEventStreamRequest, sink api.MCPEventStreamSink) error {
		require.NoError(t, sink.Active(api.MCPEventStreamActive{}))
		rec.mu.Lock()
		rec.failing = true
		rec.mu.Unlock()
		require.Error(t, sink.Heartbeat(nil))
		require.Error(t, ctx.Err(), "the service's context ends with the client")
		require.Error(t, sink.Event(api.MCPEventOccurrence{}))
		require.Error(t, sink.Active(api.MCPEventStreamActive{}))
		return ctx.Err()
	}}
	Handler(&nextHandler{}, svc, Options{}).ServeHTTP(rec, streamRequest(t))
	require.Len(t, rec.frames(t), 1)
}

func TestStreamHeartbeatsWhileNothingHappens(t *testing.T) {
	clk := clocktesting.NewFakeClock(time.Now())
	ctx, cancel := context.WithCancel(t.Context())
	cursor := "c7"
	active := make(chan struct{})
	svc := fakeService{stream: func(ctx context.Context, _ api.MCPEventStreamRequest, sink api.MCPEventStreamSink) error {
		require.NoError(t, sink.Active(api.MCPEventStreamActive{Cursor: &cursor, HeartbeatMs: 2000}))
		close(active)
		<-ctx.Done()
		return ctx.Err()
	}}
	rec := newSyncRecorder()
	done := make(chan struct{})
	go func() {
		Handler(&nextHandler{}, svc, Options{Clock: clk}).ServeHTTP(rec, streamRequest(t).WithContext(ctx))
		close(done)
	}()
	<-active
	for beats := 1; beats <= 3; beats++ {
		require.Eventually(t, clk.HasWaiters, 5*time.Second, time.Millisecond)
		clk.Step(2 * time.Second)
		require.Eventually(t, func() bool { return len(rec.frames(t)) == beats+1 }, 5*time.Second, time.Millisecond)
	}
	frames := rec.frames(t)
	require.Equal(t, NotificationHeartbeat, frames[3]["method"])
	require.Equal(t, "c7", params(frames[3])["cursor"], "the heartbeat carries the last cursor")
	cancel()
	<-done
}
