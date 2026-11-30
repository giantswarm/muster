package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRequiresUserSignIn(t *testing.T) {
	pinned := &MCPServerAuthAuthorizationServer{Issuer: "https://accounts.google.com"}

	for name, tc := range map[string]struct {
		auth *MCPServerAuth
		want bool
	}{
		"nil":                       {auth: nil, want: false},
		"none":                      {auth: &MCPServerAuth{Type: "none"}, want: false},
		"oauth without pin":         {auth: &MCPServerAuth{Type: MCPServerAuthTypeOAuth}, want: false},
		"oauth with pin":            {auth: &MCPServerAuth{Type: MCPServerAuthTypeOAuth, AuthorizationServer: pinned}, want: true},
		"pin without oauth type":    {auth: &MCPServerAuth{AuthorizationServer: pinned}, want: false},
		"sigv4":                     {auth: &MCPServerAuth{Type: MCPServerAuthTypeSigV4, AuthorizationServer: pinned}, want: false},
		"pin with forwardToken":     {auth: &MCPServerAuth{Type: MCPServerAuthTypeOAuth, AuthorizationServer: pinned, ForwardToken: true}, want: false},
		"pin with principal":        {auth: &MCPServerAuth{Type: MCPServerAuthTypeOAuth, AuthorizationServer: pinned, PrincipalAudience: "x"}, want: false},
		"pin with forwardIdentity":  {auth: &MCPServerAuth{Type: MCPServerAuthTypeOAuth, AuthorizationServer: pinned, ForwardIdentity: true}, want: true},
		"pin with exchange enabled": {auth: &MCPServerAuth{Type: MCPServerAuthTypeOAuth, AuthorizationServer: pinned, TokenExchange: &TokenExchangeConfig{Enabled: true}}, want: false},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.auth.RequiresUserSignIn())
		})
	}
}
