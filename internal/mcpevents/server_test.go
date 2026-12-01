package mcpevents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

// fakeService answers with the funcs it holds.
type fakeService struct {
	list   func(context.Context, string) (*api.MCPEventList, error)
	poll   func(context.Context, api.MCPEventPollRequest) (*api.MCPEventPollResult, error)
	stream func(context.Context, api.MCPEventStreamRequest, api.MCPEventStreamSink) error
}

func (f fakeService) ListEvents(ctx context.Context, cursor string) (*api.MCPEventList, error) {
	return f.list(ctx, cursor)
}

func (f fakeService) PollEvents(ctx context.Context, req api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
	return f.poll(ctx, req)
}

func (f fakeService) StreamEvents(ctx context.Context, req api.MCPEventStreamRequest, sink api.MCPEventStreamSink) error {
	return f.stream(ctx, req, sink)
}

// describingService also describes event types.
type describingService struct {
	fakeService
	types map[string]api.MCPEventType
}

func (d describingService) DescribeEvent(_ context.Context, name string) (*api.MCPEventType, bool) {
	et, ok := d.types[name]
	return &et, ok
}

// nextHandler records what the handler passed on.
type nextHandler struct {
	called bool
	body   string
}

func (n *nextHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n.called = true
	if r.Body != nil {
		raw, _ := io.ReadAll(r.Body)
		n.body = string(raw)
	}
	w.WriteHeader(http.StatusTeapot)
}

// eventsRequest is a 2026-07-28 events request with the standard headers.
func eventsRequest(t *testing.T, method string, params map[string]any) *http.Request {
	t.Helper()
	if params == nil {
		params = map[string]any{}
	}
	params["_meta"] = map[string]any{mcp.MetaKeyProtocolVersion: mcp.ProtocolVersion20260728}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
	req.Header.Set(mcp.HeaderMethod, method)
	if name, ok := params["name"].(string); ok {
		req.Header.Set(mcp.HeaderName, name)
	}
	return req
}

// answer is a decoded JSON-RPC answer.
type answer struct {
	ID     json.RawMessage    `json:"id"`
	Result map[string]any     `json:"result"`
	Error  *api.MCPEventError `json:"error"`
}

func serve(t *testing.T, svc Service, req *http.Request) (*httptest.ResponseRecorder, answer, *nextHandler) {
	t.Helper()
	next := &nextHandler{}
	rec := httptest.NewRecorder()
	Handler(next, svc, Options{}).ServeHTTP(rec, req)
	var a answer
	if !next.called && strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &a))
	}
	return rec, a, next
}

