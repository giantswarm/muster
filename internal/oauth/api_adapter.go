package oauth

import (
	"context"
	"fmt"
	"net/http"
	"time"

	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"

	"github.com/giantswarm/muster/v5/internal/api"
)

// Adapter implements api.OAuthHandler by wrapping the OAuth Manager.
// This follows the service locator pattern where packages communicate
// through interfaces defined in the api package.
type Adapter struct {
	manager *Manager
}

// NewAdapter creates a new OAuth API adapter wrapping the given manager.
func NewAdapter(manager *Manager) *Adapter {
	return &Adapter{
		manager: manager,
	}
}

// Register registers this adapter with the API layer.
func (a *Adapter) Register() {
	api.RegisterOAuthHandler(a)
}

// IsEnabled returns whether OAuth proxy functionality is active.
func (a *Adapter) IsEnabled() bool {
	return a.manager.IsEnabled()
}

// tokenToAPIToken converts a pkgoauth.Token to an api.OAuthToken.
// Returns nil if the input token is nil.
// This function includes basic token fields; use fullTokenToAPIToken to include IDToken.
func tokenToAPIToken(token *pkgoauth.Token) *api.OAuthToken {
	if token == nil {
		return nil
	}
	return &api.OAuthToken{
		AccessToken:  token.AccessToken,
		TokenType:    token.TokenType,
		RefreshToken: token.RefreshToken,
		ExpiresAt:    token.ExpiresAt,
		Scope:        token.Scope,
		Issuer:       token.Issuer,
		Resource:     token.Resource,
	}
}

// fullTokenToAPIToken converts a pkgoauth.Token to an api.OAuthToken including the IDToken.
// Returns nil if the input token is nil.
// This is used for SSO token forwarding where the ID token is required.
func fullTokenToAPIToken(token *pkgoauth.Token) *api.OAuthToken {
	if token == nil {
		return nil
	}
	return &api.OAuthToken{
		AccessToken:  token.AccessToken,
		TokenType:    token.TokenType,
		RefreshToken: token.RefreshToken,
		ExpiresAt:    token.ExpiresAt,
		Scope:        token.Scope,
		IDToken:      token.IDToken,
		Issuer:       token.Issuer,
		Resource:     token.Resource,
	}
}

// apiTokenToPkgToken converts an api.OAuthToken back to a pkgoauth.Token.
// Returns nil if the input token is nil.
func apiTokenToPkgToken(token *api.OAuthToken) *pkgoauth.Token {
	if token == nil {
		return nil
	}
	return &pkgoauth.Token{
		AccessToken:  token.AccessToken,
		TokenType:    token.TokenType,
		RefreshToken: token.RefreshToken,
		ExpiresAt:    token.ExpiresAt,
		Scope:        token.Scope,
		IDToken:      token.IDToken,
		Issuer:       token.Issuer,
		Resource:     token.Resource,
	}
}

// GetToken retrieves a valid token for the given session and server.
func (a *Adapter) GetToken(sessionID, serverName string) *api.OAuthToken {
	return tokenToAPIToken(a.manager.GetToken(sessionID, serverName))
}

// GetTokenByIssuer retrieves a valid token for the given session and issuer.
func (a *Adapter) GetTokenByIssuer(sessionID, issuer string) *api.OAuthToken {
	return tokenToAPIToken(a.manager.GetTokenByIssuer(sessionID, issuer))
}

// GetFullTokenByIssuer retrieves the full token (including ID token if available)
// for the given session and issuer. Returns nil if no valid token exists.
func (a *Adapter) GetFullTokenByIssuer(sessionID, issuer string) *api.OAuthToken {
	token := a.manager.GetTokenByIssuer(sessionID, issuer)
	return fullTokenToAPIToken(token)
}

// FindTokenWithIDToken searches for any token in the session that has an ID token.
// This is used as a fallback when the muster issuer is not explicitly configured.
func (a *Adapter) FindTokenWithIDToken(sessionID string) *api.OAuthToken {
	if a.manager == nil || a.manager.client == nil || a.manager.client.tokenStore == nil {
		return nil
	}

	allTokens := a.manager.client.tokenStore.GetAllForSession(sessionID)
	for _, token := range allTokens {
		// A token of a server outside muster's namespace never stands in
		// for muster's own login: its issuer is the tenant's choice.
		if token != nil && token.IDToken != "" && !api.IsTenantIssuerKey(token.Issuer) {
			return fullTokenToAPIToken(token)
		}
	}
	return nil
}

