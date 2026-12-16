package egress

import (
	"net/http"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// Traced makes every request on rt a client span, child of the call that
// sent it, with the trace context sent along, and counts it in the
// http.client.request.duration histogram per destination host. Guarded
// transports already instrument requests in mcp-oauth.
func Traced(rt http.RoundTripper) http.RoundTripper {
	return otelhttp.NewTransport(rt)
}
