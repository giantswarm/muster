package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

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

func (e *TokenExchanger) exchangeIDJAG(ctx context.Context, request *ExchangeRequest) (*ExchangeResult, error) {
	if err := validateIDJAGRequest(request); err != nil {
		return nil, err
	}
	key, keyID, err := readIDJAGKey(e.idJAGSigningKeyFile)
	if err != nil {
		return nil, err
	}
	cacheKey := tokencache.GenerateCacheKey(keyID, "id-jag", tokenExchangeCacheKey(request))
	if !request.ForceRefresh {
		if cached := e.cache.Get(cacheKey); cached != nil {
			return &ExchangeResult{AccessToken: cached.AccessToken, IssuedTokenType: oidc.TokenTypeAccessToken, Scope: cached.Scope, ExpiresAt: cached.ExpiresAt, FromCache: true}, nil
		}
	}
	configuration := request.Config.IDJAG
	source := request.Config.IDJAGSource
	client := e.idJAGHTTPClient
	if client == nil {
		client = processClient()
	}
	metadata, err := pkgoauth.NewClient(pkgoauth.WithHTTPClient(client)).DiscoverMetadata(ctx, configuration.Issuer)
	if err != nil {
		return nil, fmt.Errorf("ID-JAG backend metadata discovery failed")
	}
	if metadata.Issuer != configuration.Issuer {
		return nil, fmt.Errorf("ID-JAG metadata issuer must match exactly")
	}
	response, err := oidc.NewIDJAGClient(oidc.TokenExchangeClientOptions{HTTPClient: client, AllowPrivateIP: e.allowPrivateIP}).Exchange(ctx, oidc.IDJAGRequest{
		TokenExchange: oidc.TokenExchangeRequest{
			TokenEndpoint: source.TokenEndpoint, SubjectToken: request.SubjectToken, SubjectTokenType: oidc.TokenTypeIDToken,
			ConnectorID: request.Config.ConnectorID, Scope: request.Config.Scopes, ClientID: source.ClientID, ClientSecret: source.ClientSecret,
		},
		Issuer: configuration.Issuer, TokenEndpoint: metadata.TokenEndpoint, Resource: configuration.Resource,
		ClientID: configuration.ClientID, SigningKey: key, KeyID: keyID,
	})
	if err != nil {
		return nil, err
	}
	if response.Scope == "" {
		response.Scope = request.Config.Scopes
	}
	e.cache.SetWithScope(cacheKey, response.AccessToken, oidc.TokenTypeAccessToken, response.Scope, response.ExpiresIn)
	return &ExchangeResult{AccessToken: response.AccessToken, IssuedTokenType: oidc.TokenTypeAccessToken, Scope: response.Scope, ExpiresAt: time.Now().Add(time.Duration(response.ExpiresIn) * time.Second)}, nil
}
