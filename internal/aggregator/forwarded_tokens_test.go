package aggregator

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/giantswarm/muster/v5/internal/api"
)

type forwardingTestTransport func(*http.Request) (*http.Response, error)

func (transport forwardingTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestForwardedTokenCounter(t *testing.T) {
	reader := setupMeter(t)
	for name, configuration := range map[string]struct {
		auth   *api.MCPServerAuth
		header string
		want   int64
	}{
		"forward":   {auth: &api.MCPServerAuth{ForwardToken: true}, header: "Authorization", want: 1},
		"identity":  {auth: &api.MCPServerAuth{Type: "oauth", ForwardIdentity: true, AuthorizationServer: &api.MCPServerAuthAuthorizationServer{Issuer: "https://backend.test"}}, header: "X-Muster-Id-Token", want: 1},
		"exchange":  {auth: &api.MCPServerAuth{TokenExchange: &api.TokenExchangeConfig{Enabled: true}}, header: "Authorization", want: 1},
		"resource":  {auth: &api.MCPServerAuth{TokenExchange: &api.TokenExchangeConfig{Enabled: true, IDJAG: &api.IDJAGConfig{}}}, header: "Authorization"},
		"anonymous": {auth: &api.MCPServerAuth{ForwardToken: true}},
	} {
		transport := forwardingTestTransport(func(request *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("")), Request: request}, nil
		})
		wrapped := newForwardedTokenTransport(name, configuration.auth, transport)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://backend.test/mcp", nil)
		require.NoError(t, err)
		if configuration.header != "" {
			request.Header.Set(configuration.header, "test-credential")
		}
		response, err := wrapped.RoundTrip(request)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		var data metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(t.Context(), &data))
		found := false
		for _, scope := range data.ScopeMetrics {
			for _, measurement := range scope.Metrics {
				if measurement.Name == "muster.forwarded_tokens" {
					sum, ok := measurement.Data.(metricdata.Sum[int64])
					require.True(t, ok)
					for _, point := range sum.DataPoints {
						server, _ := point.Attributes.Value(attrDownstreamServer)
						if server.AsString() == name {
							require.Equal(t, configuration.want, point.Value)
							require.Equal(t, 1, point.Attributes.Len())
							found = true
						}
					}
				}
			}
		}
		require.True(t, found, name)
	}
}
