package valkeyclient

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/giantswarm/muster/v5/internal/config"
)

func recordSpans(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	t.Cleanup(func() { otel.SetTracerProvider(previous) })
	return rec
}

// A command is a child span of the request that sent it, named after the
// command and carrying none of its arguments: the stores write tokens.
func TestNew_CommandIsAChildSpanWithoutArguments(t *testing.T) {
	rec := recordSpans(t)
	srv := miniredis.RunT(t)
	client, err := New(config.ValkeyConfig{URL: srv.Addr(), Tracing: true})
	require.NoError(t, err)
	t.Cleanup(client.Close)

	ctx, parent := otel.Tracer("test").Start(t.Context(), "list_tools")
	require.NoError(t, client.Do(ctx, client.B().Set().Key("session").Value("secret-token").Build()).Error())
	parent.End()

	commands := commandSpans(rec, "SET")
	require.Len(t, commands, 1)
	command := commands[0]
	require.Equal(t, parent.SpanContext().SpanID(), command.Parent().SpanID())
	for _, attr := range command.Attributes() {
		require.NotContains(t, attr.Value.String(), "secret-token", "attribute %s", attr.Key)
	}
}

// A command that does not reach Valkey is a failed span; the ones refused in
// the fail-fast window after it are not sent and add none.
func TestNew_MissedCommandIsAFailedSpan(t *testing.T) {
	rec := recordSpans(t)
	srv := miniredis.RunT(t)
	client, err := New(config.ValkeyConfig{URL: srv.Addr(), Tracing: true})
	require.NoError(t, err)
	t.Cleanup(client.Close)
	srv.Close()

	ctx := context.WithoutCancel(t.Context())
	require.Error(t, client.Do(ctx, client.B().Get().Key("session").Build()).Error())
	missed := commandSpans(rec, "GET")
	require.Len(t, missed, 1)
	require.Equal(t, codes.Error, missed[0].Status().Code)

	require.ErrorIs(t, client.Do(ctx, client.B().Get().Key("session").Build()).Error(), ErrUnavailable)
	require.Len(t, commandSpans(rec, "GET"), 1)
}

// Without Tracing a command is no span: one discovery call sends dozens.
func TestNew_NoCommandSpansByDefault(t *testing.T) {
	rec := recordSpans(t)
	srv := miniredis.RunT(t)
	client, err := New(config.ValkeyConfig{URL: srv.Addr()})
	require.NoError(t, err)
	t.Cleanup(client.Close)

	require.NoError(t, client.Do(t.Context(), client.B().Set().Key("session").Value("v").Build()).Error())
	require.Empty(t, commandSpans(rec, "SET"))
}

func commandSpans(rec *tracetest.SpanRecorder, name string) []sdktrace.ReadOnlySpan {
	var spans []sdktrace.ReadOnlySpan
	for _, span := range rec.Ended() {
		if span.Name() == name {
			spans = append(spans, span)
		}
	}
	return spans
}
