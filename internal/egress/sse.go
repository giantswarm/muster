package egress

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/giantswarm/muster/v5/pkg/observability"
)

type sseMetrics struct {
	active   metric.Int64UpDownCounter
	duration metric.Float64Histogram
	resumes  metric.Int64Counter
}

func newSSEMetrics(meter metric.Meter) sseMetrics {
	active, err := meter.Int64UpDownCounter("muster.sse.client.active_streams",
		metric.WithDescription("Active outbound SSE streams."), metric.WithUnit("{stream}"))
	if err != nil {
		otel.Handle(err)
	}
	duration, err := meter.Float64Histogram(observability.SSEClientDuration,
		metric.WithDescription("Time from outbound SSE response headers to the end of the stream."), metric.WithUnit("s"))
	if err != nil {
		otel.Handle(err)
	}
	resumes, err := meter.Int64Counter("muster.sse.client.resume_requests",
		metric.WithDescription("Outbound HTTP GET requests containing an SSE resume cursor."), metric.WithUnit("{request}"))
	if err != nil {
		otel.Handle(err)
	}
	return sseMetrics{active: active, duration: duration, resumes: resumes}
}

var outboundSSE = newSSEMetrics(otel.Meter(observability.TracerName))

type sseTransport struct {
	base    http.RoundTripper
	metrics sseMetrics
}

func (t sseTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	ctx := request.Context()
	if request.Method == http.MethodGet && request.Header.Get("Last-Event-ID") != "" && t.metrics.resumes != nil {
		t.metrics.resumes.Add(ctx, 1)
	}
	response, err := t.base.RoundTrip(request)
	if err != nil || response == nil || response.Body == nil || response.StatusCode < 200 || response.StatusCode >= 300 {
		return response, err
	}
	contentType := response.Header.Get("Content-Type")
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "text/event-stream" {
		return response, nil
	}

	if t.metrics.active != nil {
		t.metrics.active.Add(ctx, 1)
	}
	response.Body = &sseBody{ReadCloser: response.Body, ctx: ctx, started: time.Now(), metrics: t.metrics}
	return response, nil
}

func (t sseTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

type sseBody struct {
	io.ReadCloser
	ctx     context.Context
	started time.Time
	metrics sseMetrics
	end     sync.Once
}

func (b *sseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	switch {
	case err == nil:
	case errors.Is(err, io.EOF):
		b.finish("eof")
	default:
		b.finish("read_error")
	}
	return n, err
}

func (b *sseBody) Close() error {
	b.finish("closed")
	return b.ReadCloser.Close()
}

func (b *sseBody) finish(reason string) {
	b.end.Do(func() {
		if b.ctx.Err() != nil {
			reason = "canceled"
		}
		if b.metrics.active != nil {
			b.metrics.active.Add(b.ctx, -1)
		}
		if b.metrics.duration != nil {
			b.metrics.duration.Record(b.ctx, time.Since(b.started).Seconds(),
				metric.WithAttributes(attribute.String("muster.sse.end_reason", reason)))
		}
	})
}
