package observability

import (
	"net/http"
	"strings"
)

// NotEventStream reports whether r is anything but the long-lived GET a
// streamable HTTP or SSE client keeps open for server messages. That GET
// lasts as long as the session, so an HTTP span of it would too; the
// otelhttp handler and transports take it as their filter.
func NotEventStream(r *http.Request) bool {
	return r.Method != http.MethodGet || !strings.Contains(r.Header.Get("Accept"), "text/event-stream")
}
