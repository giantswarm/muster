package egress

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/giantswarm/muster/v5/pkg/observability"
)

func TestClientRecordsSSELifecycle(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader), sdkmetric.WithView(observability.SecondsHistogramView()))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.WithoutCancel(t.Context()))) })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{}")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		if r.URL.Path == "/truncated" {
			w.Header().Set("Content-Length", "200")
		}
		_, _ = io.WriteString(w, "id: event\ndata: {}\n\n")
		if r.URL.Path == "/hold" {
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}
	}))
	t.Cleanup(server.Close)

	transport := *Platform.(*sseTransport)
	transport.metrics = newSSEMetrics(provider.Meter("test"))
	client := NewClient(&transport)

	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/hold", nil)
	require.NoError(t, err)
	request.Header.Set("Last-Event-ID", "private-event-id")
	held, err := client.Do(request)
	require.NoError(t, err)
	t.Cleanup(func() { _ = held.Body.Close() })

	collect := func() map[string]metricdata.Aggregation {
		t.Helper()
		var result metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(t.Context(), &result))
		metrics := map[string]metricdata.Aggregation{}
		for _, scope := range result.ScopeMetrics {
			for _, metric := range scope.Metrics {
				metrics[metric.Name] = metric.Data
			}
		}
		return metrics
	}
	activeName := "muster.sse.client.active_streams"
	resumeName := "muster.sse.client.resume_requests"
	metrics := collect()
	require.EqualValues(t, 1, metrics[activeName].(metricdata.Sum[int64]).DataPoints[0].Value)
	resumes := metrics[resumeName].(metricdata.Sum[int64]).DataPoints
	require.Len(t, resumes, 1)
	require.EqualValues(t, 1, resumes[0].Value)
	require.Empty(t, resumes[0].Attributes.ToSlice())
	require.NotContains(t, metrics, observability.SSEClientDuration)

	for _, path := range []string{"/json", "/finite"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, nil)
		require.NoError(t, err)
		response, err := client.Do(req)
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, response.Body)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
	}
	require.NoError(t, held.Body.Close())

	request, err = http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/json", nil)
	require.NoError(t, err)
	request.Header.Set("Last-Event-ID", "other-private-event-id")
	nonSSE, err := client.Do(request)
	require.NoError(t, err)
	require.NoError(t, nonSSE.Body.Close())

	request, err = http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/truncated", nil)
	require.NoError(t, err)
	truncated, err := client.Do(request)
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, truncated.Body)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.NoError(t, truncated.Body.Close())

	canceledCtx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	request, err = http.NewRequestWithContext(canceledCtx, http.MethodGet, server.URL+"/hold", nil)
	require.NoError(t, err)
	canceled, err := client.Do(request)
	require.NoError(t, err)
	cancel()
	_, err = io.Copy(io.Discard, canceled.Body)
	require.Error(t, err)
	require.NoError(t, canceled.Body.Close())

	metrics = collect()
	require.EqualValues(t, 2, metrics[resumeName].(metricdata.Sum[int64]).DataPoints[0].Value)
	active := metrics[activeName].(metricdata.Sum[int64]).DataPoints
	require.Len(t, active, 1)
	require.Zero(t, active[0].Value)
	durations := map[string]uint64{}
	for _, point := range metrics[observability.SSEClientDuration].(metricdata.Histogram[float64]).DataPoints {
		value, ok := point.Attributes.Value(attribute.Key("muster.sse.end_reason"))
		require.True(t, ok)
		require.Len(t, point.Attributes.ToSlice(), 1)
		require.Equal(t, float64(28800), point.Bounds[len(point.Bounds)-1])
		durations[value.AsString()] = point.Count
	}
	require.Equal(t, map[string]uint64{"closed": 1, "eof": 1, "read_error": 1, "canceled": 1}, durations)
}
