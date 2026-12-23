package oauth

import (
	"context"
	"fmt"

	"github.com/giantswarm/mcp-oauth/security"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
)

// WithClientAssertionKeyEncryptor supplies the OAuth server's encryptor, from
// which muster derives its private_key_jwt client assertion signing keys.
func WithClientAssertionKeyEncryptor(encryptor *security.Encryptor) ManagerOption {
	return func(options *managerOptions) { options.clientAssertionKeyEncryptor = encryptor }
}

// WithIDJAGProvider supplies the Dex client used by muster's own sign-in.
func WithIDJAGProvider(provider config.DexConfig) ManagerOption {
	return func(options *managerOptions) { options.idJAGProvider = &provider }
}

func (m *Manager) resolveIDJAGSource(ctx context.Context, configuration *api.TokenExchangeConfig) (*api.TokenExchangeConfig, error) {
	if err := api.ValidateResolvedIDJAG(&api.MCPServerAuth{Type: api.MCPServerAuthTypeOAuth, TokenExchange: configuration}); err != nil {
		return nil, err
	}
	source := m.idJAGProvider
	if source == nil || source.IssuerURL == "" || source.ClientID == "" || source.ClientSecret == "" {
		return nil, fmt.Errorf("ID-JAG requires muster's own Dex sign-in client")
	}
	if configuration.IDJAG.Issuer == source.IssuerURL {
		return nil, fmt.Errorf("an ID-JAG is exchanged for an access token at the resource authorization server, never back at Dex")
	}
	metadata, err := m.tokenExchanger.idJAGMetadataClient.DiscoverMetadata(withTrustedOrigins(ctx, source.IssuerURL), source.IssuerURL)
	if err != nil || metadata.Issuer != source.IssuerURL {
		return nil, &api.TokenEndpointUnavailableError{Endpoint: source.IssuerURL, Err: fmt.Errorf("ID-JAG source metadata discovery failed")}
	}
	resolved := *configuration
	resolved.IDJAGSource = &api.IDJAGSource{Issuer: source.IssuerURL, TokenEndpoint: metadata.TokenEndpoint, ClientID: source.ClientID, ClientSecret: source.ClientSecret}
	return &resolved, nil
}
