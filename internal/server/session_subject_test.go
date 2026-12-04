package server

import (
	"testing"

	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/config"
)

func TestOAuthHTTPServer_SessionSubject(t *testing.T) {
	const issuer = "https://dex.example.com"
	server := &OAuthHTTPServer{config: config.OAuthServerConfig{TrustedIssuers: []config.TrustedIssuerConfig{{Issuer: issuer, Delegation: &config.TrustedIssuerDelegationConfig{ActorIssuers: []string{"https://kubernetes.default.svc"}}}}}}
	for _, test := range []struct {
		name     string
		userInfo *providers.UserInfo
		want     string
	}{
		{name: "forwarded", userInfo: &providers.UserInfo{ID: "raw", Username: "mapped", TokenSource: providers.TokenSourceSSO}, want: "raw"},
		{name: "trusted", userInfo: &providers.UserInfo{ID: "raw", Username: "mapped", Issuer: issuer, TokenSource: providers.TokenSourceTrustedIssuer}, want: "mapped"},
		{name: "delegated", userInfo: &providers.UserInfo{ID: "raw", Username: "mapped", Issuer: issuer, ActorSubject: "actor", TokenSource: providers.TokenSourceTrustedIssuer}, want: "raw"},
		{name: "missing classification"},
		{name: "missing mapping", userInfo: &providers.UserInfo{ID: "raw", TokenSource: providers.TokenSourceTrustedIssuer}},
		{name: "local token", userInfo: &providers.UserInfo{ID: "raw", TokenSource: providers.TokenSourceOAuth}},
	} {
		t.Run(test.name, func(t *testing.T) {
			subject, err := server.SessionSubject(t.Context(), test.userInfo)
			if test.want == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.want, subject)
		})
	}
}

func TestLazyOAuthHTTPServer_SessionSubjectRefusesUntilReady(t *testing.T) {
	_, err := (&LazyOAuthHTTPServer{}).SessionSubject(t.Context(), &providers.UserInfo{ID: "raw"})
	require.Error(t, err)
}

func TestDefaultSubjectIssuer(t *testing.T) {
	require.Equal(t, "https://dex.example.com", defaultSubjectIssuer(config.OAuthServerConfig{Provider: OAuthProviderDex, Dex: config.DexConfig{IssuerURL: "https://dex.example.com"}}))
	require.Empty(t, defaultSubjectIssuer(config.OAuthServerConfig{Provider: OAuthProviderGoogle}))
}