// StoreToken persists a token for the given session and issuer.
func (a *Adapter) StoreToken(sessionID, userID, issuer string, token *api.OAuthToken) {
	a.manager.StoreToken(sessionID, userID, issuer, apiTokenToPkgToken(token))
}

// ClearTokenByIssuer removes all tokens for a given session and issuer.
func (a *Adapter) ClearTokenByIssuer(sessionID, issuer string) {
	a.manager.ClearTokenByIssuer(sessionID, issuer)
}

// PinIssuer implements api.IssuerPinner.
func (a *Adapter) PinIssuer(issuer string, pin api.IssuerPin) {
	var metadata *pkgoauth.Metadata
	if pin.AuthorizationEndpoint != "" && pin.TokenEndpoint != "" {
		metadata = &pkgoauth.Metadata{
			Issuer:                 api.IssuerURL(issuer),
			AuthorizationEndpoint:  pin.AuthorizationEndpoint,
			TokenEndpoint:          pin.TokenEndpoint,
			ResponseTypesSupported: []string{"code"},
			GrantTypesSupported:    []string{"authorization_code", "refresh_token"},
		}
	}
	a.manager.PinIssuer(issuer, IssuerPin{
		DescriptionKey:     pin.DescriptionKey,
		ClientID:           pin.ClientID,
		ClientSecret:       pin.ClientSecret,
		SubjectScoped:      pin.SubjectScoped,
		ExpectedIssuer:     pin.ExpectedIssuer,
		RevocationEndpoint: pin.RevocationEndpoint,
	}, metadata)
}

// LoginIDTokenScope is the scope the session's login ID token is filed under
// in the token store (see api.LoginTokenMirror): a scope token no
// authorization server grants, so the entry never shares a key with a proxy
// grant from the same issuer.
const LoginIDTokenScope = "urn:muster:login-id-token" //nolint:gosec // G101: a scope token that names a slot, not a credential

// StoreLoginIDToken implements api.LoginTokenMirror. A login of a person
// (userID set) is also indexed by its token, so a bind request bearing it
// names the session; an actor session's copy of a login is not, whoever it
// is filed for. A forwarded session never takes the record from a login
// family that filed the same token. A delegated token (one carrying act) is
// never a login: it is neither filed nor indexed.
func (a *Adapter) StoreLoginIDToken(sessionID, userID, issuer, idToken string, expiresAt time.Time) {
	if delegated, err := pkgoauth.HasActor(idToken); err == nil && delegated {
		return
	}
	a.manager.StoreToken(sessionID, userID, issuer, &pkgoauth.Token{
		IDToken:   idToken,
		ExpiresAt: expiresAt,
		Scope:     LoginIDTokenScope,
		Issuer:    issuer,
	})
	if userID == "" || idToken == "" || api.IsActorSession(sessionID) || a.manager.client == nil || a.manager.client.tokenStore == nil {
		return
	}
	a.manager.client.tokenStore.IndexLoginIDToken(LoginIDTokenDigest(idToken), sessionID, expiresAt, api.IsForwardedSession(sessionID))
}

// LoginSessionForIDToken implements api.PinnedLoginMirror.
func (a *Adapter) LoginSessionForIDToken(idToken string) string {
	if idToken == "" || a.manager == nil || a.manager.client == nil || a.manager.client.tokenStore == nil {
		return ""
	}
	return a.manager.client.tokenStore.LoginIDTokenSession(LoginIDTokenDigest(idToken))
}

// ClearLoginIDToken implements api.PinnedLoginMirror.
func (a *Adapter) ClearLoginIDToken(sessionID, issuer string) {
	if a.manager == nil || a.manager.client == nil || a.manager.client.tokenStore == nil {
		return
	}
	a.manager.client.tokenStore.Delete(TokenKey{SessionID: sessionID, Issuer: issuer, Scope: LoginIDTokenScope})
}

// LoginIDToken implements api.LoginTokenMirror.
func (a *Adapter) LoginIDToken(sessionID, issuer string) *api.OAuthToken {
	if a.manager == nil || a.manager.client == nil || a.manager.client.tokenStore == nil {
		return nil
	}
	return fullTokenToAPIToken(a.manager.client.tokenStore.Get(TokenKey{
		SessionID: sessionID,
		Issuer:    issuer,
		Scope:     LoginIDTokenScope,
	}))
}

