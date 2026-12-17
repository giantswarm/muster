package observability

import (
	"context"
	"errors"
	"fmt"

	"github.com/exaring/otelpgx"
	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// NewPostgresTracer records database operations without SQL or raw errors.
func NewPostgresTracer() *otelpgx.Tracer {
	return otelpgx.NewTracer(
		otelpgx.WithTracerProvider(postgresTracerProvider{otel.GetTracerProvider()}),
		otelpgx.WithDisableSQLStatementInAttributes(),
		otelpgx.WithDisableConnectionDetailsInAttributes(),
	)
}

type postgresTracerProvider struct {
	trace.TracerProvider
}

func (p postgresTracerProvider) Tracer(name string, options ...trace.TracerOption) trace.Tracer {
	return postgresTracer{p.TracerProvider.Tracer(name, options...)}
}

type postgresTracer struct {
	trace.Tracer
}

func (t postgresTracer) Start(ctx context.Context, name string, options ...trace.SpanStartOption) (context.Context, trace.Span) {
	ctx, span := t.Tracer.Start(ctx, name, options...)
	safeSpan := postgresSpan{span}
	return trace.ContextWithSpan(ctx, safeSpan), safeSpan
}

type postgresSpan struct {
	trace.Span
}

// Database error messages can include SQL, parameter values or connection details.
func (s postgresSpan) RecordError(err error, _ ...trace.EventOption) {
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) {
		s.SetAttributes(attribute.String("db.response.status_code", pgError.Code), attribute.String("error.type", pgError.Code))
		return
	}
	s.SetAttributes(attribute.String("error.type", fmt.Sprintf("%T", err)))
}

func (s postgresSpan) SetStatus(code codes.Code, _ string) {
	s.Span.SetStatus(code, "")
}
