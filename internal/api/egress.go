package api

import (
	"net/http"

	"github.com/giantswarm/muster/v5/internal/egress"
)

// ServerTransport returns the base HTTP transport for the MCPServer of a
// server key (MCPServerKey): for a server outside muster's namespace the
// guarded transport of its namespace's private hosts (egress.For),
// egress.Platform otherwise.
func ServerTransport(serverKey string) http.RoundTripper {
	namespace, _ := SplitMCPServerKey(serverKey)
	return egress.For(namespace)
}

// IssuerTransport returns the base HTTP transport for the authorization
// server behind an issuer key (IssuerKey): for an organization's key the
// guarded transport of the key's namespace (egress.For).
func IssuerTransport(issuerKey string) http.RoundTripper {
	namespace, _ := SplitIssuerKey(issuerKey)
	return egress.For(namespace)
}
