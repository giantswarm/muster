package testing

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/testing/mock"
)

func orgConfig() *MusterPreConfiguration {
	return &MusterPreConfiguration{
		Mode: ModeKubernetes,
		DurableEnvironment: DurableEnvironment{Organizations: []OrganizationConfig{
			{Name: "bumblebee"},
			{Name: "other", ClientID: "other-client", Toolset: []string{"tool:x_org-other_notes_add_note"}},
		}},
		MCPServers: []MCPServerConfig{
			{Name: "bee-notes", Namespace: "bumblebee", Config: map[string]interface{}{"type": "streamable-http", "oauth": map[string]interface{}{"principal_audience": "bee-notes"}}},
			{Name: "shared", Config: map[string]interface{}{"type": "streamable-http", "oauth": map[string]interface{}{"principal_audience": "shared"}}},
			{Name: "plain", Config: map[string]interface{}{"type": "streamable-http"}},
		},
	}
}

func TestOrganizationDefaultsAndRendering(t *testing.T) {
	cfg := orgConfig()
	require.Equal(t, "bumblebee-principal", organizationClientID(cfg.Organizations[0]))
	require.Equal(t, "other-client", organizationClientID(cfg.Organizations[1]))
	require.Equal(t, []string{"preset:full"}, organizationToolset(cfg.Organizations[0]))
	require.Equal(t, "org-bumblebee", organizationNamespace("bumblebee"))
	require.True(t, isOrganizationNamespace("org-bumblebee"))
	require.False(t, isOrganizationNamespace("default"))
	require.Equal(t, []interface{}{
		map[string]interface{}{
			"organization": "bumblebee", "namespace": "org-bumblebee", "clientId": "bumblebee-principal",
			"toolset": []interface{}{"preset:full"}, "clientSecret": map[string]interface{}{"name": "bumblebee-principal"},
		},
		map[string]interface{}{
			"organization": "other", "namespace": "org-other", "clientId": "other-client",
			"toolset": []interface{}{"tool:x_org-other_notes_add_note"}, "clientSecret": map[string]interface{}{"name": "other-principal"},
		},
	}, organizationPrincipalsConfig(cfg))
	require.Equal(t, "bee-notes", principalAudienceOf(cfg.MCPServers[0].Config))
	require.Empty(t, principalAudienceOf(cfg.MCPServers[2].Config))
	require.Equal(t, "org-bumblebee", mcpServerMetadata(cfg.MCPServers[0])["namespace"])
	require.Equal(t, "default", mcpServerMetadata(cfg.MCPServers[1])["namespace"])
	require.False(t, serverExpectsReadiness(cfg.MCPServers[0]), "the harness's session never sees an organization's server")
	require.True(t, serverExpectsReadiness(cfg.MCPServers[2]))
	_, ok := findOrganization(nil, "x")
	require.False(t, ok)
}

func TestWithOrganizationDexAddsOrSignsMustersDex(t *testing.T) {
	require.Nil(t, withOrganizationDex(nil))
	none := &MusterPreConfiguration{}
	require.Same(t, none, withOrganizationDex(none), "no organizations, nothing to add")

	cfg := orgConfig()
	effective := withOrganizationDex(cfg)
	require.Empty(t, cfg.MockOAuthServers, "the scenario's configuration is not changed")
	require.Len(t, effective.MockOAuthServers, 1)
	dex := effective.MockOAuthServers[0]
	require.Equal(t, organizationDexName, dex.Name)
	require.True(t, dex.UseAsMusterOAuthServer)
	require.True(t, dex.SignTokens)
	require.Equal(t, organizationDexName, musterDexName(effective))

	cfg.MockOAuthServers = []MockOAuthServerConfig{{Name: "other-idp"}, {Name: "muster-idp", UseAsMusterOAuthServer: true}}
	effective = withOrganizationDex(cfg)
	require.Len(t, effective.MockOAuthServers, 2, "the scenario's own muster OAuth server is the Dex")
	require.True(t, effective.MockOAuthServers[1].SignTokens)
	require.False(t, cfg.MockOAuthServers[1].SignTokens)
	require.Equal(t, "muster-idp", musterDexName(effective))
	require.Empty(t, musterDexName(nil))
}

// principalTestManager runs a manager with the scenario's mock Dex and a
// recording mock with a principal audience, in-process.
func principalTestManager(t *testing.T, cfg *MusterPreConfiguration) (*musterInstanceManager, *mock.OAuthServer, *mock.HTTPServer) {
	t.Helper()
	m := &musterInstanceManager{
		logger:              NewSilentLogger(false, false),
		mockOAuthServers:    map[string]map[string]*mock.OAuthServer{},
		mockHTTPServers:     map[string]map[string]*mock.HTTPServer{},
		protectedMCPServers: map[string]map[string]*mock.ProtectedMCPServer{},
	}
	dex := mock.NewOAuthServer(mock.OAuthServerConfig{Issuer: "https://dex.example.com", SignTokens: true, Clock: mock.NewMockClock(time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC))})
	m.mockOAuthServers["i"] = map[string]*mock.OAuthServer{organizationDexName: dex}
	file := filepath.Join(t.TempDir(), "bee-notes.yaml")
	require.NoError(t, os.WriteFile(file, []byte("tools:\n  - name: add_note\n    responses:\n      - response: {added: true}\n"), 0o600))
	srv, err := mock.NewHTTPServerFromConfig(file, mock.HTTPTransportStreamableHTTP, false)
	require.NoError(t, err)
	m.mockHTTPServers["i"] = map[string]*mock.HTTPServer{"bee-notes": srv}
	return m, dex, srv
}

