package aggregator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	oauthhandler "github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/approval"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
	"github.com/giantswarm/muster/v5/pkg/logging"
	"github.com/giantswarm/muster/v5/pkg/toolapproval"
)

var (
	alice = api.SignInIdentity{Issuer: "https://dex.example.com", Subject: "alice"}
	bob   = api.SignInIdentity{Issuer: "https://dex.example.com", Subject: "bob"}
)

// countingMCPClient counts dispatches and keeps the last arguments.
type countingMCPClient struct {
	mockMCPClient
	mu    sync.Mutex
	calls map[string]int
	args  map[string]any
}

func (c *countingMCPClient) CallTool(ctx context.Context, name string, args map[string]any) (*mcp.CallToolResult, error) {
	c.mu.Lock()
	if c.calls == nil {
		c.calls = map[string]int{}
	}
	c.calls[name]++
	c.args = args
	c.mu.Unlock()
	return mcp.NewToolResultText("ran " + name), nil
}

func (c *countingMCPClient) count(name string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls[name]
}

type gateRig struct {
	server *AggregatorServer
	client *countingMCPClient
	store  *approval.MemoryStore
	ctx    context.Context
}

// newGateRig registers github (merge asks, get_issue runs, delete is
// blocked) and makes approval available: an approval store, muster's
// browser sign-in and a public URL.
func newGateRig(t *testing.T) *gateRig {
	t.Helper()
	ctx := context.Background()
	server, err := NewAggregatorServer(ctx, AggregatorConfig{Host: "localhost", Port: 0}, nil)
	require.NoError(t, err)
	client := &countingMCPClient{mockMCPClient: mockMCPClient{tools: []mcp.Tool{
		{Name: "get_issue"}, {Name: "merge_pull_request"}, {Name: "delete_repository"},
	}}}
	require.NoError(t, server.RegisterServer(ctx, ServerRegistration{Name: "github"}, client))
	_ = server.registry.GetAllTools()
	registerApprovals(t, map[string]*api.MCPServerApproval{
		"github": {Rule: toolapproval.ApprovalAsk, Tools: map[string]string{"get_issue": toolapproval.ApprovalAllow, "delete_repository": toolapproval.ApprovalBlock}},
	})
	store := approval.NewMemoryStore()
	api.RegisterApprovalStore(store)
	api.RegisterBrowserIdentity(&stubBrowserIdentity{})
	t.Cleanup(func() {
		api.RegisterApprovalStore(nil)
		api.RegisterBrowserIdentity(nil)
	})
	server.approval.page = &approval.Page{PublicURL: "https://muster.example.com"}
	return &gateRig{server: server, client: client, store: store, ctx: personContext(alice, "session-1")}
}

func personContext(identity api.SignInIdentity, session string) context.Context {
	ctx := context.Background()
	ctx = api.WithSessionID(ctx, session)
	ctx = api.WithSubject(ctx, identity.Subject)
	return api.WithSignInIdentity(ctx, identity)
}

// approvalIDOf returns the id in the approval link an answer carries.
func approvalIDOf(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	link := approvalLink(result)
	require.NotEmpty(t, link, "the call asks")
	require.True(t, result.IsError)
	parsed, err := url.Parse(link)
	require.NoError(t, err)
	assert.Equal(t, "muster.example.com", parsed.Host)
	return parsed.Path[len(approval.PathPrefix):]
}

func TestGate_AllowDispatchesBlockIsNotFound(t *testing.T) {
	rig := newGateRig(t)
	result, err := rig.server.CallToolInternal(rig.ctx, "x_github_get_issue", map[string]any{"id": 1.0})
	require.NoError(t, err)
	assert.False(t, result.IsError)
	assert.Equal(t, 1, rig.client.count("get_issue"))

	_, err = rig.server.CallToolInternal(rig.ctx, "x_github_delete_repository", map[string]any{})
	require.EqualError(t, err, "tool not found: x_github_delete_repository")
	assert.Zero(t, rig.client.count("delete_repository"))
}

