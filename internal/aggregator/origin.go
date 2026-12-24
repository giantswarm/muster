package aggregator

import (
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// refuseUntrustedOrigins answers 403 Forbidden to a request on an MCP endpoint
// whose Origin header is not allowed: the origin of oauth.server.baseUrl and
// the entries of oauth.server.allowedOrigins, or the request's own host when
// neither is configured. A request without an Origin header passes.
func (a *AggregatorServer) refuseUntrustedOrigins(next http.Handler) http.Handler {
	var allowed []string
	if configuration, ok := a.config.OAuthServer.Config.(config.OAuthServerConfig); ok {
		if base, err := url.Parse(configuration.BaseURL); err == nil && base.Host != "" {
			allowed = append(allowed, base.Scheme+"://"+base.Host)
		}
		for _, origin := range strings.Split(configuration.AllowedOrigins, ",") {
			if strings.TrimSpace(origin) != "" {
				allowed = append(allowed, origin)
			}
		}
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if slices.Contains(actorBearerPaths, request.URL.Path) {
			origins := request.Header.Values("Origin")
			if len(origins) > 0 && !allowedRequestOrigin(request, origins, allowed) {
				logging.Warn("Aggregator", "Refused %s %s: Origin is not allowed; list legitimate browser origins in oauth.server.allowedOrigins", request.Method, request.URL.Path)
				http.Error(writer, "origin is not allowed", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(writer, request)
	})
}

func allowedRequestOrigin(request *http.Request, origins, allowed []string) bool {
	if len(origins) != 1 {
		return false
	}
	origin := canonicalOrigin(origins[0])
	if origin == "" {
		return false
	}
	for _, candidate := range allowed {
		if origin == canonicalOrigin(strings.TrimSpace(candidate)) {
			return true
		}
	}
	if len(allowed) == 0 {
		// The scheme the browser used is unknown behind a proxy that ends TLS.
		return origin == canonicalOrigin("http://"+request.Host) || origin == canonicalOrigin("https://"+request.Host)
	}
	return false
}

func canonicalOrigin(value string) string {
	origin, err := url.Parse(value)
	if err != nil || origin.Host == "" || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.ForceQuery || strings.ContainsAny(value, "#*") || strings.HasSuffix(origin.Host, ":") {
		return ""
	}
	scheme := strings.ToLower(origin.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	port := origin.Port()
	if port == "" {
		port = "80"
		if scheme == "https" {
			port = "443"
		}
	}
	return scheme + "://" + net.JoinHostPort(strings.ToLower(origin.Hostname()), port)
}
