package aggregator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/metatools"
	"github.com/giantswarm/muster/v5/internal/toolset"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

var bumblebeePrincipal = api.OrganizationPrincipal{
	Organization:    "bumblebee",
	Namespace:       "org-bumblebee",
	ClientID:        "bumblebee-principal",
	Issuer:          "https://dex.example.com",
	Toolset:         []string{"server:org-bumblebee/beekeeper"},
	MusterNamespace: "muster",
}

func principalContext() context.Context {
	ctx := api.WithSubject(context.Background(), bumblebeePrincipal.Subject())
	ctx = api.WithSessionID(ctx, bumblebeePrincipal.SessionID())
	ctx = toolset.ContextWithBound(ctx, bumblebeePrincipal.Toolset)
	return api.WithOrganizationPrincipal(ctx, bumblebeePrincipal)
}

// recordingGate is a toolset gate that refuses the names in refuse.
type recordingGate struct {
	asked  []string
	refuse map[string]bool
}

func (g *recordingGate) RefuseOutsideToolset(_ context.Context, name string, _ map[string]any) error {
	g.asked = append(g.asked, name)
	if g.refuse[name] {
		return errors.New(`tool "` + name + `" is outside the toolset [server:org-bumblebee/beekeeper] bound to the session`)
	}
	return nil
}

// requireRefusal checks err is the principal's call refusal of tool, of kind,
// with a reason containing want.
func requireRefusal(t *testing.T, err error, tool, kind, want string) {
	t.Helper()
	var refusal *api.OrganizationPrincipalCallRefusal
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, tool, refusal.Tool)
	require.Equal(t, kind, refusal.Kind)
	require.Contains(t, refusal.Reason, want)
	require.Equal(t, refusal.Reason, err.Error())
}

func useGate(t *testing.T, g api.ToolsetGate) {
	t.Helper()
	api.RegisterToolsetGate(g)
	t.Cleanup(func() { api.RegisterToolsetGate(nil) })
}

func TestPrincipalCoreRefusal(t *testing.T) {
	tests := map[string]string{
		"core_auth_login":                      "signs a person in or out",
		"core_auth_logout":                     "signs a person in or out",
		"core_auth_status":                     "signs a person in or out",
		"core_mcpserver_create":                "changes muster's own configuration",
		"core_workflow_update":                 "changes muster's own configuration",
		"core_service_restart":                 "changes muster's own configuration",
		"core_config_update_aggregator":        "changes muster's own configuration",
		"core_mcpserver_detect":                "changes muster's own configuration",
		"core_mcpserver_list":                  "",
		"core_workflow_run_get":                "",
		"core_events":                          "",
		"workflow_triage":                      "",
		"x_org-bumblebee_beekeeper_offer_task": "",
	}
	for name, want := range tests {
		t.Run(name, func(t *testing.T) {
			err := principalCoreRefusal(bumblebeePrincipal, name)
			if want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, want)
			require.ErrorContains(t, err, "client:bumblebee-principal, the principal of organization bumblebee, is no person")
		})
	}
}

