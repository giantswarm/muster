package oauth

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	oauthserver "github.com/giantswarm/mcp-oauth/server"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
)

// A token request to an operator endpoint that answers 307 to another
// origin sends nothing there: net/http would resend the form, the subject
// token and the client credentials included; a redirect to plain http is
// another origin too. Every client on the process transport is covered: the
// broker's and the token exchange's with the deprecated allowPrivateIP and
// with --extra-ca-file.
func TestOperatorTokenRequestsDoNotFollowARedirectToAnotherOrigin(t *testing.T) {
	var otherHits atomic.Int32
	// Plain http: the downgrade is the case mcp-oauth's default client let
	// through.
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		otherHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(other.Close)
	var firstHits atomic.Int32
	first := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstHits.Add(1)
		http.Redirect(w, r, other.URL+"/token", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(first.Close)

	// The process transport, as --extra-ca-file makes it, trusts the test
	// servers' certificate.
	previous := http.DefaultTransport
	http.DefaultTransport = first.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = previous })

	t.Run("broker target", func(t *testing.T) {
		broker := NewBrokerExchanger(config.TokenExchangeBrokerConfig{
			AllowPrivateIP: true, //nolint:staticcheck // SA1019: the test endpoint is on loopback
			Targets:        map[string]config.BrokerTargetConfig{"cluster-a": {DexTokenEndpoint: first.URL + "/token", ConnectorID: "main-dex"}},
		}, testBrokerSubjectIssuer)
		_, err := broker.Exchange(t.Context(), &oauthserver.ExchangerRequest{
			Audience:     "cluster-a",
			Subject:      subjectIdentity("user-1"),
			SubjectToken: "subject-token",
		})
		require.Error(t, err)
	})

	t.Run("token exchange with the deprecated allowPrivateIP", func(t *testing.T) {
		exchanger := NewTokenExchangerWithOptions(tokenExchangerOptions(config.OAuthMCPClientConfig{
			TokenExchange: config.OAuthTokenExchangeClientConfig{AllowPrivateIP: true}, //nolint:staticcheck // SA1019: covers the deprecated setting
		}))
		_, err := exchanger.Exchange(t.Context(), &ExchangeRequest{
			Config:       &api.TokenExchangeConfig{Enabled: true, DexTokenEndpoint: first.URL + "/token", ConnectorID: "main-dex"},
			SubjectToken: "subject-token",
			UserID:       "user-1",
		})
		require.Error(t, err)
	})

	t.Run("token exchange with --extra-ca-file", func(t *testing.T) {
		caFile := filepath.Join(t.TempDir(), "ca.pem")
		require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: first.Certificate().Raw}), 0o600))
		exchanger := NewTokenExchangerWithOptions(tokenExchangerOptions(config.OAuthMCPClientConfig{ExtraCAFile: caFile}))
		_, err := exchanger.Exchange(t.Context(), &ExchangeRequest{
			Config:       &api.TokenExchangeConfig{Enabled: true, DexTokenEndpoint: first.URL + "/token", ConnectorID: "main-dex"},
			SubjectToken: "subject-token",
			UserID:       "user-1",
		})
		require.Error(t, err)
	})

	require.Equal(t, int32(3), firstHits.Load(), "each token request reached the operator endpoint")
	require.Zero(t, otherHits.Load(), "the other origin got a token request")
}
