package api

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOwnCredential(t *testing.T) {
	from := func(name string) []MCPServerHeaderFrom {
		return []MCPServerHeaderFrom{{Name: name, ValueFrom: MCPServerValueSource{Type: ValueSourceTypeSecret, Name: "key", Key: "value"}}}
	}
	sigV4 := &MCPServerAuth{Type: MCPServerAuthTypeSigV4}
	oauth := &MCPServerAuth{Type: MCPServerAuthTypeOAuth}
	for name, tc := range map[string]struct {
		server      MCPServer
		own, signIn bool
	}{
		"nothing configured":               {server: MCPServer{}, signIn: true},
		"Authorization, no auth block":     {server: MCPServer{HeadersFrom: from("authorization")}, own: true},
		"Authorization, auth without type": {server: MCPServer{Auth: &MCPServerAuth{}, HeadersFrom: from("Authorization")}, own: true},
		"Authorization, auth type none":    {server: MCPServer{Auth: &MCPServerAuth{Type: "none"}, HeadersFrom: from("Authorization")}, own: true},
		"API key header":                   {server: MCPServer{HeadersFrom: from("X-Api-Key")}, own: true, signIn: true},
		"a header that is no credential":   {server: MCPServer{HeadersFrom: from("X-Tenant")}, signIn: true},
		"inline header, filesystem mode":   {server: MCPServer{Headers: map[string]string{"Authorization": "Bearer x"}}, own: true},
		"empty inline header":              {server: MCPServer{Headers: map[string]string{"Authorization": ""}}, signIn: true},
		"a person signs in":                {server: MCPServer{Auth: oauth, HeadersFrom: from("Authorization")}, signIn: true},
		"the caller's token is forwarded":  {server: MCPServer{Auth: &MCPServerAuth{ForwardToken: true}, HeadersFrom: from("Authorization")}, signIn: true},
		"machine identity":                 {server: MCPServer{Auth: sigV4}, own: true},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.own, tc.server.SendsOwnCredential())
			require.Equal(t, tc.signIn, tc.server.CanAuthenticateInteractively())
		})
	}
}