func TestGate_AskApproveRunsOnce(t *testing.T) {
	rig := newGateRig(t)
	args := map[string]any{"pr": 42.0, "method": "squash"}

	result, err := rig.server.CallToolInternal(rig.ctx, "x_github_merge_pull_request", args)
	require.NoError(t, err)
	id := approvalIDOf(t, result)
	assert.Contains(t, result.Content[0].(mcp.TextContent).Text, "approval_required: Confirm Merge pull request in github.")
	assert.Zero(t, rig.client.count("merge_pull_request"), "asking runs nothing")

	again, err := rig.server.CallToolInternal(rig.ctx, "x_github_merge_pull_request", map[string]any{"method": "squash", "pr": 42.0})
	require.NoError(t, err)
	assert.Equal(t, id, approvalIDOf(t, again), "an identical call reuses the pending approval")

	request, err := rig.store.Get(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, `{"method":"squash","pr":42}`, request.Arguments)
	assert.Equal(t, api.ApprovalTarget{Kind: api.ApprovalTargetTool, Server: "github", Name: "merge_pull_request", Exposed: "x_github_merge_pull_request"}, request.Target)
	assert.Equal(t, alice, request.Identity)
	assert.Equal(t, "Merge pull request", request.Display.Title)
	assert.Equal(t, "connector", request.Display.Source)
	assert.NotEqual(t, request.ID, request.ElicitationID)

	require.NoError(t, rig.store.Decide(context.Background(), id, true, alice))
	result, err = rig.server.CallToolInternal(rig.ctx, "x_github_merge_pull_request", args)
	require.NoError(t, err)
	assert.False(t, result.IsError)
	assert.Equal(t, 1, rig.client.count("merge_pull_request"))
	assert.Equal(t, map[string]any{"method": "squash", "pr": 42.0}, rig.client.args, "the approved arguments are dispatched")

	// Single use: the next call asks again, with a new link.
	result, err = rig.server.CallToolInternal(rig.ctx, "x_github_merge_pull_request", args)
	require.NoError(t, err)
	assert.NotEqual(t, id, approvalIDOf(t, result))
	assert.Equal(t, 1, rig.client.count("merge_pull_request"))
}

func TestGate_Decline(t *testing.T) {
	rig := newGateRig(t)
	result, err := rig.server.CallToolInternal(rig.ctx, "x_github_merge_pull_request", map[string]any{"pr": 1.0})
	require.NoError(t, err)
	require.NoError(t, rig.store.Decide(context.Background(), approvalIDOf(t, result), false, alice))

	result, err = rig.server.CallToolInternal(rig.ctx, "x_github_merge_pull_request", map[string]any{"pr": 1.0})
	require.NoError(t, err)
	require.True(t, result.IsError)
	assert.Contains(t, result.Content[0].(mcp.TextContent).Text, "declined")
	assert.Zero(t, rig.client.count("merge_pull_request"))
}

// An approval runs only the call it was given for: other arguments, another
// person or Session, or a changed connector ask anew.
func TestGate_ApprovalIsBound(t *testing.T) {
	rig := newGateRig(t)
	result, err := rig.server.CallToolInternal(rig.ctx, "x_github_merge_pull_request", map[string]any{"pr": 1.0})
	require.NoError(t, err)
	id := approvalIDOf(t, result)
	require.NoError(t, rig.store.Decide(context.Background(), id, true, alice))

	for name, call := range map[string]func() (*mcp.CallToolResult, error){
		"other arguments": func() (*mcp.CallToolResult, error) {
			return rig.server.CallToolInternal(rig.ctx, "x_github_merge_pull_request", map[string]any{"pr": 2.0})
		},
		"another person": func() (*mcp.CallToolResult, error) {
			// The binding covers the person: bob on alice's Session id.
			ctx := api.WithSignInIdentity(api.WithSessionID(context.Background(), "session-1"), bob)
			return rig.server.CallToolInternal(ctx, "x_github_merge_pull_request", map[string]any{"pr": 1.0})
		},
		"another session": func() (*mcp.CallToolResult, error) {
			return rig.server.CallToolInternal(personContext(alice, "session-2"), "x_github_merge_pull_request", map[string]any{"pr": 1.0})
		},
	} {
		result, err := call()
		require.NoError(t, err, name)
		assert.NotEqual(t, id, approvalIDOf(t, result), name)
	}
	assert.Zero(t, rig.client.count("merge_pull_request"))

	manager := api.GetMCPServerManager().(*stubMCPServerManager)
	info := manager.servers["github"]
	info.Generation = 7
	manager.servers["github"] = info
	result, err = rig.server.CallToolInternal(rig.ctx, "x_github_merge_pull_request", map[string]any{"pr": 1.0})
	require.NoError(t, err)
	assert.NotEqual(t, id, approvalIDOf(t, result), "a changed connector asks again")
	assert.Zero(t, rig.client.count("merge_pull_request"))
}