// UnpinIssuer implements api.IssuerPinner.
func (a *Adapter) UnpinIssuer(issuer string) {
	a.manager.UnpinIssuer(issuer)
}

// PinnedDescriptionKey implements api.IssuerPinner.
func (a *Adapter) PinnedDescriptionKey(issuer string) (string, bool) {
	pin := a.manager.client.issuerPin(issuer)
	if pin == nil {
		return "", false
	}
	return pin.DescriptionKey, true
}

// ForgetTenantIssuers implements api.TenantIssuerForgetter.
func (a *Adapter) ForgetTenantIssuers(ctx context.Context, namespace string, issuerKeys []string) error {
	return a.manager.ForgetTenantIssuers(ctx, namespace, issuerKeys)
}

// GetFullTokenByIssuerForUser implements api.SubjectGrantHandler.
func (a *Adapter) GetFullTokenByIssuerForUser(sessionID, userID, issuer string) *api.OAuthToken {
	return fullTokenToAPIToken(a.manager.GetTokenByIssuerForUser(sessionID, userID, issuer))
}

// ClearTokenByIssuerForUser implements api.SubjectGrantHandler.
func (a *Adapter) ClearTokenByIssuerForUser(sessionID, userID, issuer string) {
	a.manager.ClearTokenByIssuerForUser(sessionID, userID, issuer)
}

// ForgetSubjectGrant implements api.SubjectGrantForgetter.
func (a *Adapter) ForgetSubjectGrant(userID, issuer string) {
	a.manager.ForgetSubjectGrant(userID, issuer)
}

// IssuerSubjectScoped implements api.SubjectGrantHandler.
func (a *Adapter) IssuerSubjectScoped(issuer string) bool {
	return a.manager.IssuerSubjectScoped(issuer)
}

// SubjectGrantForRelease implements api.GrantReleaser.
func (a *Adapter) SubjectGrantForRelease(ctx context.Context, userID, issuer string) *api.OAuthToken {
	return fullTokenToAPIToken(a.manager.SubjectGrantForRelease(ctx, userID, issuer))
}

var (
	_ api.IssuerPinner        = (*Adapter)(nil)
	_ api.SubjectGrantHandler = (*Adapter)(nil)
	_ api.GrantReleaser       = (*Adapter)(nil)
	_ api.LoginTokenMirror    = (*Adapter)(nil)
	_ api.PinnedLoginMirror   = (*Adapter)(nil)
)

// DeleteTokensByUser removes all downstream tokens for a given user across all sessions.
func (a *Adapter) DeleteTokensByUser(userID string) {
	a.manager.DeleteTokensByUser(userID)
}

// DeleteTokensBySession removes all downstream tokens for a given session.
func (a *Adapter) DeleteTokensBySession(sessionID string) {
	a.manager.DeleteTokensBySession(sessionID)
}

// CreateAuthChallenge creates an authentication challenge for a 401 response.
func (a *Adapter) CreateAuthChallenge(ctx context.Context, params api.AuthChallengeParams) (*api.AuthChallenge, error) {
	challenge, err := a.manager.CreateAuthChallenge(ctx, AuthChallengeParams{
		SessionID:               params.SessionID,
		UserID:                  params.UserID,
		SignIn:                  api.SignInIdentityFromContext(ctx),
		ServerName:              params.ServerName,
		Issuer:                  params.Issuer,
		Resource:                params.Resource,
		Scope:                   params.Scope,
		ResetClientRegistration: params.ResetClientRegistration,
	})
	if err != nil {
		return nil, err
	}

	return &api.AuthChallenge{
		Status:         challenge.Status,
		AuthURL:        challenge.AuthURL,
		ServerName:     challenge.ServerName,
		Message:        challenge.Message,
		ClientIDMethod: challenge.ClientIDMethod,
	}, nil
}

// GetClientCredentialsForIssuer returns the client_id and client_secret the
// OAuth flows use against the given issuer, without triggering a new
// registration.
func (a *Adapter) GetClientCredentialsForIssuer(ctx context.Context, issuer string) (clientID, clientSecret string) {
	return a.manager.GetClientCredentialsForIssuer(ctx, issuer)
}

