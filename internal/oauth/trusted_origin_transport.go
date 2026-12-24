package oauth

import (
	"context"
	"net/http"
	"net/url"
	"strings"
)

type trustedOriginsKey struct{}

// withTrustedOrigins names the origins that requests with this context may
// reach at any address. Name only origins the operator chose. For ID-JAG these
// are muster's own Dex and the MCP server: only an MCPServer in muster's
// namespace may use token exchange (api.ValidateServerNamespace).
func withTrustedOrigins(ctx context.Context, origins ...string) context.Context {
	return context.WithValue(ctx, trustedOriginsKey{}, origins)
}

// trustedOriginTransport sends a request to an origin named by
// withTrustedOrigins on platform and any other request on guarded. An
// authorization server's metadata names its token endpoint and may redirect,
// so each request is decided by its own URL.
type trustedOriginTransport struct {
	platform, guarded http.RoundTripper
}

func (t *trustedOriginTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	origins, _ := request.Context().Value(trustedOriginsKey{}).([]string)
	for _, origin := range origins {
		if parsed, err := url.Parse(origin); err == nil && parsed.Host != "" &&
			strings.EqualFold(parsed.Scheme, request.URL.Scheme) && strings.EqualFold(parsed.Host, request.URL.Host) {
			return t.platform.RoundTrip(request)
		}
	}
	return t.guarded.RoundTrip(request)
}
