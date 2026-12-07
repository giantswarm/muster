package aggregator

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// A tools/call over streamable HTTP nests three deep: the caller's span, the
// HTTP server span named after the route, and the mcp.tools/call span. An
// mcp-go header propagator would make the last two siblings.
func TestTracedMux_MCPSpanIsChildOfHTTPSpanIsChildOfCaller(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})

	srv := server.NewMCPServer("muster-aggregator-test", "test", mcpServerOptions()...)
	srv.AddTool(mcp.Tool{Name: testToolName}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	mux := http.NewServeMux()
	mux.Handle("/mcp", server.NewStreamableHTTPServer(srv))
	ts := httptest.NewServer(tracedMux(mux))
	t.Cleanup(ts.Close)

	const callerTrace, callerSpan = "0af7651916cd43dd8448eb211c80319c", "b7ad6b7169203331"
	post := func(body, session string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Traceparent", "00-"+callerTrace+"-"+callerSpan+"-01")
		if session != "" {
			req.Header.Set("Mcp-Session-Id", session)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode)
		return resp
	}
	init := post(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":%q,"clientInfo":{"name":"t","version":"1"},"capabilities":{}}}`,
		mcp.LATEST_PROTOCOL_VERSION), "")
	post(fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":%q,"arguments":{}}}`, testToolName),
		init.Header.Get("Mcp-Session-Id"))

	var call sdktrace.ReadOnlySpan
	for _, span := range rec.Ended() {
		if span.Name() == "mcp.tools/call" {
			call = span
		}
	}
	require.NotNil(t, call, "no mcp.tools/call span")
	var httpSpan sdktrace.ReadOnlySpan
	for _, span := range rec.Ended() {
		if span.SpanContext().SpanID() == call.Parent().SpanID() {
			httpSpan = span
		}
	}
	require.NotNil(t, httpSpan, "mcp.tools/call has no recorded parent")
	require.Equal(t, "POST /mcp", httpSpan.Name())
	require.Equal(t, callerTrace, httpSpan.SpanContext().TraceID().String())
	require.Equal(t, callerSpan, httpSpan.Parent().SpanID().String())
}

func TestTracedMux_SkipsTheEventStream(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	prevTP := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	t.Cleanup(func() { otel.SetTracerProvider(prevTP) })

	handler := tracedMux(http.NotFoundHandler())
	req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	req.Header.Set("Accept", "text/event-stream")
	handler.ServeHTTP(httptest.NewRecorder(), req)

	require.Empty(t, rec.Ended())
}
