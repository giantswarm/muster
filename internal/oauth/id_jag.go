package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/giantswarm/mcp-oauth/providers/oidc"
	"github.com/giantswarm/mcp-oauth/providers/tokencache"
	"github.com/giantswarm/mcp-oauth/server"
	"github.com/golang-jwt/jwt/v5"

	"github.com/giantswarm/muster/v5/internal/api"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

func validateIDJAGRequest(request *ExchangeRequest) error {
	configuration := request.Config
	if err := api.ValidateResolvedIDJAG(&api.MCPServerAuth{Type: api.MCPServerAuthTypeOAuth, TokenExchange: configuration}); err != nil {
		return err
	}
	source := configuration.IDJAGSource
	if configuration.Delegation != nil || configuration.ServerName == "" || source == nil || source.ClientID == "" || source.ClientSecret == "" || source.Issuer == "" || source.TokenEndpoint == "" {
		return fmt.Errorf("ID-JAG requires a named server and Dex client credentials; delegation is not supported")
	}
	var claims struct {
		jwt.RegisteredClaims
		AuthorizedParty string          `json:"azp"`
		Actor           json.RawMessage `json:"act"`
	}
	_, _, err := jwt.NewParser().ParseUnverified(request.SubjectToken, &claims)
	clientMatches := claims.AuthorizedParty == source.ClientID || (claims.AuthorizedParty == "" && len(claims.Audience) == 1 && claims.Audience[0] == source.ClientID)
	if err != nil || claims.Issuer != source.Issuer || claims.Subject != request.UserID || !clientMatches || claims.ExpiresAt == nil || !claims.ExpiresAt.After(time.Now()) || len(claims.Actor) != 0 || configuration.IDJAG.Issuer == source.Issuer {
		return fmt.Errorf("ID-JAG requires the person's live ID token issued to the requesting Dex client")
	}
	return nil
}

func (e *TokenExchanger) exchangeIDJAG(ctx context.Context, request *ExchangeRequest) (*ExchangeResult, error) {
	signer, keyID, err := e.clientAssertionKey()
	if err != nil {
		return nil, &api.TokenExchangeCredentialsError{Err: err}
	}
	cacheKey := tokencache.GenerateCacheKey(keyID, "id-jag", tokenExchangeCacheKey(request))
	if !request.ForceRefresh {
		if cached := e.cache.Get(cacheKey); cached != nil {
			return &ExchangeResult{AccessToken: cached.AccessToken, IssuedTokenType: oidc.TokenTypeAccessToken, Scope: cached.Scope, ExpiresAt: cached.ExpiresAt, FromCache: true}, nil
		}
	}
	configuration := request.Config.IDJAG
	source := request.Config.IDJAGSource
	clientID, err := e.resolveIDJAGClientID(configuration)
	if err != nil {
		return nil, err
	}
	client := e.idJAGHTTPClient
	ctx = withTrustedOrigins(ctx, source.Issuer, configuration.Resource)
	metadata, err := e.discoverResourceAuthorizationServer(ctx, configuration.Issuer)
	if err != nil {
		return nil, err
	}
	response, err := oidc.NewIDJAGClient(oidc.TokenExchangeClientOptions{HTTPClient: client, AllowPrivateIP: e.allowPrivateIP}).Exchange(ctx, oidc.IDJAGRequest{
		TokenExchange: oidc.TokenExchangeRequest{
			TokenEndpoint: source.TokenEndpoint, SubjectToken: request.SubjectToken, SubjectTokenType: oidc.TokenTypeIDToken,
			ConnectorID: request.Config.ConnectorID, Scope: request.Config.Scopes, ClientID: source.ClientID, ClientSecret: source.ClientSecret,
		},
		Issuer: configuration.Issuer, TokenEndpoint: metadata.TokenEndpoint, Resource: configuration.Resource,
		ClientID: clientID, ClientAssertionSigner: signer, ClientAssertionKeyID: keyID,
	})
	if err != nil {
		return nil, err
	}
	e.cache.SetWithScope(cacheKey, response.AccessToken, oidc.TokenTypeAccessToken, response.Scope, response.ExpiresIn)
	return &ExchangeResult{AccessToken: response.AccessToken, IssuedTokenType: oidc.TokenTypeAccessToken, Scope: response.Scope, ExpiresAt: time.Now().Add(time.Duration(response.ExpiresIn) * time.Second)}, nil
}

// discoverResourceAuthorizationServer reads the Resource Authorization Server's
// metadata and requires its issuer to be identical to the resolved one
// (draft-ietf-oauth-identity-assertion-authz-grant-06 section 9.5) and its
// grant_types_supported to list the JWT bearer grant the ID-JAG is presented
// with (section 4.4). An absent grant_types_supported means
// authorization_code and implicit only (RFC 8414 section 2). The ID-JAG
// profile in authorization_grant_profiles_supported is a SHOULD (section
// 7.2), so it is not required. Metadata that answers but fails a check is an
// IDJAGMetadataError: every caller's exchange fails the same way.
func (e *TokenExchanger) discoverResourceAuthorizationServer(ctx context.Context, issuer string) (*pkgoauth.Metadata, error) {
	metadata, err := e.idJAGMetadataClient.DiscoverMetadata(ctx, issuer)
	var identityErr *pkgoauth.IssuerIdentityError
	if errors.As(err, &identityErr) {
		return nil, &api.IDJAGMetadataError{Err: err}
	}
	if err != nil {
		return nil, fmt.Errorf("ID-JAG authorization server metadata discovery: %w", err)
	}
	if metadata.Issuer != issuer {
		return nil, &api.IDJAGMetadataError{Err: &pkgoauth.IssuerIdentityError{Requested: issuer, Advertised: metadata.Issuer}}
	}
	if !slices.Contains(metadata.GrantTypesSupported, server.GrantTypeJWTBearer) {
		return nil, &api.IDJAGMetadataError{Err: fmt.Errorf("authorization server %s does not list %s in grant_types_supported", issuer, server.GrantTypeJWTBearer)}
	}
	return metadata, nil
}

// resolveIDJAGClientID returns the MCPServer's client ID, or the URL of muster's
// ID-JAG Client ID Metadata Document when the MCPServer names none.
func (e *TokenExchanger) resolveIDJAGClientID(configuration *api.IDJAGConfig) (string, error) {
	if configuration.ClientID != "" {
		return configuration.ClientID, nil
	}
	if e.idJAGCIMDClientID == "" {
		return "", &api.TokenExchangeCredentialsError{Err: fmt.Errorf("ID-JAG without a clientId requires oauth.mcpClient.publicUrl")}
	}
	return e.idJAGCIMDClientID, nil
}
