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

// WithSignInDex supplies the Dex client used by muster's own sign-in.
func WithSignInDex(dex config.DexConfig) ManagerOption {
	return func(options *managerOptions) { options.signInDex = &dex }
}

// resolveIdP returns a copy of configuration that names the IdP Authorization
// Server of its ID-JAG and muster's client there.
func (m *Manager) resolveIdP(ctx context.Context, configuration *api.TokenExchangeConfig) (*api.TokenExchangeConfig, error) {
	if err := api.ValidateResolvedIDJAG(&api.MCPServerAuth{Type: api.MCPServerAuthTypeOAuth, TokenExchange: configuration}); err != nil {
		return nil, err
	}
	resolve := m.resolveSignInIdP
	if configuration.ExchangesCallerTokenFirst() {
		resolve = m.resolveExchangeIdP
	}
	idp, err := resolve(ctx, configuration)
	if err != nil {
		return nil, err
	}
	if configuration.IDJAG.Issuer == idp.Issuer || (m.signInDex != nil && configuration.IDJAG.Issuer == m.signInDex.IssuerURL) {
		return nil, fmt.Errorf("an ID-JAG is exchanged for an access token at the resource authorization server, never back at Dex")
	}
	resolved := *configuration
	resolved.IdP = idp
	return &resolved, nil
}

// resolveSignInIdP returns muster's own Dex with its sign-in client.
func (m *Manager) resolveSignInIdP(ctx context.Context, _ *api.TokenExchangeConfig) (*api.IdPAuthorizationServer, error) {
	dex := m.signInDex
	if dex == nil || dex.IssuerURL == "" || dex.ClientID == "" || dex.ClientSecret == "" {
		return nil, fmt.Errorf("ID-JAG requires muster's own Dex sign-in client")
	}
	metadata, err := m.tokenExchanger.idJAGMetadataClient.DiscoverMetadata(withTrustedOrigins(ctx, dex.IssuerURL), dex.IssuerURL)
	if err != nil || metadata.Issuer != dex.IssuerURL {
		return nil, &api.TokenEndpointUnavailableError{Endpoint: dex.IssuerURL, Err: fmt.Errorf("ID-JAG IdP metadata discovery failed")}
	}
	return &api.IdPAuthorizationServer{Issuer: dex.IssuerURL, TokenEndpoint: metadata.TokenEndpoint, ClientID: dex.ClientID, ClientSecret: dex.ClientSecret, IsSignInDex: true}, nil
}

// resolveExchangeIdP returns the Dex and client that exchange the caller's token first.
// Its token endpoint is configured, so nothing is discovered.
func (m *Manager) resolveExchangeIdP(_ context.Context, configuration *api.TokenExchangeConfig) (*api.IdPAuthorizationServer, error) {
	if configuration.ClientID == "" || configuration.ClientSecret == "" {
		return nil, &api.TokenExchangeCredentialsError{Err: fmt.Errorf("an ID-JAG after a token exchange requires the client credentials of that exchange")}
	}
	issuer := GetExpectedIssuer(configuration)
	return &api.IdPAuthorizationServer{
		Issuer: issuer, TokenEndpoint: configuration.DexTokenEndpoint, ClientID: configuration.ClientID, ClientSecret: configuration.ClientSecret,
		IsSignInDex: m.signInDex != nil && m.signInDex.IssuerURL == issuer,
	}, nil
}

// withIDJAGOrigins trusts the MCP server's origin and, when it issues the
// ID-JAG, muster's own Dex. Another Dex stays under the SSRF guard.
func withIDJAGOrigins(ctx context.Context, configuration *api.TokenExchangeConfig) context.Context {
	origins := []string{configuration.IDJAG.Resource}
	if configuration.IdP.IsSignInDex {
		origins = append(origins, configuration.IdP.Issuer)
	}
	return withTrustedOrigins(ctx, origins...)
}
