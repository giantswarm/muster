package api

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMCPServerKeyKeepsTodaysNames: a server of muster's namespace, or one
// without a namespace (filesystem mode), keeps its bare name as its key and
// its exposed prefix; a server outside it always carries its namespace.
func TestMCPServerKeyKeepsTodaysNames(t *testing.T) {
	assert.Equal(t, "github", MCPServerKey("agent-platform", "github", "agent-platform"))
	assert.Equal(t, "github", MCPServerKey("", "github", "agent-platform"))
	assert.Equal(t, "org-a/github", MCPServerKey("org-a", "github", "agent-platform"))

	ns, name := SplitMCPServerKey("org-a/github")
	assert.Equal(t, "org-a", ns)
	assert.Equal(t, "github", name)
	ns, name = SplitMCPServerKey("github")
	assert.Empty(t, ns)
	assert.Equal(t, "github", name)

	ns, name = MCPServerObject("github", "agent-platform")
	assert.Equal(t, "agent-platform", ns)
	assert.Equal(t, "github", name)
	ns, name = MCPServerObject("org-a/github", "agent-platform")
	assert.Equal(t, "org-a", ns)
	assert.Equal(t, "github", name)

	assert.False(t, IsTenantMCPServerKey("github"))
	assert.True(t, IsTenantMCPServerKey("org-a/github"))
}

func TestValidateServerNamespace(t *testing.T) {
	const muster = "agent-platform"
	tests := []struct {
		name       string
		namespace  string
		server     string
		toolPrefix string
		family     *MCPServerFamily
		auth       *MCPServerAuth
		refused    error
		mentions   string
	}{
		{name: "server for everyone", namespace: muster, server: "github"},
		{name: "SSO in muster's namespace", namespace: muster, server: "kubernetes", auth: &MCPServerAuth{ForwardToken: true, RequiredAudiences: []string{"dex-k8s-authenticator"}}},
		{name: "tenant server", namespace: "org-a", server: "github", toolPrefix: "gh", auth: &MCPServerAuth{Type: MCPServerAuthTypeOAuth}},
		{name: "tenant server with an org- name", namespace: "org-a", server: "org-a-github"},
		{name: "tenant principalAudience", namespace: "org-a", server: "beekeeper", auth: &MCPServerAuth{PrincipalAudience: "beekeeper"}},
		{name: "tenant principalAudience with grantApp", namespace: "org-a", server: "beekeeper", auth: &MCPServerAuth{PrincipalAudience: "beekeeper", GrantApp: "my-workspaces-app"}},
		{name: "tenant requiredAudiences", namespace: "org-a", server: "x", auth: &MCPServerAuth{RequiredAudiences: []string{"dex-k8s-authenticator"}}, refused: ErrIdentityOutsideNamespace, mentions: "auth.requiredAudiences"},
		{name: "tenant forwardToken", namespace: "org-a", server: "x", auth: &MCPServerAuth{ForwardToken: true}, refused: ErrIdentityOutsideNamespace, mentions: "auth.forwardToken"},
		{name: "tenant forwardIdentity", namespace: "org-a", server: "x", auth: &MCPServerAuth{ForwardIdentity: true}, refused: ErrIdentityOutsideNamespace, mentions: "auth.forwardIdentity"},
		{name: "tenant tokenExchange", namespace: "org-a", server: "x", auth: &MCPServerAuth{TokenExchange: &TokenExchangeConfig{Enabled: true}}, refused: ErrIdentityOutsideNamespace, mentions: "auth.tokenExchange"},
		{name: "tenant sigv4", namespace: "org-a", server: "x", auth: &MCPServerAuth{Type: MCPServerAuthTypeSigV4}, refused: ErrIdentityOutsideNamespace, mentions: "auth.type sigv4"},
		{name: "tenant family", namespace: "org-a", server: "x", family: &MCPServerFamily{Name: "kubernetes", InstanceArg: "cluster"}, refused: ErrIdentityOutsideNamespace, mentions: "family"},
		{name: "every refused field is named", namespace: "org-a", server: "x", auth: &MCPServerAuth{ForwardToken: true, RequiredAudiences: []string{"a"}}, refused: ErrIdentityOutsideNamespace, mentions: "auth.requiredAudiences, auth.forwardToken are not allowed in namespace \"org-a\""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateServerNamespace(tt.namespace, muster, tt.family, tt.auth)
			if tt.refused == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tt.refused)
			require.ErrorContains(t, err, tt.mentions)
		})
	}
}

// TestCollectRequiredAudiencesSkipsTenantServers: a server outside muster's
// namespace adds no audience to any login, even while its refused definition
// is still listed.
func TestCollectRequiredAudiencesSkipsTenantServers(t *testing.T) {
	sso := &MCPServerAuth{ForwardToken: true, RequiredAudiences: []string{"dex-k8s-authenticator"}}
	tenant := &MCPServerAuth{ForwardToken: true, RequiredAudiences: []string{"tenant-audience"}}
	RegisterMCPServerManager(&audienceManager{servers: []MCPServerInfo{
		{Name: "kubernetes", Namespace: "agent-platform", Key: "kubernetes", Auth: sso},
		{Name: "kubernetes", Namespace: "org-a", Key: "org-a/kubernetes", Auth: tenant},
	}})
	t.Cleanup(func() { RegisterMCPServerManager(nil) })

	audiences, err := CollectRequiredAudiences(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"dex-k8s-authenticator"}, audiences)
}

