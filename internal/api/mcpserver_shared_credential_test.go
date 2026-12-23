package api

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSharedCredentialHeader(t *testing.T) {
	from := func(name string) []MCPServerHeaderFrom {
		return []MCPServerHeaderFrom{{Name: name, ValueFrom: MCPServerValueSource{Type: ValueSourceTypeSecret, Name: "key", Key: "value"}}}
	}
	for name, tc := range map[string]struct {
		server MCPServer
		want   string
	}{
		"no credential":                      {server: MCPServer{}},
		"no auth block":                      {server: MCPServer{HeadersFrom: from("authorization")}, want: "Authorization"},
		"auth without a type":                {server: MCPServer{Auth: &MCPServerAuth{}, HeadersFrom: from("Authorization")}, want: "Authorization"},
		"auth type none":                     {server: MCPServer{Auth: &MCPServerAuth{Type: "none"}, HeadersFrom: from("X-Api-Key")}, want: "X-API-Key"},
		"a header that is no credential":     {server: MCPServer{HeadersFrom: from("X-Tenant")}},
		"inline header of filesystem mode":   {server: MCPServer{Headers: map[string]string{"Authorization": "Bearer x"}}, want: "Authorization"},
		"empty inline header":                {server: MCPServer{Headers: map[string]string{"Authorization": ""}}},
		"a person signs in":                  {server: MCPServer{Auth: &MCPServerAuth{Type: MCPServerAuthTypeOAuth}, HeadersFrom: from("Authorization")}},
		"the caller's token is forwarded":    {server: MCPServer{Auth: &MCPServerAuth{ForwardToken: true}, HeadersFrom: from("Authorization")}},
		"muster signs with its own identity": {server: MCPServer{Auth: &MCPServerAuth{Type: MCPServerAuthTypeSigV4}, HeadersFrom: from("X-API-Key")}},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.server.SharedCredentialHeader())
			sigV4 := tc.server.Auth != nil && tc.server.Auth.Type == MCPServerAuthTypeSigV4
			require.Equal(t, tc.want == "" && !sigV4, tc.server.CanAuthenticateInteractively())
		})
	}
}