func TestGate_ConcurrentRetriesConsumeOnce(t *testing.T) {
	rig := newGateRig(t)
	result, err := rig.server.CallToolInternal(rig.ctx, "x_github_merge_pull_request", map[string]any{"pr": 1.0})
	require.NoError(t, err)
	require.NoError(t, rig.store.Decide(context.Background(), approvalIDOf(t, result), true, alice))

	var ran atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			result, err := rig.server.CallToolInternal(rig.ctx, "x_github_merge_pull_request", map[string]any{"pr": 1.0})
			if err == nil && !result.IsError {
				ran.Add(1)
			}
		})
	}
	wg.Wait()
	assert.Equal(t, int32(1), ran.Load())
	assert.Equal(t, 1, rig.client.count("merge_pull_request"))
}

// Without a prerequisite every call that asks is refused with the reason;
// allowed calls still run.
func TestGate_MissingPrerequisitesRefuse(t *testing.T) {
	cases := map[string]func(*gateRig) context.Context{
		"no shared store":       func(*gateRig) context.Context { api.RegisterApprovalStore(nil); return nil },
		"no browser sign-in":    func(*gateRig) context.Context { api.RegisterBrowserIdentity(nil); return nil },
		"no public URL":         func(rig *gateRig) context.Context { rig.server.approval.page = nil; return nil },
		"no person on the call": func(*gateRig) context.Context { return personContext(api.SignInIdentity{}, "session-1") },
	}
	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			rig := newGateRig(t)
			ctx := rig.ctx
			if replaced := breakIt(rig); replaced != nil {
				ctx = replaced
			}
			_, err := rig.server.CallToolInternal(ctx, "x_github_merge_pull_request", map[string]any{"pr": 1.0})
			require.ErrorContains(t, err, "approval_unavailable: x_github_merge_pull_request asks before it runs (ask from connector)")
			assert.Zero(t, rig.client.count("merge_pull_request"))
			_, err = rig.server.CallToolInternal(ctx, "x_github_get_issue", map[string]any{})
			require.NoError(t, err)
		})
	}
}

type failingStore struct{ approval.MemoryStore }

func (*failingStore) Consume(context.Context, string) (*api.ApprovalRequest, error) {
	return nil, errors.New("valkey unavailable")
}

func TestGate_StoreOutageRefuses(t *testing.T) {
	rig := newGateRig(t)
	api.RegisterApprovalStore(&failingStore{})
	_, err := rig.server.CallToolInternal(rig.ctx, "x_github_merge_pull_request", map[string]any{"pr": 1.0})
	require.ErrorContains(t, err, "approval store cannot be reached")
	assert.NotContains(t, err.Error(), "valkey unavailable", "the store's own error stays in the log")
	assert.Zero(t, rig.client.count("merge_pull_request"))
}

// The gate is on for every call: one that reaches dispatch without passing
// call_tool asks like any other (a new call path cannot forget it), and
// Block holds for it.
func TestGate_OnByDefault(t *testing.T) {
	rig := newGateRig(t)
	unmarked := api.WithSessionID(api.WithSignInIdentity(context.Background(), alice), "session-1")
	result, err := rig.server.CallToolInternal(unmarked, "x_github_merge_pull_request", map[string]any{})
	require.NoError(t, err)
	approvalIDOf(t, result)
	assert.Zero(t, rig.client.count("merge_pull_request"), "an unmarked call asks")

	_, err = rig.server.CallToolInternal(unmarked, "x_github_delete_repository", map[string]any{})
	require.EqualError(t, err, "tool not found: x_github_delete_repository")
}

// A registered server whose MCPServer object the manager no longer finds
// (deleted, deselected) is refused, Allow and Block tools alike, and listed
// as unavailable: its settings cannot be known (security).
func TestGate_ServerObjectMissingFailsClosed(t *testing.T) {
	rig := newGateRig(t)
	manager := api.GetMCPServerManager().(*stubMCPServerManager)
	delete(manager.servers, "github")

	for _, tool := range []string{"x_github_get_issue", "x_github_merge_pull_request", "x_github_delete_repository"} {
		_, err := rig.server.CallToolInternal(rig.ctx, tool, map[string]any{})
		require.ErrorContains(t, err, "its MCPServer object cannot be found", tool)
	}
	assert.Zero(t, rig.client.count("get_issue")+rig.client.count("merge_pull_request")+rig.client.count("delete_repository"))

	tools := rig.server.applyApprovals(rig.ctx, []mcp.Tool{approvalSoloTool("github", "get_issue")})
	require.Len(t, tools, 1)
	reported, _ := api.ToolApprovalOf(tools[0])
	assert.Equal(t, api.ToolApproval{Setting: api.ApprovalSettingAsk, Source: api.ApprovalSourceUnavailable}, reported)
}

