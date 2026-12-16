package observability

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestPostgresTracerPreservesErrorStatusWithoutErrorDetails(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	tracer := NewPostgresTracer()
	failure := &pgconn.PgError{Code: "23505", Message: "private input"}
	query := pgx.TraceQueryStartData{SQL: "INSERT INTO example VALUES ($1)", Args: []any{"private input"}}
	tracer.TraceQueryEnd(tracer.TraceQueryStart(t.Context(), nil, query), nil, pgx.TraceQueryEndData{Err: failure})
	require.Empty(t, recorder.Ended())

	ctx, parent := provider.Tracer("test").Start(t.Context(), "workflow")
	tracer.TraceQueryEnd(tracer.TraceQueryStart(ctx, nil, query), nil, pgx.TraceQueryEndData{Err: failure})
	parent.End()

	spans := recorder.Ended()
	require.Len(t, spans, 2)
	require.Equal(t, "INSERT", spans[0].Name())
	require.Equal(t, parent.SpanContext().SpanID(), spans[0].Parent().SpanID())
	require.Equal(t, codes.Error, spans[0].Status().Code)
	require.Empty(t, spans[0].Status().Description)
	require.Empty(t, spans[0].Events())
	var sqlState string
	for _, attr := range spans[0].Attributes() {
		require.NotContains(t, attr.Value.String(), "private input")
		require.NotContains(t, attr.Value.String(), query.SQL)
		if attr.Key == "db.response.status_code" {
			sqlState = attr.Value.AsString()
		}
	}
	require.Equal(t, failure.Code, sqlState)
	require.Equal(t, codes.Unset, spans[1].Status().Code)
}