func TestPrincipalsSignInAtMustersDexAndServersVerifyThem(t *testing.T) {
	cfg := withOrganizationDex(orgConfig())
	m, dex, srv := principalTestManager(t, cfg)
	m.mockHTTPServers["i"]["shared"] = srv
	require.NoError(t, m.registerPrincipals("i", cfg))
	require.NoError(t, m.verifyPrincipalsOnMocks("i", cfg))

	token, exp, err := m.PrincipalToken("i", "bumblebee")
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC).Unix(), exp)
	claims := claimsOfJWT(t, token)
	require.Equal(t, "bumblebee-principal", claims["aud"])
	require.Equal(t, pkgoauth.DexClientSubject("bumblebee-principal"), claims["sub"])
	now, ok := m.dexNow("i")
	require.True(t, ok)
	require.Equal(t, time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC), now)

	secret := m.organizationsFor("i").secrets["bumblebee"]
	forServer, err := dex.ClientCredentialsToken("bumblebee-principal", secret, "openid audience:server:client_id:bee-notes")
	require.NoError(t, err, "bee-notes trusts the principal of its namespace")
	_, err = dex.ClientCredentialsToken("other-client", m.organizationsFor("i").secrets["other"], "openid audience:server:client_id:bee-notes")
	require.ErrorContains(t, err, "not trusted", "and no other organization's")
	_, err = dex.ClientCredentialsToken("other-client", m.organizationsFor("i").secrets["other"], "openid audience:server:client_id:shared")
	require.NoError(t, err, "a server outside the organizations' namespaces trusts every principal")
	azp, err := dex.VerifyPrincipalToken(forServer.IDToken, "bee-notes", map[string]bool{"bumblebee-principal": true})
	require.NoError(t, err)
	require.Equal(t, "bumblebee-principal", azp)

	_, _, err = m.PrincipalToken("i", "unknown")
	require.ErrorContains(t, err, "names no organization")
	_, _, err = m.PrincipalToken("j", "bumblebee")
	require.ErrorContains(t, err, "declares no pre_configuration.organizations")

	require.ErrorContains(t, (&musterInstanceManager{logger: m.logger}).registerPrincipals("i", cfg), "is not running")
	require.NoError(t, m.registerPrincipals("i", &MusterPreConfiguration{}))
}

func TestPrincipalAudienceNeedsAPlainMock(t *testing.T) {
	cfg := withOrganizationDex(orgConfig())
	m, _, _ := principalTestManager(t, cfg)
	cfg.MCPServers[2].Config["oauth"] = map[string]interface{}{"principal_audience": "plain"}
	m.mockHTTPServers["i"]["shared"] = m.mockHTTPServers["i"]["bee-notes"]
	require.ErrorContains(t, m.verifyPrincipalsOnMocks("i", cfg), "mcp server plain: oauth.principal_audience stands alone")
	require.NoError(t, m.verifyPrincipalsOnMocks("i", nil))
}

func TestClientForPrincipalNeedsAnOrganization(t *testing.T) {
	cfg := withOrganizationDex(orgConfig())
	m, _, _ := principalTestManager(t, cfg)
	h := NewTestToolsHandler(m, &MusterInstance{ID: "i", Endpoint: "http://127.0.0.1:1/mcp"}, false, m.logger)
	_, err := h.ClientForPrincipal(context.Background(), "bumblebee", 0)
	require.ErrorContains(t, err, "declares no pre_configuration.organizations")
	_, err = h.ClientForPrincipal(context.Background(), "bumblebee", 1)
	require.ErrorContains(t, err, "out of range")
	require.NoError(t, m.registerPrincipals("i", cfg))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = h.ClientForPrincipal(ctx, "bumblebee", 0)
	require.ErrorContains(t, err, "connecting to muster as the principal of bumblebee")
	_, ok := m.dexNow("nobody")
	require.False(t, ok)
	_, err = (&TestToolsHandler{}).ClientForPrincipal(context.Background(), "bumblebee", 0)
	require.ErrorContains(t, err, "not available")
}

// claimsOfJWT decodes a JWT's payload without checking it.
func claimsOfJWT(t *testing.T, token string) map[string]interface{} {
	t.Helper()
	parts := strings.Split(token, ".")
	require.Len(t, parts, 3)
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	var claims map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &claims))
	return claims
}