// approvalSchemaManager is a manager whose served CRD may not know
// spec.approval.
type approvalSchemaManager struct {
	*stubMCPServerManager
	problem string
}

func (m approvalSchemaManager) ApprovalSchemaProblem(context.Context) string { return m.problem }

// A CRD that does not know spec.approval makes every server tool refused
// with the reason and reported unavailable, never Allow (S-04).
func TestGate_StaleCRDRefuses(t *testing.T) {
	rig := newGateRig(t)
	stub := api.GetMCPServerManager().(*stubMCPServerManager)
	api.RegisterMCPServerManager(approvalSchemaManager{stubMCPServerManager: stub, problem: "the MCPServer CRD in this cluster does not know spec.approval"})
	t.Cleanup(func() { api.RegisterMCPServerManager(stub) })

	_, err := rig.server.CallToolInternal(rig.ctx, "x_github_get_issue", map[string]any{})
	require.ErrorContains(t, err, "approval_unavailable: the MCPServer CRD in this cluster does not know spec.approval")
	assert.Zero(t, rig.client.count("get_issue"))

	tools := rig.server.applyApprovals(rig.ctx, []mcp.Tool{approvalSoloTool("github", "get_issue")})
	reported, _ := api.ToolApprovalOf(tools[0])
	assert.Equal(t, api.ApprovalSettingAsk, reported.Setting)
	assert.Contains(t, reported.Unavailable, "does not know spec.approval")
}

// muster's own configuration asks every caller; the floors ask agents only.
func TestGate_CoreToolsAndFloors(t *testing.T) {
	rig := newGateRig(t)
	result, err := rig.server.CallToolInternal(rig.ctx, "core_config_save", map[string]any{})
	require.NoError(t, err)
	approvalIDOf(t, result)

	agent := api.WithSessionID(rig.ctx, api.ActorSessionPrefix+"session-1")
	result, err = rig.server.CallToolInternal(agent, "core_mcpserver_set_approval", map[string]any{"name": "github", "preset": "ask-all"})
	require.NoError(t, err)
	id := approvalIDOf(t, result)
	request, err := rig.store.Get(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, api.CallerKindActor, request.CallerKind)
	assert.Equal(t, "builtin", request.Display.Source)
	assert.Contains(t, request.Display.Message, "An agent wants to run")
	assert.NotEmpty(t, request.Display.Preset, "a preset shows what it writes")
}

// The approval answer reaches a client that declared URL elicitation as an
// elicitation: input_required with the random id sealed as requestState, or
// -32042 with exactly one elicitation, its elicitationId distinct from the id.
func TestGate_ApprovalElicitation(t *testing.T) {
	rig := newGateRig(t)
	call := func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return rig.server.CallToolInternal(ctx, "x_github_merge_pull_request", map[string]any{"pr": 1.0})
	}

	t.Run("2026-07-28", func(t *testing.T) {
		capabilities := urlElicitationCapabilities()
		ctx := mcpserver.WithRequestProtocolInfo(withTestCaller(rig.ctx), &mcpserver.RequestProtocolInfo{Modern: true, ProtocolVersion: mcp.ProtocolVersion20260728, ClientCapabilities: &capabilities})
		result, err := rig.server.urlElicitation()(call)(ctx, mcp.CallToolRequest{})
		require.NoError(t, err)
		require.Equal(t, mcp.ResultTypeInputRequired, result.ResultType)
		request := result.InputRequests[approvalInputKey]
		require.NotNil(t, request.Elicitation)
		assert.Equal(t, mcp.ElicitationModeURL, request.Elicitation.Mode)
		id, found := strings.CutPrefix(request.Elicitation.URL, "https://muster.example.com/approvals/")
		require.True(t, found, request.Elicitation.URL)
		assert.NotContains(t, result.RequestState, id, "the requestState is sealed")
		assert.Equal(t, "Confirm Merge pull request in github.", request.Elicitation.Message)
		assert.NotEmpty(t, request.Elicitation.ElicitationID)
		assert.NotEqual(t, id, request.Elicitation.ElicitationID)

		// Declining the prompt runs nothing; accepting goes on to the gate.
		var retry mcp.CallToolRequest
		retry.Params.InputResponses = mcp.InputResponses{approvalInputKey: mcp.NewElicitationInputResponse(mcp.ElicitationResult{ElicitationResponse: mcp.ElicitationResponse{Action: mcp.ElicitationResponseActionDecline}})}
		declined, err := rig.server.urlElicitation()(call)(ctx, retry)
		require.NoError(t, err)
		assert.True(t, declined.IsError)

		retry.Params.InputResponses = mcp.InputResponses{approvalInputKey: mcp.NewElicitationInputResponse(mcp.ElicitationResult{ElicitationResponse: mcp.ElicitationResponse{Action: mcp.ElicitationResponseActionAccept}})}
		retry.Params.RequestState = result.RequestState
		again, err := rig.server.urlElicitation()(call)(ctx, retry)
		require.NoError(t, err)
		assert.Equal(t, mcp.ResultTypeInputRequired, again.ResultType, "the client's accept is no approval")
		assert.Zero(t, rig.client.count("merge_pull_request"))
	})

	t.Run("2025-11-25", func(t *testing.T) {
		session := newLegacySession("transport-1", urlElicitationCapabilities())
		ctx := mcpserver.NewMCPServer("muster", "test").WithContext(rig.ctx, session)
		result, err := rig.server.urlElicitation()(call)(ctx, mcp.CallToolRequest{})
		require.Nil(t, result)
		var required mcp.URLElicitationRequiredError
		require.True(t, errors.As(err, &required))
		require.Len(t, required.Elicitations, 1)
		e := required.Elicitations[0]
		assert.Equal(t, mcp.ElicitationModeURL, e.Mode)
		assert.Contains(t, e.URL, "https://muster.example.com/approvals/")
		assert.NotEmpty(t, e.ElicitationID)
		assert.NotContains(t, e.URL, e.ElicitationID)
		require.NoError(t, e.Validate())
	})

	t.Run("without URL elicitation the text fallback", func(t *testing.T) {
		result, err := rig.server.urlElicitation()(call)(rig.ctx, mcp.CallToolRequest{})
		require.NoError(t, err)
		require.True(t, result.IsError)
		text := result.Content[0].(mcp.TextContent).Text
		assert.Contains(t, text, "approval_required: ")
		assert.Contains(t, text, "then run the tool again.")
	})
}

