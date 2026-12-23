package api

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestServesOrganizationPrincipal(t *testing.T) {
	var none *MCPServerAuth
	require.False(t, none.ServesOrganizationPrincipal())
	require.False(t, (&MCPServerAuth{ForwardToken: true}).ServesOrganizationPrincipal())
	principal := &MCPServerAuth{PrincipalAudience: "beekeeper"}
	require.True(t, principal.ServesOrganizationPrincipal())
	require.True(t, principal.UsesSessionAuth(), "no shared client may exist for a server for the principal")
	require.True(t, (&MCPServer{Auth: principal}).CanAuthenticateInteractively())
	require.False(t, principal.ReachesPeopleWithGrant(), "without grantApp no person reaches it")
	require.True(t, (&MCPServerAuth{PrincipalAudience: "beekeeper", GrantApp: "my-workspaces-app"}).ReachesPeopleWithGrant())
	require.False(t, (&MCPServerAuth{GrantApp: "my-workspaces-app"}).ReachesPeopleWithGrant(), "grantApp needs principalAudience")
	require.False(t, none.ReachesPeopleWithGrant())
}

func TestValidatePrincipalAudience(t *testing.T) {
	const remote = string(MCPServerTypeStreamableHTTP)
	tests := map[string]struct {
		serverType string
		auth       *MCPServerAuth
		want       string
	}{
		"no auth":                  {serverType: remote},
		"no principalAudience":     {serverType: remote, auth: &MCPServerAuth{ForwardToken: true}},
		"principalAudience":        {serverType: remote, auth: &MCPServerAuth{PrincipalAudience: "beekeeper"}},
		"with type none":           {serverType: remote, auth: &MCPServerAuth{Type: "none", PrincipalAudience: "pro"}},
		"a second scope":           {serverType: remote, auth: &MCPServerAuth{PrincipalAudience: "beekeeper openid"}, want: `auth.principalAudience "beekeeper openid" is no Dex client ID`},
		"sse":                      {serverType: string(MCPServerTypeSSE), auth: &MCPServerAuth{PrincipalAudience: "beekeeper"}, want: `only allowed when type is "streamable-http", not "sse"`},
		"stdio":                    {serverType: string(MCPServerTypeStdio), auth: &MCPServerAuth{PrincipalAudience: "beekeeper"}, want: `not "stdio"`},
		"with an OAuth sign-in":    {serverType: remote, auth: &MCPServerAuth{Type: MCPServerAuthTypeOAuth, PrincipalAudience: "beekeeper"}, want: "takes no auth.type oauth"},
		"with a person's identity": {serverType: remote, auth: &MCPServerAuth{PrincipalAudience: "beekeeper", ForwardToken: true, ForwardIdentity: true, ProviderApps: []string{"github"}, RequiredAudiences: []string{"k8s"}}, want: "takes no auth.forwardToken, auth.forwardIdentity, auth.providerApps, auth.requiredAudiences"},
		"with tokenExchange":       {serverType: remote, auth: &MCPServerAuth{PrincipalAudience: "beekeeper", TokenExchange: &TokenExchangeConfig{Enabled: true}}, want: "takes no auth.tokenExchange"},
		"with a pin":               {serverType: remote, auth: &MCPServerAuth{PrincipalAudience: "beekeeper", AuthorizationServer: &MCPServerAuthAuthorizationServer{Issuer: "https://dex.example.com"}}, want: "takes no auth.authorizationServer"},
		"with sigv4":               {serverType: remote, auth: &MCPServerAuth{Type: MCPServerAuthTypeSigV4, PrincipalAudience: "beekeeper"}, want: "takes no auth.type sigv4"},
		"with grantApp":            {serverType: remote, auth: &MCPServerAuth{PrincipalAudience: "beekeeper", GrantApp: "my-workspaces-app"}},
		"grantApp alone":           {serverType: remote, auth: &MCPServerAuth{GrantApp: "my-workspaces-app"}, want: "auth.grantApp lets people reach a server for the organization principal with their grant of a provider App, so it needs auth.principalAudience"},
		"grantApp, no App name":    {serverType: remote, auth: &MCPServerAuth{PrincipalAudience: "beekeeper", GrantApp: "My_App"}, want: `auth.grantApp "My_App" is no provider App name`},
		"grantApp with forwarding": {serverType: remote, auth: &MCPServerAuth{PrincipalAudience: "beekeeper", GrantApp: "my-workspaces-app", ForwardToken: true}, want: "auth.principalAudience reaches the server with the organization principal's token or a person's grant of auth.grantApp only, so it takes no auth.forwardToken"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			err := ValidatePrincipalAudience(tt.serverType, tt.auth)
			if tt.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.want)
		})
	}
}
