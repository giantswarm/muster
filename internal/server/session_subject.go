package server

import (
	"context"
	"errors"
	"fmt"

	"github.com/giantswarm/mcp-oauth/providers"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
)

// SessionSubject applies the MCP endpoint's identity mapping to validated user info.
func (s *OAuthHTTPServer) SessionSubject(_ context.Context, userInfo *providers.UserInfo) (string, error) {
	if userInfo == nil || userInfo.ID == "" {
		return "", errors.New("the token yields no subject")
	}
	if s.isClientOwnToken(userInfo) {
		return "", errors.New("a Dex client's own token names no person")
	}
	switch {
	case s.isDelegated(userInfo), userInfo.TokenSource == providers.TokenSourceSSO:
		return userInfo.ID, nil
	case userInfo.TokenSource == providers.TokenSourceTrustedIssuer:
		if userInfo.Username == "" {
			return "", errors.New("the token yields no mapped subject")
		}
		return userInfo.Username, nil
	default:
		return "", fmt.Errorf("a %q token is not an externally issued token", userInfo.TokenSource)
	}
}

// SessionSubject implements api.SessionSubjectResolver once OIDC discovery
// completed.
func (l *LazyOAuthHTTPServer) SessionSubject(ctx context.Context, userInfo *providers.UserInfo) (string, error) {
	inner, err := l.readyInner()
	if err != nil {
		return "", err
	}
	return inner.SessionSubject(ctx, userInfo)
}

var (
	_ api.SessionSubjectResolver = (*OAuthHTTPServer)(nil)
	_ api.SessionSubjectResolver = (*LazyOAuthHTTPServer)(nil)
)

// defaultSubjectIssuer is the issuer whose subject tokens a grant target
// accepts when it lists no subjectIssuers: the Dex issuer of muster's own
// sign-in. Another provider has none, so its grant targets list
// subjectIssuers.
func defaultSubjectIssuer(configuration config.OAuthServerConfig) string {
	if configuration.Provider == OAuthProviderDex {
		return configuration.Dex.IssuerURL
	}
	return ""
}
