package api

import (
	"context"

	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

// ExpiringTokenExchanger preserves the token endpoint's lifetime for opaque resource tokens.
type ExpiringTokenExchanger interface {
	ExchangeTokenWithExpiry(context.Context, string, string, *TokenExchangeConfig) (*OAuthToken, error)
}

// ExchangeBackendToken obtains the token and its lifetime from the configured exchanger.
func ExchangeBackendToken(ctx context.Context, handler OAuthHandler, subjectToken, userID string, configuration *TokenExchangeConfig) (*OAuthToken, error) {
	if exchanger, ok := handler.(ExpiringTokenExchanger); ok {
		return exchanger.ExchangeTokenWithExpiry(ctx, subjectToken, userID, configuration)
	}
	token, err := handler.ExchangeTokenForRemoteCluster(ctx, subjectToken, userID, configuration)
	if err != nil {
		return nil, err
	}
	expiry, _ := pkgoauth.Expiry(token)
	return &OAuthToken{AccessToken: token, ExpiresAt: expiry}, nil
}