// A tool that asks carries why muster cannot ask here, so a client can say
// why its calls are refused; once approval is available it carries nothing.
func TestApplyApprovals_ReportsWhyAskingIsUnavailable(t *testing.T) {
	rig := newGateRig(t)
	tools := rig.server.applyApprovals(rig.ctx, []mcp.Tool{approvalSoloTool("github", "merge_pull_request"), approvalSoloTool("github", "get_issue")})
	for _, tool := range tools {
		approval, _ := api.ToolApprovalOf(tool)
		assert.Empty(t, approval.Unavailable, tool.Name)
	}

	api.RegisterApprovalStore(nil)
	tools = rig.server.applyApprovals(rig.ctx, []mcp.Tool{approvalSoloTool("github", "merge_pull_request"), approvalSoloTool("github", "get_issue")})
	merge, _ := api.ToolApprovalOf(tools[0])
	assert.Contains(t, merge.Unavailable, "not on Valkey")
	read, _ := api.ToolApprovalOf(tools[1])
	assert.Empty(t, read.Unavailable, "a tool that runs is unaffected")
}

// A preset is expanded once, when the call asks; the person approves that
// expansion and it is what runs. A server that marks a tool read-only
// between the page and the retry makes the retry another call, which asks
// again.
func TestGate_PresetIsBoundToItsExpansion(t *testing.T) {
	rig := newGateRig(t)
	agent := api.WithSessionID(rig.ctx, api.ActorSessionPrefix+"session-1")
	args := map[string]any{"name": "github", "preset": "recommended"}
	result, err := rig.server.CallToolInternal(agent, "core_mcpserver_set_approval", args)
	require.NoError(t, err)
	id := approvalIDOf(t, result)
	request, err := rig.store.Get(context.Background(), id)
	require.NoError(t, err)
	assert.NotContains(t, request.Arguments, "preset", "the expansion is bound, not the preset's name")
	assert.Contains(t, request.Arguments, `"merge_pull_request":"Ask"`)
	require.NoError(t, rig.store.Decide(context.Background(), id, true, alice))

	info, ok := rig.server.registry.GetServerInfo("github")
	require.True(t, ok)
	readOnly := true
	info.mu.Lock()
	for i := range info.Tools {
		info.Tools[i].Annotations.ReadOnlyHint = &readOnly
	}
	info.mu.Unlock()

	again, err := rig.server.CallToolInternal(agent, "core_mcpserver_set_approval", args)
	require.NoError(t, err)
	assert.NotEqual(t, id, approvalIDOf(t, again), "another expansion is another call")
}

