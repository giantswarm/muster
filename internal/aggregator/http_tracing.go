package aggregator

import (
	"net/http"

	"github.com/giantswarm/mcp-toolkit/telemetry/tracing"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/giantswarm/muster/v5/pkg/observability"
)

// tracedMux makes every request mux serves an HTTP server span, joined to the
// caller's trace context and named after the matched pattern, which is why it
// wraps the ServeMux itself: a middleware between them would hand the mux a
// copy of the request and the pattern would not reach the span. The
// mcp.<method> spans of the MCP endpoint are its children. Probes and the
// long-lived event stream GET are not traced.
func tracedMux(mux http.Handler) http.Handler {
	return tracing.HTTPHandler(mux, "muster", otelhttp.WithFilter(observability.NotEventStream))
}
