package aggregator

import (
	"context"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/server"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

func getIDTokenForIDJAG(ctx context.Context, sessionID, issuer string, refresh func(context.Context, string) error) string {
	token, _ := server.GetIDTokenFromContext(ctx)
	if token == "" {
		if stored := api.SessionLoginIDToken(api.GetOAuthHandler(), sessionID, issuer); stored != nil {
			token = stored.IDToken
		}
	}
	if expiry, err := pkgoauth.Expiry(token); err == nil && expiry.After(time.Now().Add(pkgoauth.DefaultExpiryMargin)) {
		return token
	}
	if refresh == nil || refresh(ctx, sessionID) != nil {
		return ""
	}
	stored := api.SessionLoginIDToken(api.GetOAuthHandler(), sessionID, issuer)
	if stored == nil {
		return ""
	}
	if expiry, err := pkgoauth.Expiry(stored.IDToken); err == nil && expiry.After(time.Now().Add(pkgoauth.DefaultExpiryMargin)) {
		return stored.IDToken
	}
	return ""
}

func tokenExchangeRefreshAt(expiry time.Time) time.Time {
	return expiry.Add(-min(tokenExchangeRefreshMargin, max(0, time.Until(expiry)/2)))
}
