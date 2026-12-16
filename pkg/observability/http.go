package observability

import (
	"net/http"
	"strings"
)

// NotEventStream reports whether r is anything but the long-lived GET a
// streamable HTTP or SSE client keeps open for server messages. That GET
// lasts as long as the session. The HTTP server excludes it from tracing.
func NotEventStream(r *http.Request) bool {
	return r.Method != http.MethodGet || !strings.Contains(r.Header.Get("Accept"), "text/event-stream")
}
