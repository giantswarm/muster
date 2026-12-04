package aggregator

import (
	"context"
	"net/http"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/giantswarm/muster/v5/internal/api"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
	"github.com/giantswarm/muster/v5/pkg/observability"
)

type forwardedTokenTransport struct {
	base          http.RoundTripper
	authorization bool
	identity      bool
	counter       metric.Int64Counter
	attributes    metric.AddOption
}

func newForwardedTokenTransport(serverName string, auth *api.MCPServerAuth, base http.RoundTripper) http.RoundTripper {
	counter, err := otel.Meter(observability.TracerName).Int64Counter("muster.forwarded_tokens", metric.WithDescription("Outgoing backend requests carrying a forwarded person identity token."), metric.WithUnit("{request}"))
	if err != nil {
		return base
	}
	attributes := metric.WithAttributes(attribute.String(attrDownstreamServer, serverName))
	counter.Add(context.Background(), 0, attributes)
	transport := &forwardedTokenTransport{base: base, counter: counter, attributes: attributes}
	if auth != nil {
		transport.authorization = auth.ForwardToken || (auth.TokenExchange != nil && auth.TokenExchange.Enabled && auth.TokenExchange.IDJAG == nil)
		transport.identity = auth.ForwardsIdentity()
	}
	return transport
}

func (transport *forwardedTokenTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if (transport.authorization && request.Header.Get(pkgoauth.HeaderAuthorization) != "") || (transport.identity && request.Header.Get(pkgoauth.HeaderMusterIDToken) != "") {
		transport.counter.Add(request.Context(), 1, transport.attributes)
	}
	return transport.base.RoundTrip(request)
}

func (a *AggregatorServer) backendTransport(serverName string) http.RoundTripper {
	var auth *api.MCPServerAuth
	if info := registeredServerInfo(a, serverName); info != nil {
		auth = info.AuthConfig
	}
	return newForwardedTokenTransport(serverName, auth, api.ServerTransport(serverName))
}