// On Governed, every way an agent pauses or removes a connector asks.
func TestGate_GovernedAsksBeforePausingOrRemoving(t *testing.T) {
	api.RegisterGovernance(api.Governance{Mode: api.GovernanceGoverned, Readable: true})
	t.Cleanup(func() { api.RegisterGovernance(api.Governance{}) })
	rig := newGateRig(t)
	for i, call := range []struct {
		tool string
		args map[string]any
	}{
		{"core_service_stop", map[string]any{"name": "github"}},
		{"core_mcpserver_delete", map[string]any{"name": "github"}},
		{"core_mcpserver_update", map[string]any{"name": "github", "suspended": true}},
		{"core_mcpserver_update", map[string]any{"name": "github", "autoStart": false}},
	} {
		agent := api.WithSessionID(rig.ctx, fmt.Sprintf("%ssession-%d", api.ActorSessionPrefix, i))
		result, err := rig.server.CallToolInternal(agent, call.tool, call.args)
		require.NoError(t, err, call.tool)
		id := approvalIDOf(t, result)
		request, err := rig.store.Get(context.Background(), id)
		require.NoError(t, err)
		assert.Equal(t, api.ApprovalSourceGovernance, request.Display.Source, call.tool)
	}
}

// Every approval event carries who in full, the caller kind and the approval
// id, so a request, its decision and its use join on one id; Block
// refusals are audit events too.
func TestGate_AuditCarriesTheApprovalID(t *testing.T) {
	var buf bytes.Buffer
	logging.InitForCLI(logging.LevelInfo, &buf)
	t.Cleanup(func() { logging.InitForCLI(logging.LevelInfo, io.Discard) })
	rig := newGateRig(t)
	result, err := rig.server.CallToolInternal(rig.ctx, "x_github_merge_pull_request", map[string]any{"pr": 1.0})
	require.NoError(t, err)
	id := approvalIDOf(t, result)
	require.NoError(t, rig.store.Decide(context.Background(), id, true, alice))
	_, err = rig.server.CallToolInternal(rig.ctx, "x_github_merge_pull_request", map[string]any{"pr": 1.0})
	require.NoError(t, err)
	_, _ = rig.server.CallToolInternal(rig.ctx, "x_github_delete_repository", map[string]any{})

	logs := buf.String()
	for _, action := range []string{"approval_requested", "approval_used"} {
		line := lineWith(logs, "[AUDIT] "+action)
		require.NotEmpty(t, line, action)
		assert.Contains(t, line, "approval="+id, action)
		assert.Contains(t, line, "subject=alice", action)
		assert.Contains(t, line, "issuer=https://dex.example.com", action)
		assert.Contains(t, line, `callerKind="person bearer"`, action)
	}
	assert.Contains(t, lineWith(logs, "[AUDIT] call_refused"), "blocked by the server's approval settings")
}

func lineWith(logs, needle string) string {
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, needle) {
			return line
		}
	}
	return ""
}

// A connector whose rule is Block hides and refuses every tool without its
// own entry -- new tools included -- like a tool's own Block, in listings,
// calls and workflows; a Block beats any floor.
func TestGate_BlockRule(t *testing.T) {
	rig := newGateRig(t)
	rig.setSettings(t, &api.MCPServerApproval{Rule: toolapproval.ApprovalBlock, Tools: map[string]string{"get_issue": toolapproval.ApprovalAllow}})

	_, err := rig.server.CallToolInternal(rig.ctx, "x_github_merge_pull_request", map[string]any{})
	require.EqualError(t, err, "tool not found: x_github_merge_pull_request")
	_, err = rig.server.CallToolInternal(rig.ctx, "x_github_get_issue", map[string]any{})
	require.NoError(t, err, "a tool's own entry wins")

	tools := rig.server.applyApprovals(rig.ctx, []mcp.Tool{approvalSoloTool("github", "merge_pull_request"), approvalSoloTool("github", "get_issue")})
	require.Len(t, tools, 1)
	assert.Equal(t, "x_github_get_issue", tools[0].Name)
	assert.Zero(t, rig.client.count("merge_pull_request"))
}

func (rig *gateRig) setSettings(t *testing.T, settings *api.MCPServerApproval) {
	t.Helper()
	manager := api.GetMCPServerManager().(*stubMCPServerManager)
	info := manager.servers["github"]
	info.Approval = settings
	manager.servers["github"] = info
}

