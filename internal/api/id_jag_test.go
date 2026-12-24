package api

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateIDJAG(t *testing.T) {
	for name, mutate := range map[string]func(*MCPServerAuth){
		"valid":               func(*MCPServerAuth) {},
		"no connector":        func(auth *MCPServerAuth) { auth.TokenExchange.ConnectorID = "" },
		"forwarding":          func(auth *MCPServerAuth) { auth.ForwardToken = true },
		"discovered resource": func(auth *MCPServerAuth) { auth.TokenExchange.IDJAG.Resource = "" },
		"discovered issuer and resource": func(auth *MCPServerAuth) {
			auth.TokenExchange.IDJAG = &IDJAGConfig{}
		},
		"http resource":   func(auth *MCPServerAuth) { auth.TokenExchange.IDJAG.Resource = "http://backend.test/mcp" },
		"userinfo issuer": func(auth *MCPServerAuth) { auth.TokenExchange.IDJAG.Issuer = "https://user@backend.test/" },
		"exchange first": func(auth *MCPServerAuth) {
			auth.TokenExchange.DexTokenEndpoint = "https://other.test/token"
			auth.TokenExchange.ClientCredentialsSecretRef = &ClientCredentialsSecretRef{Name: "dex"}
		},
		"exchange without credentials": func(auth *MCPServerAuth) { auth.TokenExchange.DexTokenEndpoint = "https://other.test/token" },
		"exchange without connector": func(auth *MCPServerAuth) {
			auth.TokenExchange.DexTokenEndpoint = "https://other.test/token"
			auth.TokenExchange.ClientCredentialsSecretRef = &ClientCredentialsSecretRef{Name: "dex"}
			auth.TokenExchange.ConnectorID = ""
		},
		"exchange over http": func(auth *MCPServerAuth) {
			auth.TokenExchange.DexTokenEndpoint = "http://other.test/token"
			auth.TokenExchange.ClientCredentialsSecretRef = &ClientCredentialsSecretRef{Name: "dex"}
		},
		"expected issuer without exchange": func(auth *MCPServerAuth) { auth.TokenExchange.ExpectedIssuer = "https://other.test" },
		"source credentials": func(auth *MCPServerAuth) {
			auth.TokenExchange.ClientCredentialsSecretRef = &ClientCredentialsSecretRef{Name: "dex"}
		},
		"extra audiences": func(auth *MCPServerAuth) { auth.RequiredAudiences = []string{"kubernetes"} },
		"issuer query":    func(auth *MCPServerAuth) { auth.TokenExchange.IDJAG.Issuer += "?tenant=example" },
		"empty fragment":  func(auth *MCPServerAuth) { auth.TokenExchange.IDJAG.Resource += "#" },
		"bad connector":   func(auth *MCPServerAuth) { auth.TokenExchange.ConnectorID = "employees/path" },
	} {
		t.Run(name, func(t *testing.T) {
			auth := &MCPServerAuth{Type: MCPServerAuthTypeOAuth, TokenExchange: &TokenExchangeConfig{Enabled: true, ConnectorID: "local", IDJAG: &IDJAGConfig{Issuer: "https://backend.test/", Resource: "https://backend.test/mcp", ClientID: "muster"}}}
			mutate(auth)
			err := ValidateIDJAG(auth)
			if name == "valid" || name == "exchange first" || name == "no connector" || name == "discovered resource" || name == "discovered issuer and resource" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestValidateResolvedIDJAGRequiresIssuerAndResource(t *testing.T) {
	auth := &MCPServerAuth{Type: MCPServerAuthTypeOAuth, TokenExchange: &TokenExchangeConfig{Enabled: true, IDJAG: &IDJAGConfig{Issuer: "https://backend.test/", Resource: "https://backend.test/mcp"}}}
	require.NoError(t, ValidateResolvedIDJAG(auth))
	auth.TokenExchange.IDJAG.Issuer = ""
	require.ErrorContains(t, ValidateResolvedIDJAG(auth), "must be resolved")
	require.NoError(t, ValidateIDJAG(auth))
}