func TestHandlerListsAsOneCompleteResult(t *testing.T) {
	svc := fakeService{list: func(_ context.Context, cursor string) (*api.MCPEventList, error) {
		require.Equal(t, "", cursor)
		return &api.MCPEventList{}, nil
	}}
	rec, a, _ := serve(t, svc, eventsRequest(t, MethodList, nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.JSONEq(t, `1`, string(a.ID))
	require.Equal(t, "complete", a.Result["resultType"])
	require.Equal(t, []any{}, a.Result["events"])
}

func TestHandlerPollsAndLeavesOutOccurrenceCursors(t *testing.T) {
	svc := fakeService{poll: func(_ context.Context, req api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
		require.Equal(t, "mail.received", req.Name)
		require.Equal(t, "c1", *req.Cursor)
		require.Equal(t, 2, *req.MaxEvents)
		require.Equal(t, map[string]any{"from": "a"}, req.Arguments)
		c := "c2"
		return &api.MCPEventPollResult{Events: []api.MCPEventOccurrence{{EventID: "e", Name: req.Name, Data: json.RawMessage(`{}`), Cursor: &c}}, Cursor: &c}, nil
	}}
	_, a, _ := serve(t, svc, eventsRequest(t, MethodPoll, map[string]any{"name": "mail.received", "arguments": map[string]any{"from": "a"}, "cursor": "c1", "maxEvents": 2}))
	require.Nil(t, a.Error)
	require.Equal(t, "c2", a.Result["cursor"])
	require.Equal(t, false, a.Result["hasMore"])
	require.NotContains(t, a.Result["events"].([]any)[0], "cursor", "poll carries the cursor at the response level")
}

func TestHandlerRefusals(t *testing.T) {
	failing := fakeService{
		list: func(context.Context, string) (*api.MCPEventList, error) { return nil, errors.New("boom") },
		poll: func(context.Context, api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
			return nil, api.NewMCPEventError(api.MCPEventsForbidden, "Forbidden", map[string]any{"reason": "no"})
		},
	}
	for _, tc := range []struct {
		name   string
		req    func() *http.Request
		code   int
		status int
	}{
		{"internal error", func() *http.Request { return eventsRequest(t, MethodList, nil) }, mcp.INTERNAL_ERROR, http.StatusOK},
		{"service refusal", func() *http.Request { return eventsRequest(t, MethodPoll, map[string]any{"name": "x"}) }, api.MCPEventsForbidden, http.StatusOK},
		{"no name", func() *http.Request { return eventsRequest(t, MethodPoll, map[string]any{}) }, mcp.INVALID_PARAMS, http.StatusBadRequest},
		{"unknown method", func() *http.Request { return eventsRequest(t, "events/replay", nil) }, mcp.METHOD_NOT_FOUND, http.StatusNotFound},
		{"subscribe", func() *http.Request { return eventsRequest(t, MethodSubscribe, map[string]any{"name": "x"}) }, api.MCPEventsUnsupported, http.StatusOK},
		{"unsubscribe", func() *http.Request { return eventsRequest(t, MethodUnsubscribe, map[string]any{"name": "x"}) }, api.MCPEventsUnsupported, http.StatusOK},
		{"method header", func() *http.Request {
			r := eventsRequest(t, MethodList, nil)
			r.Header.Set(mcp.HeaderMethod, MethodPoll)
			return r
		}, mcp.HEADER_MISMATCH, http.StatusBadRequest},
		{"name header", func() *http.Request {
			r := eventsRequest(t, MethodPoll, map[string]any{"name": "x"})
			r.Header.Set(mcp.HeaderName, "y")
			return r
		}, mcp.HEADER_MISMATCH, http.StatusBadRequest},
		{"version header", func() *http.Request {
			r := eventsRequest(t, MethodList, nil)
			r.Header.Set(mcp.HeaderProtocolVersion, "2025-11-25")
			return r
		}, mcp.HEADER_MISMATCH, http.StatusBadRequest},
		{"last event id", func() *http.Request {
			r := eventsRequest(t, MethodList, nil)
			r.Header.Set(mcp.HeaderLastEventID, "1")
			return r
		}, mcp.HEADER_MISMATCH, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, a, next := serve(t, failing, tc.req())
			require.False(t, next.called)
			require.Equal(t, tc.status, rec.Code)
			require.NotNil(t, a.Error)
			require.Equal(t, tc.code, a.Error.Code)
		})
	}
	_, a, _ := serve(t, failing, eventsRequest(t, MethodSubscribe, map[string]any{"name": "x"}))
	require.Equal(t, map[string]any{"feature": "deliveryMode", "value": "webhook"}, a.Error.Data)
}

func TestHandlerChecksParamHeadersOfDescribedEvents(t *testing.T) {
	svc := describingService{
		fakeService: fakeService{poll: func(context.Context, api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
			return &api.MCPEventPollResult{}, nil
		}},
		types: map[string]api.MCPEventType{"x": {Name: "x", InputSchema: json.RawMessage(`{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Region"}}}`)}},
	}
	params := func() map[string]any { return map[string]any{"name": "x", "arguments": map[string]any{"region": "eu"}} }
	_, a, _ := serve(t, svc, eventsRequest(t, MethodPoll, params()))
	require.Equal(t, mcp.HEADER_MISMATCH, a.Error.Code)

	req := eventsRequest(t, MethodPoll, params())
	req.Header.Set("Mcp-Param-Region", "eu")
	_, a, _ = serve(t, svc, req)
	require.Nil(t, a.Error)
	require.Equal(t, "complete", a.Result["resultType"])
}

func TestHandlerPassesOnWhatIsNotAnEventsRequest(t *testing.T) {
	svc := fakeService{}
	legacy := func() *http.Request {
		body := `{"jsonrpc":"2.0","id":1,"method":"events/list","params":{}}`
		r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		return r
	}
	for name, req := range map[string]*http.Request{
		"get":          httptest.NewRequest(http.MethodGet, "/mcp", nil),
		"tools":        httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)),
		"notification": httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"events/list"}`)),
		"legacy":       legacy(),
		"not json":     httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`"events/list`)),
	} {
		t.Run(name, func(t *testing.T) {
			var original string
			if req.Body != nil && req.Method == http.MethodPost {
				raw, _ := io.ReadAll(req.Body)
				original = string(raw)
				req.Body = io.NopCloser(strings.NewReader(original))
			}
			rec, _, next := serve(t, svc, req)
			require.True(t, next.called)
			require.Equal(t, http.StatusTeapot, rec.Code)
			require.Equal(t, original, next.body, "the body reaches the next handler intact")
		})
	}

	big := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"method":"events/list","pad":"`+strings.Repeat("x", 64)+`"}`))
	next := &nextHandler{}
	Handler(next, svc, Options{MaxBodyBytes: 16}).ServeHTTP(httptest.NewRecorder(), big)
	require.True(t, next.called, "a body over the limit is not read further")
	require.Contains(t, next.body, strings.Repeat("x", 64))
}

func TestHandlerRefusesParamsThatAreNotAnObject(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":"a","method":"events/list","params":[1]}`))
	_, a, _ := serve(t, fakeService{}, req)
	require.Equal(t, mcp.INVALID_PARAMS, a.Error.Code)
	require.JSONEq(t, `"a"`, string(a.ID))
}

func TestHeartbeatGrant(t *testing.T) {
	ms := func(v int64) *int64 { return &v }
	var b HeartbeatBounds
	require.Equal(t, 30*time.Second, b.Grant(nil))
	require.Equal(t, 30*time.Second, b.Grant(ms(0)))
	require.Equal(t, time.Second, b.Grant(ms(10)))
	require.Equal(t, 15*time.Second, b.Grant(ms(15000)))
	require.Equal(t, time.Minute, b.Grant(ms(600000)))
}

func TestErrorOfTimeout(t *testing.T) {
	require.Equal(t, "the request timed out", errorOf(context.DeadlineExceeded).Message)
}