// TestCollectRequiredAudiencesAddsTheLoginAudienceOfVisibility: when muster
// lists servers as the caller, every login asks for the API server's
// audience, so the session's ID token is accepted there (D9).
func TestCollectRequiredAudiencesAddsTheLoginAudienceOfVisibility(t *testing.T) {
	RegisterMCPServerManager(&audienceManager{})
	t.Cleanup(func() { RegisterMCPServerManager(nil) })
	RegisterMCPServerVisibility(loginAudience("dex-k8s-authenticator"))
	t.Cleanup(func() { RegisterMCPServerVisibility(nil) })

	audiences, err := CollectRequiredAudiences(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"dex-k8s-authenticator"}, audiences)
}

type loginAudience string

func (a loginAudience) CallerVisibility(context.Context) ServerVisibility { return AllServersVisible() }
func (a loginAudience) LoginAudience() string                             { return string(a) }

type audienceManager struct {
	MCPServerManagerHandler
	servers []MCPServerInfo
}

func (m *audienceManager) ListMCPServers(context.Context) ([]MCPServerInfo, error) {
	return m.servers, nil
}

func TestShadowingServer(t *testing.T) {
	const muster = "agent-platform"
	server := func(name, toolPrefix, family string) MCPServerInfo {
		info := MCPServerInfo{Name: name, Namespace: muster, ToolPrefix: toolPrefix}
		if family != "" {
			info.Family = &MCPServerFamily{Name: family, InstanceArg: "cluster"}
		}
		return info
	}
	tests := []struct {
		name      string
		namespace string
		servers   []MCPServerInfo
		want      string
	}{
		{name: "a name equal to the namespace", namespace: "team-a", servers: []MCPServerInfo{server("team-a", "", "")}, want: "team-a"},
		{name: "a toolPrefix equal to the namespace", namespace: "team-a", servers: []MCPServerInfo{server("github", "team-a", "")}, want: "github"},
		{name: "a toolPrefix under the namespace", namespace: "team-a", servers: []MCPServerInfo{server("github", "team-a_github", "")}, want: "github"},
		{name: "a family name under the namespace", namespace: "team-a", servers: []MCPServerInfo{server("kubernetes", "", "team-a_k8s")}, want: "kubernetes"},
		{name: "a name the namespace only starts with", namespace: "team-a", servers: []MCPServerInfo{server("team", "", "")}},
		{name: "a name that only starts with the namespace", namespace: "team-a", servers: []MCPServerInfo{server("team-ab", "", "")}},
		{name: "a toolPrefix set beside a shadowing name", namespace: "team-a", servers: []MCPServerInfo{server("team-a", "gh", "")}},
		{name: "a server of another namespace", namespace: "team-a", servers: []MCPServerInfo{{Name: "team-a", Namespace: "team-b"}}},
		{name: "a server without a namespace (filesystem mode)", namespace: "team-a", servers: []MCPServerInfo{{Name: "team-a"}}, want: "team-a"},
		{name: "the first by name of two", namespace: "team-a", servers: []MCPServerInfo{server("zeta", "team-a", ""), server("alpha", "team-a_x", "")}, want: "alpha"},
		{name: "muster's namespace is never shadowed", namespace: muster, servers: []MCPServerInfo{server(muster, "", "")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ShadowingServer(tt.namespace, "github", "", muster, tt.servers)
			assert.Equal(t, tt.want != "", ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestValidateNotShadowed(t *testing.T) {
	const muster = "agent-platform"
	list := func(servers ...MCPServerInfo) func(context.Context) ([]MCPServerInfo, error) {
		return func(context.Context) ([]MCPServerInfo, error) { return servers, nil }
	}
	err := ValidateNotShadowed(t.Context(), "team-a", "github", "", muster, list(MCPServerInfo{Name: "team-a", Namespace: muster}))
	require.ErrorIs(t, err, ErrShadowedServer)
	require.ErrorContains(t, err, `the server "team-a" of muster's namespace "agent-platform" exposes names under "team-a_"`)

	require.NoError(t, ValidateNotShadowed(t.Context(), "team-a", "github", "", muster, list(MCPServerInfo{Name: "github", Namespace: muster})))
	require.NoError(t, ValidateNotShadowed(t.Context(), muster, muster, "", muster, list(MCPServerInfo{Name: muster, Namespace: muster})))

	failing := func(context.Context) ([]MCPServerInfo, error) { return nil, errors.New("apiserver down") }
	require.ErrorContains(t, ValidateNotShadowed(t.Context(), "team-a", "github", "", muster, failing), "apiserver down")

	registerPlatformNamespaces(t, "public-agents")
	err = ValidateNotShadowed(t.Context(), "public-agents", "slack", "", muster, list(MCPServerInfo{Name: "slack", Namespace: muster}))
	require.ErrorIs(t, err, ErrShadowedServer)
	require.ErrorContains(t, err, `the server "slack" of namespace "agent-platform" exposes names that this server of the platform namespace "public-agents" would expose under "slack_"`)
}

// registerPlatformNamespaces names the platform namespaces for one test.
func registerPlatformNamespaces(t *testing.T, namespaces ...string) {
	t.Helper()
	RegisterPlatformNamespaces(namespaces)
	t.Cleanup(func() { RegisterPlatformNamespaces(nil) })
}

// TestPlatformNamespaceServersCarryNoNamespace: a server of a platform
// namespace exposes its names as a server of muster's namespace does, and
// keeps its namespace in its key; an organization's server keeps the
// namespace in both.
func TestPlatformNamespaceServersCarryNoNamespace(t *testing.T) {
	registerPlatformNamespaces(t, "public-agents")
	const muster = "agent-platform"

	assert.Equal(t, "public-agents/slack", MCPServerKey("public-agents", "slack", muster))
	assert.Equal(t, "slack", MCPServerExposedPrefix("public-agents/slack", ""))
	assert.Equal(t, "gh", MCPServerExposedPrefix("public-agents/github", "gh"))
	assert.Equal(t, "org-a_slack", MCPServerExposedPrefix("org-a/slack", ""))
}

// TestShadowingServerOfAPlatformNamespace: a server of muster's namespace
// keeps the names a server of a platform namespace would expose too: the
// overlap window of a move, where the old copy stays in muster's namespace.
// Of two platform namespaces the first by name keeps them, and an
// organization's server keeps its names against a platform server, so a
// writer of the platform namespace refuses only its own server.
func TestShadowingServerOfAPlatformNamespace(t *testing.T) {
	registerPlatformNamespaces(t, "public-agents", "shared")
	const muster = "agent-platform"
	in := func(namespace, name, toolPrefix, family string) MCPServerInfo {
		info := MCPServerInfo{Name: name, Namespace: namespace, ToolPrefix: toolPrefix}
		if family != "" {
			info.Family = &MCPServerFamily{Name: family, InstanceArg: "cluster"}
		}
		return info
	}
	tests := []struct {
		name       string
		namespace  string
		server     string
		toolPrefix string
		servers    []MCPServerInfo
		want       string
	}{
		{name: "the old copy of a moved server", namespace: "public-agents", server: "slack", servers: []MCPServerInfo{in(muster, "slack", "", "")}, want: "slack"},
		{name: "a toolPrefix equal to the server's name", namespace: "public-agents", server: "slack", servers: []MCPServerInfo{in(muster, "chat", "slack", "")}, want: "chat"},
		{name: "a prefix under the server's", namespace: "public-agents", server: "git", servers: []MCPServerInfo{in(muster, "github", "git_hub", "")}, want: "github"},
		{name: "a prefix the server's is under", namespace: "public-agents", server: "github", toolPrefix: "git_hub", servers: []MCPServerInfo{in(muster, "git", "", "")}, want: "git"},
		{name: "a family name equal to the server's prefix", namespace: "public-agents", server: "kubernetes", servers: []MCPServerInfo{in(muster, "mc-a", "", "kubernetes")}, want: "mc-a"},
		{name: "a prefix that only starts like the server's", namespace: "public-agents", server: "slack", servers: []MCPServerInfo{in(muster, "slackbot", "", "")}},
		{name: "a server of an organization's namespace", namespace: "public-agents", server: "slack", servers: []MCPServerInfo{in("org-a", "slack", "", "")}},
		{name: "the platform namespace that sorts first", namespace: "shared", server: "slack", servers: []MCPServerInfo{in("public-agents", "slack", "", "")}, want: "public-agents/slack"},
		{name: "the platform namespace that sorts last", namespace: "public-agents", server: "slack", servers: []MCPServerInfo{in("shared", "slack", "", "")}},
		{name: "an organization's server keeps its names against a platform server named like it", namespace: "public-agents", server: "org-a", servers: []MCPServerInfo{in("org-a", "github", "", "")}, want: "org-a/github"},
		{name: "an organization's server keeps its names against a platform prefix under it", namespace: "public-agents", server: "chat", toolPrefix: "org-a_chat", servers: []MCPServerInfo{in("org-a", "github", "", "")}, want: "org-a/github"},
		{name: "a platform server never takes an organization's names", namespace: "org-a", server: "github", servers: []MCPServerInfo{in("public-agents", "org-a", "", "")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ShadowingServer(tt.namespace, tt.server, tt.toolPrefix, muster, tt.servers)
			assert.Equal(t, tt.want != "", ok)
			assert.Equal(t, tt.want, got)
		})
	}
}
