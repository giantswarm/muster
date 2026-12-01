package mcpevents

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

// fakeTransport records the requests and notifications sent on it and
// answers requests with answer.
type fakeTransport struct {
	transport.Interface
	mu            sync.Mutex
	requests      []transport.JSONRPCRequest
	notifications []mcp.JSONRPCNotification
	answer        func(context.Context, transport.JSONRPCRequest) (*transport.JSONRPCResponse, error)
}

func (f *fakeTransport) SendRequest(ctx context.Context, r transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	f.mu.Lock()
	f.requests = append(f.requests, r)
	f.mu.Unlock()
	return f.answer(ctx, r)
}

func (f *fakeTransport) SendNotification(_ context.Context, n mcp.JSONRPCNotification) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notifications = append(f.notifications, n)
	return nil
}

func (f *fakeTransport) sent() []transport.JSONRPCRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]transport.JSONRPCRequest(nil), f.requests...)
}

func result(r transport.JSONRPCRequest, v any) *transport.JSONRPCResponse {
	raw, _ := json.Marshal(v)
	return &transport.JSONRPCResponse{JSONRPC: mcp.JSONRPC_VERSION, ID: r.ID, Result: raw}
}

func modernConn(tr transport.Interface) Conn {
	return Conn{Transport: tr, ProtocolVersion: mcp.ProtocolVersion20260728, ClientInfo: mcp.Implementation{Name: "test"}, StreamableHTTP: true}
}

func TestSupportsReadsTheExtensionSettings(t *testing.T) {
	supported, changed := Supports(mcp.ServerCapabilities{})
	require.False(t, supported)
	require.False(t, changed)
	supported, changed = Supports(mcp.ServerCapabilities{Extensions: map[string]any{api.MCPEventsExtension: map[string]any{}}})
	require.True(t, supported)
	require.False(t, changed)
	_, changed = Supports(mcp.ServerCapabilities{Extensions: map[string]any{api.MCPEventsExtension: map[string]any{"listChanged": true}}})
	require.True(t, changed)
}

func TestPollCarriesStandardHeadersMetaAndParamHeaders(t *testing.T) {
	tr := &fakeTransport{answer: func(_ context.Context, r transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
		cursor := "c2"
		next := int64(5000)
		return result(r, api.MCPEventPollResult{Events: []api.MCPEventOccurrence{{EventID: "e1", Name: "mail.received", Data: json.RawMessage(`{"big":12345678901234567890}`)}}, Cursor: &cursor, NextPollMs: &next}), nil
	}}
	et := &api.MCPEventType{Name: "mail.received", Delivery: []string{"poll"}, InputSchema: json.RawMessage(`{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Region"}}}`)}
	cursor := "c1"
	maxEvents := 3
	maxAge := int64(60000)
	res, err := Poll(t.Context(), modernConn(tr), api.MCPEventPollRequest{Name: "mail.received", Arguments: map[string]any{"region": "eu"}, Cursor: &cursor, MaxEvents: &maxEvents, MaxAgeMs: &maxAge}, et)
	require.NoError(t, err)
	require.Equal(t, "c2", *res.Cursor)
	require.Equal(t, int64(5000), *res.NextPollMs)
	require.JSONEq(t, `{"big":12345678901234567890}`, string(res.Events[0].Data), "the payload passes unchanged")

	req := tr.sent()[0]
	require.Equal(t, MethodPoll, req.Method)
	require.Equal(t, MethodPoll, req.Header.Get(mcp.HeaderMethod))
	require.Equal(t, "mail.received", req.Header.Get(mcp.HeaderName))
	require.Equal(t, "eu", req.Header.Get("Mcp-Param-Region"))
	params := req.Params.(map[string]any)
	require.Equal(t, "c1", params["cursor"])
	require.Equal(t, 3, params["maxEvents"])
	require.Equal(t, int64(60000), params["maxAgeMs"])
	meta := params["_meta"].(map[string]any)
	require.Equal(t, mcp.ProtocolVersion20260728, meta[mcp.MetaKeyProtocolVersion])
	capabilities := meta[mcp.MetaKeyClientCapabilities].(mcp.ClientCapabilities)
	require.Contains(t, capabilities.Extensions, api.MCPEventsExtension)
	_, isString := req.ID.Value().(string)
	require.True(t, isString, "string IDs stay apart from mcp-go's numeric ones")
}