func TestPrincipalServerRefusal(t *testing.T) {
	exchange := &api.TokenExchangeConfig{Enabled: true, DexTokenEndpoint: "https://dex.example.com/token"}
	tests := map[string]struct {
		auth *api.MCPServerAuth
		want string
	}{
		"no per-session authentication": {},
		"forwardToken":                  {auth: &api.MCPServerAuth{ForwardToken: true}, want: "is reached with the caller's own token (forwardToken or forwardIdentity)"},
		"forwardIdentity": {auth: &api.MCPServerAuth{Type: api.MCPServerAuthTypeOAuth, ForwardIdentity: true, AuthorizationServer: &api.MCPServerAuthAuthorizationServer{Issuer: "https://github.com/login/oauth"}},
			want: "is reached with the caller's own token (forwardToken or forwardIdentity)"},
		"tokenExchange": {auth: &api.MCPServerAuth{TokenExchange: exchange}, want: "is reached with the caller's own token, exchanged (tokenExchange)"},
		"providerApps":  {auth: &api.MCPServerAuth{ForwardToken: true, ProviderApps: []string{"github"}}, want: "receives a person's App grants (providerApps)"},
		"a sign-in":     {auth: &api.MCPServerAuth{Type: api.MCPServerAuthTypeOAuth}, want: "needs a person's sign-in"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			err := principalServerRefusal(bumblebeePrincipal, &ServerInfo{Name: "org-bumblebee/agent-manager", AuthConfig: tt.auth})
			if tt.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "server org-bumblebee/agent-manager "+tt.want)
			require.ErrorContains(t, err, "which needs a person")
		})
	}
	require.NoError(t, principalServerRefusal(bumblebeePrincipal, nil))
}

// registerSignInServer registers a server that waits for a person's sign-in.
func registerSignInServer(t *testing.T, a *AggregatorServer, name, namespace string) {
	t.Helper()
	require.NoError(t, a.registry.RegisterPendingAuth(PendingAuthRegistration{
		ServerRegistration: ServerRegistration{Name: name, Namespace: namespace},
		URL:                "http://agent-manager.local/mcp",
		AuthInfo:           &AuthInfo{},
		AuthConfig:         &api.MCPServerAuth{Type: api.MCPServerAuthTypeOAuth},
	}))
	t.Cleanup(func() { _ = a.registry.Deregister(name) })
}

func TestRefuseForPrincipal(t *testing.T) {
	var buf bytes.Buffer
	logging.InitForCLI(logging.LevelInfo, &buf)
	t.Cleanup(func() { logging.InitForCLI(logging.LevelInfo, os.Stderr) })
	a := &AggregatorServer{registry: NewServerRegistry("x")}
	registerSignInServer(t, a, "org-bumblebee/agent-manager", "org-bumblebee")
	ownerName := "x_org-bumblebee_agent-manager_start_session"
	if owner, ok := a.registry.DeclaredOwnerOf(ownerName, nil); !ok || owner != "org-bumblebee/agent-manager" {
		t.Fatalf("test setup: %s is owned by %q, %t", ownerName, owner, ok)
	}

	t.Run("a server of its namespace that needs a person", func(t *testing.T) {
		gate := &recordingGate{}
		useGate(t, gate)
		err := a.refuseForPrincipal(principalContext(), bumblebeePrincipal, ownerName, nil)
		requireRefusal(t, err, ownerName, api.OrganizationPrincipalCallNeedsPerson,
			"server org-bumblebee/agent-manager needs a person's sign-in, which needs a person: client:bumblebee-principal, the principal of organization bumblebee, is no person")
		require.Empty(t, gate.asked, "a person-only server is refused before the toolset")
		require.Contains(t, buf.String(), "action=organization_principal_call outcome=failure subject=client:bumblebee-principal target="+ownerName)
	})
	t.Run("a core tool that needs a person", func(t *testing.T) {
		useGate(t, &recordingGate{})
		requireRefusal(t, a.refuseForPrincipal(principalContext(), bumblebeePrincipal, "core_auth_login", nil), "core_auth_login",
			api.OrganizationPrincipalCallNeedsPerson, `tool "core_auth_login" signs a person in or out, which needs a person`)
	})
	t.Run("outside the toolset", func(t *testing.T) {
		gate := &recordingGate{refuse: map[string]bool{"x_org-bumblebee_pro_list_issues": true}}
		useGate(t, gate)
		requireRefusal(t, a.refuseForPrincipal(principalContext(), bumblebeePrincipal, "x_org-bumblebee_pro_list_issues", nil), "x_org-bumblebee_pro_list_issues",
			api.OrganizationPrincipalCallOutsideToolset, `tool "x_org-bumblebee_pro_list_issues" is outside the toolset [server:org-bumblebee/beekeeper] bound to the session`)
		require.Equal(t, []string{"x_org-bumblebee_pro_list_issues"}, gate.asked)
	})
	t.Run("inside the toolset", func(t *testing.T) {
		gate := &recordingGate{}
		useGate(t, gate)
		require.NoError(t, a.refuseForPrincipal(principalContext(), bumblebeePrincipal, "x_org-bumblebee_beekeeper_offer_task", nil))
		require.Equal(t, []string{"x_org-bumblebee_beekeeper_offer_task"}, gate.asked)
	})
	t.Run("without a toolset gate nothing runs", func(t *testing.T) {
		useGate(t, nil)
		requireRefusal(t, a.refuseForPrincipal(principalContext(), bumblebeePrincipal, "x_org-bumblebee_beekeeper_offer_task", nil), "x_org-bumblebee_beekeeper_offer_task",
			api.OrganizationPrincipalCallOutsideToolset, `tool "x_org-bumblebee_beekeeper_offer_task": muster cannot check it against the toolset of client:bumblebee-principal, so it does not run`)
	})
	t.Run("a server of another namespace is left to the dispatch", func(t *testing.T) {
		registerSignInServer(t, a, "org-other/agent-manager", "org-other")
		gate := &recordingGate{}
		useGate(t, gate)
		require.NoError(t, a.refuseForPrincipal(principalContext(), bumblebeePrincipal, "x_org-other_agent-manager_start_session", nil))
	})
}

