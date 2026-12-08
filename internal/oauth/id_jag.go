package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/giantswarm/mcp-oauth/providers/dex"
	"github.com/giantswarm/mcp-oauth/providers/oidc"
	"github.com/giantswarm/mcp-oauth/providers/tokencache"
	"github.com/golang-jwt/jwt/v5"

	"github.com/giantswarm/muster/v5/internal/api"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

func validateIDJAGRequest(request *ExchangeRequest) error {
	configuration := request.Config
	if err := api.ValidateIDJAG(&api.MCPServerAuth{Type: api.MCPServerAuthTypeOAuth, TokenExchange: configuration}); err != nil {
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

// idJAGConnectorID is the Dex connector_id of the ID-JAG request: the
// configured one, else the connector Dex encoded in the person's subject. Dex
// refuses any connector other than the one the subject token was issued
// through, so a person signed in through any connector can be served.
func idJAGConnectorID(request *ExchangeRequest) (string, error) {
	if request.Config.ConnectorID != "" {
		return request.Config.ConnectorID, nil
	}
	connectorID, ok := dex.ConnectorFromSubject(request.UserID)
	if !ok {
		return "", fmt.Errorf("ID-JAG needs a Dex connector: the subject names none and the server sets no connectorId")
	}
	return connectorID, nil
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
	connectorID, err := idJAGConnectorID(request)
	if err != nil {
		return nil, err
	}
	clientID, err := e.resolveIDJAGClientID(configuration)
	if err != nil {
		return nil, err
	}
	client := e.idJAGHTTPClient
	metadata, err := e.discoverResourceAuthorizationServer(ctx, configuration.Issuer)
	if err != nil {
		return nil, err
	}
	response, err := oidc.NewIDJAGClient(oidc.TokenExchangeClientOptions{HTTPClient: client, AllowPrivateIP: e.allowPrivateIP}).Exchange(ctx, oidc.IDJAGRequest{
		TokenExchange: oidc.TokenExchangeRequest{
			TokenEndpoint: source.TokenEndpoint, SubjectToken: request.SubjectToken, SubjectTokenType: oidc.TokenTypeIDToken,
			ConnectorID: connectorID, Scope: request.Config.Scopes, ClientID: source.ClientID, ClientSecret: source.ClientSecret,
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
// metadata and requires its issuer to equal the configured one
// (draft-ietf-oauth-identity-assertion-authz-grant-06 section 9.5).
func (e *TokenExchanger) discoverResourceAuthorizationServer(ctx context.Context, issuer string) (*pkgoauth.Metadata, error) {
	metadata, err := e.idJAGMetadataClient.DiscoverMetadata(ctx, issuer)
	if err != nil {
		return nil, fmt.Errorf("ID-JAG backend metadata discovery failed")
	}
	if metadata.Issuer != issuer {
		return nil, fmt.Errorf("ID-JAG metadata issuer must match exactly")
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
