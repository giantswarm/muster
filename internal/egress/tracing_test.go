package egress

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func recordSpans(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})
	return rec
}

// A request on Platform is a client span, child of the call that sent it,
// and the destination receives that span as its parent.
func TestPlatform_RequestIsAChildClientSpanAndCarriesTraceparent(t *testing.T) {
	rec := recordSpans(t)
	var traceparent string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		traceparent = r.Header.Get("Traceparent")
	}))
	t.Cleanup(ts.Close)

	ctx, parent := otel.Tracer("test").Start(t.Context(), "list_tools")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/token", nil)
	require.NoError(t, err)
	resp, err := NewClient(Platform).Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	parent.End()

	var client sdktrace.ReadOnlySpan
	for _, span := range rec.Ended() {
		if span.SpanKind() == trace.SpanKindClient {
			client = span
		}
	}
	require.NotNil(t, client, "no client span")
	require.Equal(t, parent.SpanContext().SpanID(), client.Parent().SpanID())
	require.Contains(t, traceparent, client.SpanContext().SpanID().String())
}

func TestPlatformRecordsTheEventStream(t *testing.T) {
	rec := recordSpans(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: message\ndata: {}\n\n"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(ts.Close)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/mcp", nil)
	require.NoError(t, err)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := NewClient(Platform).Do(req)
	require.NoError(t, err)
	require.Empty(t, rec.Ended())
	require.NoError(t, resp.Body.Close())

	require.Len(t, rec.Ended(), 1)
}

func TestGuardedTransportRecordsOneClientSpan(t *testing.T) {
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("https_proxy", "")
	recorder := recordSpans(t)
	transports, err := New(Options{})
	require.NoError(t, err)

	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://127.0.0.1:1/mcp", nil)
	require.NoError(t, err)
	request.Header.Set("Accept", "text/event-stream")
	_, err = NewClient(transports.guardedFor("")).Do(request)
	require.Error(t, err)
	require.Len(t, recorder.Ended(), 1)
	require.Equal(t, trace.SpanKindClient, recorder.Ended()[0].SpanKind())
}
