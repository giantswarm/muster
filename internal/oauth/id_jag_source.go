package oauth

import (
	"context"
	"fmt"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

// WithIDJAGProvider supplies the Dex client used by muster's own sign-in.
func WithIDJAGProvider(provider config.DexConfig) ManagerOption {
	return func(options *managerOptions) { options.idJAGProvider = &provider }
}

func (m *Manager) resolveIDJAGSource(ctx context.Context, configuration *api.TokenExchangeConfig) (*api.TokenExchangeConfig, error) {
	if err := api.ValidateIDJAG(&api.MCPServerAuth{Type: api.MCPServerAuthTypeOAuth, TokenExchange: configuration}); err != nil {
		return nil, err
	}
	source := m.idJAGProvider
	if source == nil || source.IssuerURL == "" || source.ClientID == "" || source.ClientSecret == "" {
		return nil, fmt.Errorf("ID-JAG requires muster's own Dex sign-in client")
	}
	if configuration.IDJAG.Issuer == source.IssuerURL {
		return nil, fmt.Errorf("an ID-JAG is redeemed at the resource authorization server, never back at Dex")
	}
	client := m.tokenExchanger.idJAGHTTPClient
	if client == nil {
		client = processClient()
	}
	metadataClient := pkgoauth.NewClient(pkgoauth.WithHTTPClient(client))
	if m.client != nil {
		metadataClient = m.client.oauthClient
	}
	metadata, err := metadataClient.DiscoverMetadata(ctx, source.IssuerURL)
	if err != nil || metadata.Issuer != source.IssuerURL {
		return nil, &api.TokenEndpointUnavailableError{Endpoint: source.IssuerURL, Err: fmt.Errorf("ID-JAG source metadata discovery failed")}
	}
	resolved := *configuration
	resolved.IDJAGSource = &api.IDJAGSource{Issuer: source.IssuerURL, TokenEndpoint: metadata.TokenEndpoint, ClientID: source.ClientID, ClientSecret: source.ClientSecret}
	return &resolved, nil
}
