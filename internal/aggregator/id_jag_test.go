package aggregator

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/server"
)

type idJAGLoginMirror struct{ *mockOAuthHandler }

func (handler *idJAGLoginMirror) StoreLoginIDToken(sessionID, userID, issuer, token string, expiry time.Time) {
	handler.StoreToken(sessionID, userID, issuer, &api.OAuthToken{IDToken: token, ExpiresAt: expiry})
}

func (handler *idJAGLoginMirror) LoginIDToken(sessionID, issuer string) *api.OAuthToken {
	return handler.GetFullTokenByIssuer(sessionID, issuer)
}

func TestIDJAGRefreshesExpiredContextToken(t *testing.T) {
	for _, failRefresh := range []bool{false, true} {
		t.Run(map[bool]string{false: "renewed", true: "refused"}[failRefresh], func(t *testing.T) {
			handler := &idJAGLoginMirror{newMockOAuthHandler(true)}
			api.RegisterOAuthHandler(handler)
			t.Cleanup(func() { api.RegisterOAuthHandler(nil) })
			expired := unsignedJWT(t, map[string]any{"exp": time.Now().Add(-time.Minute).Unix()})
			fresh := unsignedJWT(t, map[string]any{"exp": time.Now().Add(time.Hour).Unix()})
			ctx := server.ContextWithIDToken(t.Context(), expired)
			calls := 0
			result := getIDTokenForIDJAG(ctx, "session", "https://muster.test", func(context.Context, string) error {
				calls++
				if failRefresh {
					return errors.New("refused")
				}
				api.StoreLoginIDToken(handler, "session", "person", "https://muster.test", fresh, time.Now().Add(time.Hour))
				return nil
			})
			require.Equal(t, 1, calls)
			if failRefresh {
				require.Empty(t, result)
			} else {
				require.Equal(t, fresh, result)
			}
		})
	}
}