// SignInFinished implements api.OAuthHandler.
func (a *Adapter) SignInFinished(_ context.Context, sessionID, startURL string) bool {
	return a.manager.SignInFinished(sessionID, startURL)
}

// GetHTTPHandler returns the HTTP handler for OAuth callback endpoints.
func (a *Adapter) GetHTTPHandler() http.Handler {
	return a.manager.GetHTTPHandler()
}

// GetCallbackPath returns the configured callback path.
func (a *Adapter) GetCallbackPath() string {
	return a.manager.GetCallbackPath()
}

// GetStartPath returns the path of the OAuth proxy start endpoint.
func (a *Adapter) GetStartPath() string {
	return a.manager.GetStartPath()
}

// GetStartHandler returns the HTTP handler for the OAuth proxy start endpoint.
func (a *Adapter) GetStartHandler() http.HandlerFunc {
	return a.manager.GetStartHandler()
}

// GetCIMDPath returns the path for serving the CIMD.
func (a *Adapter) GetCIMDPath() string {
	return a.manager.GetCIMDPath()
}

// ShouldServeCIMD returns true if muster should serve its own CIMD.
func (a *Adapter) ShouldServeCIMD() bool {
	return a.manager.ShouldServeCIMD()
}

// GetCIMDHandler returns the HTTP handler for serving the CIMD.
func (a *Adapter) GetCIMDHandler() http.HandlerFunc {
	return a.manager.GetCIMDHandler()
}

// IDJAGClientMetadataDocument returns the path and handler of muster's ID-JAG Client ID Metadata Document.
func (a *Adapter) IDJAGClientMetadataDocument() (string, http.HandlerFunc) {
	return a.manager.IDJAGClientMetadataDocument()
}

// RegisterServer registers OAuth configuration for a remote MCP server.
func (a *Adapter) RegisterServer(serverName, issuer, scope string) {
	a.manager.RegisterServer(serverName, issuer, scope)
}

// SetAuthCompletionCallback sets the callback to be called after successful authentication.
func (a *Adapter) SetAuthCompletionCallback(callback api.AuthCompletionCallback) {
	a.manager.SetAuthCompletionCallback(func(ctx context.Context, sessionID, userID, serverName, accessToken string) error {
		return callback(ctx, sessionID, userID, serverName, accessToken)
	})
}

// ExchangeTokenForRemoteCluster exchanges a local token for one valid on a remote cluster.
// This implements RFC 8693 Token Exchange for cross-cluster SSO scenarios.
func (a *Adapter) ExchangeTokenForRemoteCluster(ctx context.Context, localToken, userID string, config *api.TokenExchangeConfig) (string, error) {
	if config == nil {
		return "", fmt.Errorf("token exchange config is nil")
	}

	// Pass API config directly - no conversion needed (DRY principle)
	return a.manager.ExchangeTokenForRemoteCluster(ctx, localToken, userID, config)
}

// ExchangeTokenWithExpiry retains the backend's expires_in through the API boundary.
func (a *Adapter) ExchangeTokenWithExpiry(ctx context.Context, localToken, userID string, configuration *api.TokenExchangeConfig) (*api.OAuthToken, error) {
	result, err := a.manager.exchangeToken(ctx, localToken, userID, configuration)
	if err != nil {
		return nil, err
	}
	return &api.OAuthToken{AccessToken: result.AccessToken, ExpiresAt: result.ExpiresAt}, nil
}

// ProbeTokenEndpoint implements api.TokenEndpointProber.
func (a *Adapter) ProbeTokenEndpoint(ctx context.Context, config *api.TokenExchangeConfig) error {
	return a.manager.ProbeTokenEndpoint(ctx, config)
}

// Stop stops the OAuth handler and cleans up resources.
func (a *Adapter) Stop() {
	a.manager.Stop()
}

// Ensure Adapter implements api.OAuthHandler
var _ api.OAuthHandler = (*Adapter)(nil)

// Ensure Adapter can probe a token exchange's token endpoint
var _ api.TokenEndpointProber = (*Adapter)(nil)
var _ api.TenantIssuerForgetter = (*Adapter)(nil)
var _ api.PostLoginRedirects = (*Adapter)(nil)

// PostLoginRedirectAllowed implements api.PostLoginRedirects with the start
// endpoint's own allowlist check.
func (a *Adapter) PostLoginRedirectAllowed(raw string) bool {
	return a.manager.handler.redirectAllowed(raw)
}
