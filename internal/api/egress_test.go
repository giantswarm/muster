package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/giantswarm/mcp-oauth/outbound"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/egress"
	"github.com/giantswarm/muster/v5/internal/egress/egresstest"
)

// A server outside muster's namespace, and the authorization server behind
// its issuer key, reach a private host only when the installation lists it
// for every namespace or for the server's own namespace (security review
// SR13): the servers of public-agents reach the host listed for
// public-agents, an organization's servers do not, and both reach a host
// listed for every namespace.
func TestTransportsFollowTheNamespaceOfTheServer(t *testing.T) {
	newServer := func() *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	_, scoped := egresstest.RouteFor(t, []string{"public-agents"}, newServer())
	_, plain := egresstest.Route(t, newServer())

	transports := map[string]func(namespace string) http.RoundTripper{
		"server key": func(namespace string) http.RoundTripper {
			return ServerTransport(MCPServerKey(namespace, "connector", "muster"))
		},
		"issuer key": func(namespace string) http.RoundTripper {
			return IssuerTransport(IssuerKey(namespace, "https://issuer.example.com"))
		},
	}
	for name, transportOf := range transports {
		t.Run(name, func(t *testing.T) {
			get := func(namespace, url string) error {
				resp, err := egress.NewClient(transportOf(namespace)).Get(url)
				if err == nil {
					_ = resp.Body.Close()
				}
				return err
			}

			require.NoError(t, get("public-agents", scoped[0]), "the host listed for public-agents")
			require.ErrorIs(t, get("org-a", scoped[0]), outbound.ErrRefusedDestination, "the host listed for public-agents, from org-a")
			require.NoError(t, get("public-agents", plain[0]), "the host listed for every namespace")
			require.NoError(t, get("org-a", plain[0]), "the host listed for every namespace, from org-a")
		})
	}
}
