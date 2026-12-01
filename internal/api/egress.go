package api

import (
	"net/http"

	"github.com/giantswarm/muster/v5/internal/egress"
)

// ServerTransport returns the base HTTP transport for the MCPServer of a
// server key (MCPServerKey): egress.Organization for a server outside
// muster's namespace, egress.Platform otherwise.
func ServerTransport(serverKey string) http.RoundTripper {
	namespace, _ := SplitMCPServerKey(serverKey)
	return egress.For(namespace != "")
}

// IssuerTransport returns the base HTTP transport for the authorization
// server behind an issuer key (IssuerKey): egress.Organization for an
// organization's key.
func IssuerTransport(issuerKey string) http.RoundTripper {
	return egress.For(IsTenantIssuerKey(issuerKey))
}
