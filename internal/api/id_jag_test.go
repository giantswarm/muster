package api

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateIDJAG(t *testing.T) {
	for name, mutate := range map[string]func(*MCPServerAuth){
		"valid":            func(*MCPServerAuth) {},
		"no connector":     func(auth *MCPServerAuth) { auth.TokenExchange.ConnectorID = "" },
		"forwarding":       func(auth *MCPServerAuth) { auth.ForwardToken = true },
		"missing resource": func(auth *MCPServerAuth) { auth.TokenExchange.IDJAG.Resource = "" },
		"source endpoint":  func(auth *MCPServerAuth) { auth.TokenExchange.DexTokenEndpoint = "https://other.test/token" },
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
			if name == "valid" || name == "no connector" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}