func TestRequestEncodesANonASCIIName(t *testing.T) {
	tr := &fakeTransport{answer: func(_ context.Context, r transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
		return result(r, map[string]any{"events": []any{}, "cursor": nil}), nil
	}}
	_, err := Poll(t.Context(), modernConn(tr), api.MCPEventPollRequest{Name: "größe"}, nil)
	require.NoError(t, err)
	header := tr.sent()[0].Header.Get(mcp.HeaderName)
	decoded, ok := mcp.DecodeHeaderValue(header)
	require.True(t, ok)
	require.Equal(t, "größe", decoded)
	require.NotEqual(t, "größe", header)
	require.Equal(t, map[string]any{}, tr.sent()[0].Params.(map[string]any)["arguments"], "absent arguments go as an empty object")
}

func TestLegacyConnectionCarriesNoStandardHeaders(t *testing.T) {
	tr := &fakeTransport{answer: func(_ context.Context, r transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
		return result(r, api.MCPEventList{}), nil
	}}
	_, err := List(t.Context(), Conn{Transport: tr, ProtocolVersion: "2025-11-25"}, "")
	require.NoError(t, err)
	req := tr.sent()[0]
	require.Empty(t, req.Header.Get(mcp.HeaderMethod))
	require.NotContains(t, req.Params.(map[string]any), "_meta")
}

func TestListAllFollowsPagesAndLeavesOutInvalidAnnotations(t *testing.T) {
	pages := map[string]api.MCPEventList{
		"": {Events: []api.MCPEventType{
			{Name: "ok", Delivery: []string{"poll"}},
			{Name: "bad-header", Delivery: []string{"poll"}, InputSchema: json.RawMessage(`{"type":"object","properties":{"filter":{"type":"object","x-mcp-header":"Filter"}}}`)},
		}, NextCursor: "p2"},
		"p2": {Events: []api.MCPEventType{{Name: "second", Delivery: []string{"push"}}, {Name: "no-delivery"}}},
	}
	tr := &fakeTransport{answer: func(_ context.Context, r transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
		cursor, _ := r.Params.(map[string]any)["cursor"].(string)
		return result(r, pages[cursor]), nil
	}}
	types, err := ListAll(t.Context(), modernConn(tr))
	require.NoError(t, err)
	require.Len(t, types, 2)
	require.Equal(t, "ok", types[0].Name)
	require.Equal(t, "second", types[1].Name)
	require.Empty(t, tr.sent()[0].Header.Get(mcp.HeaderName), "events/list carries no Mcp-Name")
}

func TestListAllRefusesARepeatedCursor(t *testing.T) {
	tr := &fakeTransport{answer: func(_ context.Context, r transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
		return result(r, api.MCPEventList{NextCursor: "again"}), nil
	}}
	_, err := ListAll(t.Context(), modernConn(tr))
	require.ErrorContains(t, err, "repeated")
}

func TestErrorAnswersKeepCodeMessageAndData(t *testing.T) {
	tr := &fakeTransport{answer: func(_ context.Context, r transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
		return &transport.JSONRPCResponse{ID: r.ID, Error: &mcp.JSONRPCErrorDetails{Code: api.MCPEventsUnsupported, Message: "no webhooks", Data: map[string]any{"feature": "deliveryMode"}}}, nil
	}}
	_, err := Send(t.Context(), modernConn(tr), MethodSubscribe, map[string]any{"name": "x"})
	e, ok := api.AsMCPEventError(err)
	require.True(t, ok)
	require.Equal(t, api.MCPEventsUnsupported, e.Code)
	require.Equal(t, map[string]any{"feature": "deliveryMode"}, e.Data)
	require.False(t, IsHeaderMismatch(err))
	require.True(t, IsHeaderMismatch(api.NewMCPEventError(mcp.HEADER_MISMATCH, "mismatch", nil)))
	require.True(t, IsHeaderMismatch(mcp.HeaderMismatchError{Header: mcp.HeaderName}))

	failing := &fakeTransport{answer: func(context.Context, transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
		return nil, errors.New("connection refused")
	}}
	_, err = List(t.Context(), modernConn(failing), "")
	require.ErrorContains(t, err, "connection refused")
}

func TestValidateEventType(t *testing.T) {
	require.Error(t, ValidateEventType(api.MCPEventType{Delivery: []string{"poll"}}))
	require.Error(t, ValidateEventType(api.MCPEventType{Name: "x"}))
	require.NoError(t, ValidateEventType(api.MCPEventType{Name: "x", Delivery: []string{"poll"}}))
}
