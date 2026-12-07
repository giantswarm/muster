package egress

import (
	"net/http"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/giantswarm/muster/v5/pkg/observability"
)

// Traced makes every request on rt a client span, child of the call that
// sent it, with the trace context sent along, and counts it in the
// http.client.request.duration histogram per destination host. The
// long-lived event stream GET is left out (observability.NotEventStream).
// Platform and Organization are traced already; Traced is for a transport
// muster gets from elsewhere, such as mcp-oauth's guarded clients.
func Traced(rt http.RoundTripper) http.RoundTripper {
	return otelhttp.NewTransport(rt, otelhttp.WithFilter(observability.NotEventStream))
}