// A call that asks on a server the session must first sign in to is
// answered with the sign-in, before an approval is asked for or used: the
// person is not asked twice for one call. Driven through the
// dispatch path, so removing the check from the gate fails it (re-check
// R-C-04).
func TestGate_SignInBeforeApproval(t *testing.T) {
	a := newTestAggregatorWithPool(t)
	require.NoError(t, a.registry.RegisterPendingAuth(PendingAuthRegistration{
		ServerRegistration: ServerRegistration{Name: answerServer, ToolPrefix: answerServer},
		URL:                "https://svc.example.com/mcp",
		AuthInfo:           &AuthInfo{Issuer: answerIssuer, Scope: "repo"},
		AuthConfig:         &api.MCPServerAuth{Type: "oauth"},
	}))
	handler := &challengeCountingOAuthHandler{issuerMockOAuthHandler: issuerMockOAuthHandler{enabled: true}}
	api.RegisterOAuthHandler(handler)
	t.Cleanup(func() { api.RegisterOAuthHandler(nil) })
	ctx := context.Background()
	// The session knows the server's tools but is not signed in to it.
	require.NoError(t, a.capabilityStore.Set(ctx, answerSession, answerServer, &oauthstore.Capabilities{Tools: []mcp.Tool{{Name: "op"}}}))
	registerApprovals(t, map[string]*api.MCPServerApproval{answerServer: {Rule: toolapproval.ApprovalAsk}})
	store := approval.NewMemoryStore()
	api.RegisterApprovalStore(store)
	api.RegisterBrowserIdentity(&stubBrowserIdentity{})
	t.Cleanup(func() {
		api.RegisterApprovalStore(nil)
		api.RegisterBrowserIdentity(nil)
	})
	a.approval.page = &approval.Page{PublicURL: "https://muster.example.com"}

	call := api.WithSignInIdentity(api.WithSubject(api.WithSessionID(ctx, answerSession), answerSubject), alice)
	result, err := a.CallToolInternal(call, "x_svc_op", map[string]any{})
	require.NoError(t, err)
	require.NotNil(t, result)
	text := mcpText(result)
	assert.Contains(t, text, "auth_required")
	assert.NotContains(t, text, "approval_required", "no approval is asked for before the sign-in")
}

// An approval is bound to muster's session -- which muster keys on the
// credential's principal: issuer, subject, the OAuth client (azp) and the
// act chain -- and to the calling client the credential names, never to
// the transport session: the same client reconnecting between ask and retry
// (a new Mcp-Session-Id) runs it, another client (another azp, so another
// muster session, as the middleware produces) asks anew, and a new transport
// session does not reset a client's cap.
func TestGate_ApprovalBoundToTheClient(t *testing.T) {
	rig := newGateRig(t)
	server := mcpserver.NewMCPServer("muster", "test")
	client := func(clientID, transport string) context.Context {
		ctx := api.WithSessionID(rig.ctx, "session-"+clientID)
		ctx = oauthhandler.ContextWithUserInfo(ctx, &providers.UserInfo{ID: alice.Subject, ClientID: clientID})
		return server.WithContext(ctx, newLegacySession(transport, mcp.ClientCapabilities{}))
	}
	portal, portalReconnected := client("portal", "connection-a"), client("portal", "connection-b")
	claude := client("claude-code", "connection-c")

	result, err := rig.server.CallToolInternal(portal, "x_github_merge_pull_request", map[string]any{"pr": 1.0})
	require.NoError(t, err)
	id := approvalIDOf(t, result)
	require.NoError(t, rig.store.Decide(context.Background(), id, true, alice))

	other, err := rig.server.CallToolInternal(claude, "x_github_merge_pull_request", map[string]any{"pr": 1.0})
	require.NoError(t, err)
	assert.NotEqual(t, id, approvalIDOf(t, other), "another client of the person asks anew")
	assert.Zero(t, rig.client.count("merge_pull_request"))

	_, err = rig.server.CallToolInternal(portalReconnected, "x_github_merge_pull_request", map[string]any{"pr": 1.0})
	require.NoError(t, err)
	assert.Equal(t, 1, rig.client.count("merge_pull_request"), "the asking client runs it after reconnecting")

	for i := range 2 { // the other client now holds its cap of 3
		_, err := rig.server.CallToolInternal(claude, "x_github_merge_pull_request", map[string]any{"pr": float64(10 + i)})
		require.NoError(t, err)
	}
	_, err = rig.server.CallToolInternal(client("claude-code", "connection-d"), "x_github_merge_pull_request", map[string]any{"pr": 50.0})
	require.ErrorContains(t, err, "3 of this client's calls already wait", "a new transport session does not reset the cap")
	result, err = rig.server.CallToolInternal(portal, "x_github_merge_pull_request", map[string]any{"pr": 99.0})
	require.NoError(t, err)
	approvalIDOf(t, result)
}

