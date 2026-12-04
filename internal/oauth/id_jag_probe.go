package oauth

import (
	"context"
	"fmt"

	"github.com/giantswarm/mcp-oauth/providers/oidc"

	"github.com/giantswarm/muster/v5/internal/api"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

func (e *TokenExchanger) probeIDJAG(ctx context.Context, configuration *api.TokenExchangeConfig) error {
	source := configuration.IDJAGSource
	if source == nil {
		return fmt.Errorf("ID-JAG source is not configured")
	}
	probeError := e.Probe(ctx, &api.TokenExchangeConfig{Enabled: true, DexTokenEndpoint: source.TokenEndpoint, ConnectorID: configuration.ConnectorID, ClientID: source.ClientID, ClientSecret: source.ClientSecret})
	if api.ClassifyTokenExchangeError(probeError) != api.TokenExchangeFailureNone {
		return probeError
	}
	key, keyID, err := readIDJAGKey(e.idJAGSigningKeyFile)
	if err != nil {
		return err
	}
	client := e.idJAGHTTPClient
	if client == nil {
		client = processClient()
	}
	metadata, err := pkgoauth.NewClient(pkgoauth.WithHTTPClient(client)).DiscoverMetadata(ctx, configuration.IDJAG.Issuer)
	if err != nil || metadata.Issuer != configuration.IDJAG.Issuer {
		return &api.TokenEndpointUnavailableError{Endpoint: configuration.IDJAG.Issuer, Err: fmt.Errorf("ID-JAG backend metadata discovery failed")}
	}
	_, err = oidc.NewIDJAGClient(oidc.TokenExchangeClientOptions{HTTPClient: client, AllowPrivateIP: e.allowPrivateIP}).Redeem(ctx, oidc.IDJAGRequest{
		Issuer: configuration.IDJAG.Issuer, TokenEndpoint: metadata.TokenEndpoint, Resource: configuration.IDJAG.Resource,
		ClientID: configuration.IDJAG.ClientID, SigningKey: key, KeyID: keyID,
	}, "muster-token-endpoint-probe")
	return err
}