// Every call made as the principal is gated where every call is
// dispatched, so a workflow's steps and muster's runs are too.
func TestCallToolInternalGatesThePrincipal(t *testing.T) {
	a := &AggregatorServer{registry: NewServerRegistry("x")}
	gate := &recordingGate{refuse: map[string]bool{"x_org-bumblebee_pro_merge": true}}
	useGate(t, gate)
	_, err := a.CallToolInternal(principalContext(), "core_auth_login", map[string]any{"server": "github"})
	requireRefusal(t, err, "core_auth_login", api.OrganizationPrincipalCallNeedsPerson, "signs a person in or out")
	_, err = a.CallToolInternal(principalContext(), "x_org-bumblebee_pro_merge", nil)
	requireRefusal(t, err, "x_org-bumblebee_pro_merge", api.OrganizationPrincipalCallOutsideToolset, "outside the toolset")
}

func publicPrincipalTestServer(t *testing.T, a *AggregatorServer) *mcpserver.MCPServer {
	t.Helper()
	prevMeta, prevData, prevGate := api.GetMetaTools(), api.GetMetaToolsDataProvider(), api.GetToolsetGate()
	metatools.NewAdapter().Register()
	api.RegisterMetaToolsDataProvider(a)
	t.Cleanup(func() {
		api.RegisterMetaTools(prevMeta)
		api.RegisterMetaToolsDataProvider(prevData)
		api.RegisterToolsetGate(prevGate)
	})

	srv := mcpserver.NewMCPServer("muster", "test")
	srv.AddTools(a.createToolsFromProviders()...)
	return srv
}

