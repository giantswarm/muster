package egress

import (
	"net/http"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// traced makes every request on rt a client span, child of the call that
// sent it, with the trace context sent along, and counts it in the
// http.client.request.duration histogram per destination host.
// Platform is traced here; Organization's guarded transport comes from
// mcp-oauth's outbound package, which traces its requests itself.
func traced(rt http.RoundTripper) http.RoundTripper {
	return otelhttp.NewTransport(rt)
}
