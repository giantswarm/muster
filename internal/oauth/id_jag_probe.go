package oauth

import (
	"context"
	"errors"
	"fmt"

	"github.com/giantswarm/mcp-oauth/providers/oidc"

	"github.com/giantswarm/muster/v5/internal/api"
)

func (e *TokenExchanger) probeIDJAG(ctx context.Context, configuration *api.TokenExchangeConfig) error {
	idp := configuration.IdP
	if idp == nil {
		return fmt.Errorf("ID-JAG IdP authorization server is not resolved")
	}
	signer, keyID, err := e.clientAssertionKey()
	if err != nil {
		return &api.TokenExchangeCredentialsError{Err: err}
	}
	ctx = withIDJAGOrigins(ctx, configuration)
	probeError := e.Probe(ctx, &api.TokenExchangeConfig{Enabled: true, DexTokenEndpoint: idp.TokenEndpoint, ConnectorID: configuration.ConnectorID, ClientID: idp.ClientID, ClientSecret: idp.ClientSecret})
	switch api.ClassifyTokenExchangeError(probeError) {
	case api.TokenExchangeFailureNone:
	case api.TokenExchangeFailureConnector:
		// Without connectorId an ID-JAG request sends no connector_id and Dex
		// reads the connector from the subject token. This probe is a regular
		// exchange, which names no connector, so the refusal shows that Dex answered.
		if configuration.ConnectorID != "" {
			return probeError
		}
	default:
		return probeError
	}
	client := e.idJAGHTTPClient
	clientID, err := e.resolveIDJAGClientID(configuration.IDJAG)
	if err != nil {
		return err
	}
	metadata, err := e.discoverResourceAuthorizationServer(ctx, configuration.IDJAG.Issuer)
	var metadataErr *api.IDJAGMetadataError
	if errors.As(err, &metadataErr) {
		return err
	}
	if err != nil {
		return &api.TokenEndpointUnavailableError{Endpoint: configuration.IDJAG.Issuer, Err: err}
	}
	_, err = oidc.NewIDJAGClient(oidc.TokenExchangeClientOptions{HTTPClient: client, AllowPrivateIP: e.allowPrivateIP}).RequestAccessToken(ctx, oidc.IDJAGRequest{
		Issuer: configuration.IDJAG.Issuer, TokenEndpoint: metadata.TokenEndpoint, Resource: configuration.IDJAG.Resource,
		ClientID: clientID, ClientAssertionSigner: signer, ClientAssertionKeyID: keyID,
	}, "muster-token-endpoint-probe")
	return err
}