func TestPublicCallToolPrincipalAudience(t *testing.T) {
	backend := newBeekeeperBackend(t, false)
	usePrincipals(t, &tokenPrincipals{audiences: listing(backend.URL)})
	a := newPrincipalAudienceAggregator(t, backend.URL)
	srv := publicPrincipalTestServer(t, a)
	ctx := srv.WithContext(principalContext(), newLegacySession("transport-1", mcp.ClientCapabilities{}))
	request := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"call_tool","arguments":{"name":%q}}}`, beekeeperTool)
	raw, err := json.Marshal(srv.HandleMessage(ctx, []byte(request)))
	require.NoError(t, err)
	var reply struct {
		Result *mcp.CallToolResult `json:"result"`
	}
	require.NoError(t, json.Unmarshal(raw, &reply))
	require.NotNil(t, reply.Result, string(raw))
	require.False(t, reply.Result.IsError, string(raw))
	require.Contains(t, string(raw), "offered")
	requireOnlyThePrincipalsToken(t, backend, mcp.MethodToolsCall)
}

func TestPublicCallToolPrincipalRefusals(t *testing.T) {
	var audit bytes.Buffer
	logging.InitForCLI(logging.LevelInfo, &audit)
	t.Cleanup(func() { logging.InitForCLI(logging.LevelInfo, os.Stderr) })

	a := newPrincipalAudienceAggregator(t, beekeeperURL)
	usePrincipals(t, &tokenPrincipals{})
	srv := publicPrincipalTestServer(t, a)
	ctx := srv.WithContext(principalContext(), newLegacySession("transport-1", mcp.ClientCapabilities{}))
	for _, tc := range []struct{ tool, kind, reason string }{
		{"core_auth_login", "needs-person", `tool "core_auth_login" signs a person in or out, which needs a person: client:bumblebee-principal, the principal of organization bumblebee, is no person`},
		{beekeeperTool, "principal-audience-not-allowed", `principalAudience "beekeeper" may not be sent to https://beekeeper.example.com/mcp: not in aggregator.oauth.server.principalAudiences`},
		{"core_service_list", "outside-toolset", `tool "core_service_list" is outside the toolset [server:org-bumblebee/beekeeper] bound to the session`},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			audit.Reset()
			request := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"call_tool","arguments":{"name":%q}}}`, tc.tool)
			raw, err := json.Marshal(srv.HandleMessage(ctx, []byte(request)))
			require.NoError(t, err)
			var reply struct {
				Error  json.RawMessage     `json:"error"`
				Result *mcp.CallToolResult `json:"result"`
			}
			require.NoError(t, json.Unmarshal(raw, &reply))
			require.Empty(t, reply.Error, string(raw))
			require.NotNil(t, reply.Result)
			assert.True(t, reply.Result.IsError)
			assert.Equal(t, []mcp.Content{mcp.NewTextContent(tc.reason)}, reply.Result.Content)
			assert.Equal(t, 1, strings.Count(audit.String(), "[AUDIT] action=organization_principal_call"))
			assert.Contains(t, audit.String(), "outcome=failure subject=client:bumblebee-principal target="+tc.tool+" details=organization=bumblebee namespace=org-bumblebee")
			require.NotNil(t, reply.Result.Meta)
			assert.Equal(t, tc.kind, reply.Result.Meta.AdditionalFields["io.giantswarm.muster/refusalKind"])
		})
	}
}

func TestPrincipalTools(t *testing.T) {
	a := &AggregatorServer{registry: NewServerRegistry("x")}
	registerSignInServer(t, a, "org-bumblebee/agent-manager", "org-bumblebee")
	tool := func(name, server string) mcp.Tool {
		t := mcp.Tool{Name: name}
		if server != "" {
			toolset.SetToolOrigin(&t, toolset.ToolOrigin{Kind: toolset.OriginKindTool, Server: server})
		}
		return t
	}
	tools := []mcp.Tool{
		tool("core_auth_login", ""),
		tool("core_mcpserver_list", ""),
		tool("core_workflow_create", ""),
		tool("workflow_triage", ""),
		tool("x_org-bumblebee_agent-manager_start_session", "org-bumblebee/agent-manager"),
		tool("x_org-bumblebee_beekeeper_offer_task", "org-bumblebee/beekeeper"),
	}
	var names []string
	for _, kept := range a.principalTools(bumblebeePrincipal, tools) {
		names = append(names, kept.Name)
	}
	require.Equal(t, []string{"core_mcpserver_list", "workflow_triage", "x_org-bumblebee_beekeeper_offer_task"}, names)
}

func TestPrincipalNeedsNoSignIn(t *testing.T) {
	a := &AggregatorServer{registry: NewServerRegistry("x")}
	registerSignInServer(t, a, "org-bumblebee/agent-manager", "org-bumblebee")
	require.Empty(t, a.ListServersRequiringAuth(principalContext()))
}

func TestNewSessionClientRefusesThePrincipal(t *testing.T) {
	a := &AggregatorServer{registry: NewServerRegistry("x")}
	info := &ServerInfo{Name: "org-bumblebee/agent-manager", AuthConfig: &api.MCPServerAuth{Type: api.MCPServerAuthTypeOAuth}}
	_, err := a.newSessionClient(principalContext(), info, bumblebeePrincipal.SessionID(), bumblebeePrincipal.Subject(), false)
	require.ErrorContains(t, err, "needs a person's sign-in")
}

func TestDispatchLineNamesThePrincipal(t *testing.T) {
	attrs := principalAttrs(principalContext())
	got := map[string]string{}
	for _, attr := range attrs {
		got[attr.Key] = attr.Value.String()
	}
	require.Equal(t, map[string]string{"principal": "client:bumblebee-principal", "organization": "bumblebee", "namespace": "org-bumblebee"}, got)
	require.Empty(t, principalAttrs(context.Background()))
}

// While its server for the principal has no connection on the principal's
// session, the principal's call fails as the server being unavailable, not as
// outside a toolset that names the server: the toolset sees listed tools only.
// Once the server is connected, a tool the toolset refuses stays refused.
func TestPrincipalCallToAnUnavailableServer(t *testing.T) {
	t.Run("not connected", func(t *testing.T) {
		usePrincipals(t, &tokenPrincipals{audiences: listing(beekeeperURL)})
		a := newPrincipalAudienceAggregator(t, beekeeperURL)
		useGate(t, &recordingGate{refuse: map[string]bool{beekeeperTool: true}})
		_, err := a.CallToolInternal(principalContext(), beekeeperTool, nil)
		require.EqualError(t, err, `server org-bumblebee/beekeeper is unavailable, so tool "`+beekeeperTool+`" did not run: muster could not connect to it`)
		var refusal *api.OrganizationPrincipalCallRefusal
		require.False(t, errors.As(err, &refusal), "an unavailable server is no refusal")
	})
	t.Run("connected", func(t *testing.T) {
		backend := newBeekeeperBackend(t, false)
		usePrincipals(t, &tokenPrincipals{audiences: listing(backend.URL)})
		a := newPrincipalAudienceAggregator(t, backend.URL)
		a.connectPrincipalServers(principalContext(), bumblebeePrincipal)
		useGate(t, &recordingGate{refuse: map[string]bool{beekeeperTool: true}})
		_, err := a.CallToolInternal(principalContext(), beekeeperTool, nil)
		requireRefusal(t, err, beekeeperTool, api.OrganizationPrincipalCallOutsideToolset, "outside the toolset")
	})
}

// A server for an organization's principal waits for no sign-in at its
// registration, and its log line does not send anyone to core_auth_login.
func TestRegisterPendingAuthNamesAServerForAnOrganizationsPrincipal(t *testing.T) {
	var buf bytes.Buffer
	logging.InitForCLI(logging.LevelInfo, &buf)
	t.Cleanup(func() { logging.InitForCLI(logging.LevelInfo, os.Stderr) })
	r := NewServerRegistry("x")
	require.NoError(t, r.RegisterPendingAuth(PendingAuthRegistration{
		ServerRegistration: ServerRegistration{Name: "org-bumblebee/beekeeper", Namespace: "org-bumblebee"},
		URL:                beekeeperURL,
		AuthConfig:         &api.MCPServerAuth{PrincipalAudience: "beekeeper"},
	}))
	require.Contains(t, buf.String(), "Registered server for an organization's principal: org-bumblebee/beekeeper")
	require.NotContains(t, buf.String(), "core_auth_login")
}