// The session an approval is bound to, per credential shape (re-check
// R2-S-02): an agent's actor session as it is; a delegated token with its
// acting party; a person's token with its OAuth client; a credential naming
// no client keeps muster's session; the transport session never counts.
func TestApprovalSessionID(t *testing.T) {
	server := mcpserver.NewMCPServer("muster", "test")
	transport := func(ctx context.Context) context.Context {
		return server.WithContext(ctx, newLegacySession("transport-x", mcp.ClientCapabilities{}))
	}
	base := context.Background()
	actor := api.ActorSessionPrefix + "kagent/s1"
	for name, tc := range map[string]struct {
		ctx  context.Context
		want string
	}{
		"actor JWT": {transport(oauthhandler.ContextWithUserInfo(api.WithSessionID(base, actor), &providers.UserInfo{ClientID: "kagent"})), actor},
		"delegated token": {transport(api.WithDelegatedCaller(api.WithSessionID(base, "s-del"), api.DelegatedCaller{ActorIssuer: "https://sts.example.com", ActorChain: []string{"agent-7", "gateway"}})),
			"s-del/actor:https://sts.example.com#agent-7"},
		"person with client":    {transport(oauthhandler.ContextWithUserInfo(api.WithSessionID(base, "s-p"), &providers.UserInfo{ClientID: "portal"})), "s-p/client:portal"},
		"person without client": {transport(oauthhandler.ContextWithUserInfo(api.WithSessionID(base, "s-n"), &providers.UserInfo{})), "s-n"},
		"no credential":         {transport(api.WithSessionID(base, "s-0")), "s-0"},
	} {
		assert.Equal(t, tc.want, approvalSessionID(tc.ctx), name)
	}
}

type unreachableStore struct{ approval.MemoryStore }

func (*unreachableStore) Ping(context.Context) error { return errors.New("valkey unavailable") }

// During a store outage the listing reports why asking tools are refused,
// as it does for a missing prerequisite.
func TestApplyApprovals_ReportsAStoreOutage(t *testing.T) {
	rig := newGateRig(t)
	api.RegisterApprovalStore(&unreachableStore{})
	tools := rig.server.applyApprovals(rig.ctx, []mcp.Tool{approvalSoloTool("github", "merge_pull_request"), approvalSoloTool("github", "get_issue")})
	merge, _ := api.ToolApprovalOf(tools[0])
	assert.Equal(t, "muster's approval store cannot be reached", merge.Unavailable)
	read, _ := api.ToolApprovalOf(tools[1])
	assert.Empty(t, read.Unavailable)
}

// An organization principal is no person, so no one can decide its request:
// a call of its that asks is refused as needing a person, and nothing is
// pending; a tool that runs unasked still runs. The gate is called directly:
// which servers the principal sees has its own tests.
func TestGate_PrincipalCannotBeAsked(t *testing.T) {
	rig := newGateRig(t)
	ctx := principalContext()

	args := map[string]any{"pr": 42.0}
	_, answer, err := rig.server.gateServerTool(ctx, "x_github_merge_pull_request", "github", "merge_pull_request", args)
	requireRefusal(t, err, "x_github_merge_pull_request", api.OrganizationPrincipalCallNeedsPerson, "which needs a person to approve it")
	assert.Nil(t, answer)

	dispatched, answer, err := rig.server.gateServerTool(ctx, "x_github_get_issue", "github", "get_issue", args)
	require.NoError(t, err)
	assert.Nil(t, answer)
	assert.Equal(t, args, dispatched)

	tools := rig.server.applyApprovals(ctx, []mcp.Tool{approvalSoloTool("github", "merge_pull_request"), approvalSoloTool("github", "get_issue")})
	merge, _ := api.ToolApprovalOf(tools[0])
	assert.Contains(t, merge.Unavailable, "organization principal")
	read, _ := api.ToolApprovalOf(tools[1])
	assert.Empty(t, read.Unavailable)
}

// muster calling as itself (a durable run in its own namespace) is no person
// either: a call of its that asks answers a refusal, with no link.
func TestGate_MusterCannotBeAsked(t *testing.T) {
	rig := newGateRig(t)
	ctx := api.WithMusterCaller(context.Background())

	_, answer, err := rig.server.gateServerTool(ctx, "x_github_merge_pull_request", "github", "merge_pull_request", map[string]any{"pr": 42.0})
	require.NoError(t, err)
	require.NotNil(t, answer)
	assert.True(t, answer.IsError)
	assert.Empty(t, approvalLink(answer))
	assert.Contains(t, answer.Content[0].(mcp.TextContent).Text, "muster calling as itself is no person")
}
