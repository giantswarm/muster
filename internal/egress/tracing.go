package egress

import (
	"net/http"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/giantswarm/muster/v5/pkg/observability"
)

// traced makes every request on rt a client span, child of the call that
// sent it, with the trace context sent along, and counts it in the
// http.client.request.duration histogram per destination host. The
// long-lived event stream GET is left out (observability.NotEventStream).
// Platform is traced here; Organization's guarded transport comes from
// mcp-oauth's outbound package, which traces its requests itself.
func traced(rt http.RoundTripper) http.RoundTripper {
	return otelhttp.NewTransport(rt, otelhttp.WithFilter(observability.NotEventStream))
}
