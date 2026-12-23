package oauth

import (
	"context"
	"net/http"
	"net/url"
	"strings"
)

type idJAGOriginsKey struct{}

// withIDJAGOrigins names the origins an ID-JAG acquisition may reach at any
// address: muster's own Dex and the MCP server. The operator chose both,
// because only an MCPServer in muster's namespace may use token exchange
// (api.ValidateServerNamespace).
func withIDJAGOrigins(ctx context.Context, origins ...string) context.Context {
	return context.WithValue(ctx, idJAGOriginsKey{}, origins)
}

// originTransport sends a request to an origin named by withIDJAGOrigins on
// platform and any other request on guarded. A backend's metadata names its
// token endpoint and may redirect, so each request is decided by its own URL.
type originTransport struct {
	platform, guarded http.RoundTripper
}

func (t *originTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	origins, _ := request.Context().Value(idJAGOriginsKey{}).([]string)
	for _, origin := range origins {
		if parsed, err := url.Parse(origin); err == nil && parsed.Host != "" &&
			strings.EqualFold(parsed.Scheme, request.URL.Scheme) && strings.EqualFold(parsed.Host, request.URL.Host) {
			return t.platform.RoundTrip(request)
		}
	}
	return t.guarded.RoundTrip(request)
}
