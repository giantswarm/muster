package oauth

import (
	"net/http"

	"github.com/giantswarm/muster/v5/internal/egress"
)

// tracedClient returns a copy of client whose requests are client spans
// (egress.Traced). The token exchange clients mcp-oauth builds dial on its
// own guarded transports, not on egress.Platform, which is traced already.
func tracedClient(client *http.Client) *http.Client {
	traced := *client
	traced.Transport = egress.Traced(client.Transport)
	return &traced
}
