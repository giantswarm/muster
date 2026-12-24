package oauth

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/config"
)

// guardedIDJAGFixture is idJAGFixture with the default private-address guard:
// only the platform transport answers for the fixture's Dex and backend.
// respond may replace the platform's answer to a request.
func guardedIDJAGFixture(t *testing.T, respond func(*http.Request) *http.Response) (*TokenExchanger, *ExchangeRequest) {
	t.Helper()
	fixture, request, _ := idJAGFixture(t)
	exchanger := NewTokenExchangerWithOptions(TokenExchangerOptions{ClientAssertionSigner: fixture.clientAssertionSigner})
	transport, ok := exchanger.idJAGHTTPClient.Transport.(*trustedOriginTransport)
	require.True(t, ok)
	transport.platform = idJAGTransport(func(outgoing *http.Request) (*http.Response, error) {
		if respond != nil {
			if response := respond(outgoing); response != nil {
				response.Request = outgoing
				return response, nil
			}
		}
		return fixture.idJAGHTTPClient.Transport.RoundTrip(outgoing)
	})
	return exchanger, request
}

func TestIDJAGReachesDexAndServerOriginAtAnyAddress(t *testing.T) {
	exchanger, request := guardedIDJAGFixture(t, nil)

	manager := &Manager{tokenExchanger: exchanger, idJAGProvider: &config.DexConfig{IssuerURL: "https://dex.test", ClientID: "muster-dex", ClientSecret: "dex-secret"}}
	resolved, err := manager.resolveIDJAGSource(t.Context(), request.Config)
	require.NoError(t, err)
	require.Equal(t, "https://dex.test/token", resolved.IDJAGSource.TokenEndpoint)

	result, err := exchanger.Exchange(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, "backend-token-1", result.AccessToken)
}

func TestIDJAGKeepsGuardForOtherOrigins(t *testing.T) {
	var connections atomic.Int32
	internal := httptest.NewUnstartedServer(http.NotFoundHandler())
	internal.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	internal.StartTLS()
	t.Cleanup(internal.Close)
	_, port, err := net.SplitHostPort(internal.Listener.Addr().String())
	require.NoError(t, err)
	// A hostname, so that the address is refused when it is dialed.
	internalURL := "https://localhost:" + port

	for name, respond := range map[string]func(*http.Request) *http.Response{
		"token endpoint": func(request *http.Request) *http.Response {
			if request.URL.Host != "backend.test" || !strings.Contains(request.URL.Path, ".well-known") {
				return nil
			}
			body := `{"issuer":"https://backend.test","token_endpoint":"` + internalURL + `/token","grant_types_supported":["urn:ietf:params:oauth:grant-type:jwt-bearer"]}`
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
		},
		"metadata redirect": func(request *http.Request) *http.Response {
			if request.URL.Host != "backend.test" {
				return nil
			}
			return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {internalURL + "/metadata"}}, Body: http.NoBody}
		},
	} {
		t.Run(name, func(t *testing.T) {
			exchanger, request := guardedIDJAGFixture(t, func(request *http.Request) *http.Response {
				require.NotEqual(t, "localhost", request.URL.Hostname(), "sent without the guard")
				return respond(request)
			})
			_, err := exchanger.Exchange(t.Context(), request)
			require.Error(t, err)
			require.Zero(t, connections.Load(), "an origin the operator did not choose must be refused before connecting")
		})
	}
}
