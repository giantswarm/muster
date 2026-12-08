package mcpserver

import (
	"context"
	"sync"

	"github.com/giantswarm/muster/v5/internal/api"

	"github.com/mark3labs/mcp-go/client/transport"
)

// MusterTokenStore is a thin context-binder that implements mcp-go's
// transport.TokenStore interface by binding {sessionID, userID, issuer}
// context to the single backing store exposed through api.OAuthHandler.
//
// It has no storage of its own -- all reads and writes go through
// api.OAuthHandler. The only local state is a cached copy of the ID token
// and of the RFC 8707 resource the grant is bound to, because mcp-go's
// transport.Token tracks neither.
//
// mcp-go owns token refresh and 401 handling. This store returns the
// current token and persists whatever mcp-go writes back after a successful
// refresh. With a client ID set (WithClientID), the one mcp-go refreshes as,
// a token issued to another client is returned without its refresh token: a
// refresh token is redeemed only by the client it was issued to (RFC 6749
// §6), so once its access token expires the person signs in again.
type MusterTokenStore struct {
	sessionID    string
	userID       string
	issuer       string
	clientID     string
	oauthHandler api.OAuthHandler

	mu       sync.RWMutex
	idToken  string
	resource string
}

// NewMusterTokenStore creates a new token store that binds the given
// session ID, user ID, and issuer context to the api.OAuthHandler backing store.
func NewMusterTokenStore(sessionID, userID, issuer string, oauthHandler api.OAuthHandler) *MusterTokenStore {
	return &MusterTokenStore{
		sessionID:    sessionID,
		userID:       userID,
		issuer:       issuer,
		oauthHandler: oauthHandler,
	}
}

// WithClientID sets the OAuth client mcp-go refreshes tokens as.
func (s *MusterTokenStore) WithClientID(clientID string) *MusterTokenStore {
	s.clientID = clientID
	return s
}

// GetToken returns the current OAuth token from the backing store.
// Returns transport.ErrNoToken when no token is available, which signals
// mcp-go to initiate the OAuth authorization flow.
//
// mcp-go decides when to refresh based on the ExpiresAt field, and refreshes
// only a token whose Issuer is the authorization server's metadata issuer: the
// plain issuer of the store's key.
func (s *MusterTokenStore) GetToken(ctx context.Context) (*transport.Token, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if s.oauthHandler == nil || !s.oauthHandler.IsEnabled() {
		return nil, transport.ErrNoToken
	}

	// The subject-scoped fallback lets a new session of the same person use
	// the grant an earlier session completed (GitHub-style connectors).
	fullToken := api.FullTokenByIssuerForUser(s.oauthHandler, s.sessionID, s.userID, s.issuer)
	if fullToken == nil || fullToken.AccessToken == "" {
		return nil, transport.ErrNoToken
	}

	s.mu.Lock()
	if fullToken.IDToken != "" {
		s.idToken = fullToken.IDToken
	}
	s.resource = fullToken.Resource
	s.mu.Unlock()

	refreshToken := fullToken.RefreshToken
	if fullToken.ClientID != "" && s.clientID != "" && fullToken.ClientID != s.clientID {
		refreshToken = ""
	}
	return &transport.Token{
		Issuer:       api.IssuerURL(s.issuer),
		AccessToken:  fullToken.AccessToken,
		TokenType:    "Bearer",
		RefreshToken: refreshToken,
		ExpiresAt:    fullToken.ExpiresAt,
	}, nil
}

// SaveToken persists a refreshed token to the backing store via
// api.OAuthHandler.StoreToken. mcp-go calls this after a successful
// token refresh.
//
// The cached IDToken is preserved because refresh responses typically
// don't include ID tokens, and so is the resource the grant is bound to.
// The token records the client mcp-go refreshed it as.
func (s *MusterTokenStore) SaveToken(ctx context.Context, token *transport.Token) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if s.oauthHandler == nil || token == nil {
		return nil
	}

	s.mu.RLock()
	cachedIDToken, cachedResource := s.idToken, s.resource
	s.mu.RUnlock()

	s.oauthHandler.StoreToken(s.sessionID, s.userID, s.issuer, &api.OAuthToken{
		AccessToken:  token.AccessToken,
		TokenType:    token.TokenType,
		RefreshToken: token.RefreshToken,
		ExpiresAt:    token.ExpiresAt,
		IDToken:      cachedIDToken,
		Issuer:       s.issuer,
		Resource:     cachedResource,
		ClientID:     s.clientID,
	})

	return nil
}

// GetIDToken returns the last cached ID token. mcp-go's transport.Token
// doesn't track ID tokens, so we cache them from the backing store
// on each GetToken() call for SSO forwarding.
func (s *MusterTokenStore) GetIDToken() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.idToken
}

// Ensure MusterTokenStore implements transport.TokenStore at compile time.
var _ transport.TokenStore = (*MusterTokenStore)(nil)
