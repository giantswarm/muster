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
	idp := configuration.IdP
	if configuration.Delegation != nil || configuration.ServerName == "" || idp == nil || idp.ClientID == "" || idp.ClientSecret == "" || idp.Issuer == "" || idp.TokenEndpoint == "" {
		return fmt.Errorf("ID-JAG requires a named server and Dex client credentials; delegation is not supported")
	}
	claims, err := parseIdentityAssertion(request.SubjectToken)
	if err != nil || claims.Subject != request.UserID || !claims.isLive() || claims.isDelegated() || configuration.IDJAG.Issuer == idp.Issuer {
		return errIdentityAssertion
	}
	if !configuration.ExchangesCallerTokenFirst() && !claims.issuedTo(idp) {
		return errIdentityAssertion
	}
	return nil
}

var errIdentityAssertion = errors.New("ID-JAG requires the person's own live ID token, issued to the client that requests it unless it is exchanged first")

// identityAssertionClaims are the claims, read without verification, that decide
// whether the IdP would accept an ID token as the identity assertion of an
// ID-JAG request (draft-ietf-oauth-identity-assertion-authz-grant-06 section 4.3).
type identityAssertionClaims struct {
	jwt.RegisteredClaims
	AuthorizedParty string          `json:"azp"`
	Actor           json.RawMessage `json:"act"`
}

func parseIdentityAssertion(token string) (*identityAssertionClaims, error) {
	claims := &identityAssertionClaims{}
	_, _, err := jwt.NewParser().ParseUnverified(token, claims)
	return claims, err
}

func (c *identityAssertionClaims) isLive() bool {
	return c.ExpiresAt != nil && c.ExpiresAt.After(time.Now())
}

func (c *identityAssertionClaims) isDelegated() bool { return len(c.Actor) != 0 }

func (c *identityAssertionClaims) issuedTo(idp *api.IdPAuthorizationServer) bool {
	clientMatches := c.AuthorizedParty == idp.ClientID || (c.AuthorizedParty == "" && len(c.Audience) == 1 && c.Audience[0] == idp.ClientID)
	return clientMatches && c.Issuer == idp.Issuer
}

// identityAssertion returns the ID token to request the ID-JAG with and the
// connector_id to send. After an exchange that is the exchanged token, whose
// connector Dex reads from the token itself.
func (e *TokenExchanger) identityAssertion(ctx context.Context, request *ExchangeRequest) (token, connectorID string, err error) {
	if !request.Config.ExchangesCallerTokenFirst() {
		return request.SubjectToken, request.Config.ConnectorID, nil
	}
	// Scopes name backend permissions; the exchange asks for the identity scopes.
	configuration := *request.Config
	configuration.IDJAG, configuration.IdP, configuration.Scopes = nil, nil, ""
	exchange := *request
	exchange.Config = &configuration
	if request.ForceRefresh {
		e.ClearCache(&exchange)
	}
	result, err := e.Exchange(ctx, &exchange)
	if err != nil {
		return "", "", err
	}
	claims, err := parseIdentityAssertion(result.AccessToken)
	if err != nil || !claims.isLive() || claims.isDelegated() || !claims.issuedTo(request.Config.IdP) {
		return "", "", fmt.Errorf("the token exchange before the ID-JAG returned no live ID token issued to its client")
	}
	return result.AccessToken, "", nil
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
	idp := request.Config.IdP
	clientID, err := e.resolveIDJAGClientID(configuration)
	if err != nil {
		return nil, err
	}
	client := e.idJAGHTTPClient
	ctx = withIDJAGOrigins(ctx, request.Config)
	metadata, err := e.discoverResourceAuthorizationServer(ctx, configuration.Issuer)
	if err != nil {
		return nil, err
	}
	subjectToken, connectorID, err := e.identityAssertion(ctx, request)
	if err != nil {
		return nil, err
	}
	response, err := oidc.NewIDJAGClient(oidc.TokenExchangeClientOptions{HTTPClient: client, AllowPrivateIP: e.allowPrivateIP}).Exchange(ctx, oidc.IDJAGRequest{
		TokenExchange: oidc.TokenExchangeRequest{
			TokenEndpoint: idp.TokenEndpoint, SubjectToken: subjectToken, SubjectTokenType: oidc.TokenTypeIDToken,
			ConnectorID: connectorID, Scope: request.Config.Scopes, ClientID: idp.ClientID, ClientSecret: idp.ClientSecret,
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
