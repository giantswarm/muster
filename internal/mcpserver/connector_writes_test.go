package mcpserver

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
	"github.com/giantswarm/muster/v5/pkg/logging"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/callerwrite"
	"github.com/giantswarm/muster/v5/internal/client/filesystem"
	"github.com/giantswarm/muster/v5/internal/server"
	"github.com/giantswarm/muster/v5/pkg/toolapproval"
)

func call(t *testing.T, adapter *Adapter, tool string, args map[string]interface{}) (string, bool) {
	t.Helper()
	result, err := adapter.ExecuteTool(context.Background(), tool, args)
	require.NoError(t, err)
	return resultText(t, result), result.IsError
}

// core_mcpserver_create needs approval settings, a preset or explicit ones,
// and fails without either, naming the presets.
func TestCreateRequiresApprovalSettings(t *testing.T) {
	c := &recordingClient{}
	adapter := NewAdapterWithClient(c, "test-ns")

	text, isErr := call(t, adapter, "mcpserver_create", remoteServerArgs(nil))
	require.True(t, isErr)
	assert.Contains(t, text, "recommended, allow-all, ask-all")
	assert.Empty(t, c.createdObjs)

	text, isErr = call(t, adapter, "mcpserver_create", remoteServerArgs(map[string]interface{}{"preset": "recommended", "approval": map[string]interface{}{"rule": "Ask"}}))
	require.True(t, isErr)
	assert.Contains(t, text, "not both")

	text, isErr = call(t, adapter, "mcpserver_create", remoteServerArgs(map[string]interface{}{"preset": "lenient"}))
	require.True(t, isErr)
	assert.Contains(t, text, "unknown approval preset")

	_, isErr = call(t, adapter, "mcpserver_create", remoteServerArgs(map[string]interface{}{"preset": "recommended"}))
	require.False(t, isErr)
	require.Len(t, c.createdObjs, 1)
	require.NotNil(t, c.createdObjs[0].Spec.Approval)
	assert.Equal(t, toolapproval.ApprovalAsk, c.createdObjs[0].Spec.Approval.Rule, "a server not listed yet gets the preset's rule")

	_, isErr = call(t, adapter, "mcpserver_create", remoteServerArgs(map[string]interface{}{"name": "pd", "approval": map[string]interface{}{
		"rule": "Allow", "tools": map[string]interface{}{"delete": "Block"},
	}}))
	require.False(t, isErr)
	require.Len(t, c.createdObjs, 2)
	assert.Equal(t, map[string]string{"delete": "Block"}, c.createdObjs[1].Spec.Approval.Tools)

	_, isErr = call(t, adapter, "mcpserver_create", remoteServerArgs(map[string]interface{}{"name": "closed", "approval": map[string]interface{}{"rule": "Block"}}))
	require.False(t, isErr, "a Block rule hides every tool without its own entry")
	assert.Equal(t, toolapproval.ApprovalBlock, c.createdObjs[2].Spec.Approval.Rule)

	text, isErr = call(t, adapter, "mcpserver_create", remoteServerArgs(map[string]interface{}{"name": "bad", "approval": map[string]interface{}{"rule": "Deny"}}))
	require.True(t, isErr)
	assert.Contains(t, text, "rule must be Allow, Ask or Block")
}

// Where a server is and how muster reaches it changes only through
// core_mcpserver_connect; core_mcpserver_update takes the rest.
func TestUpdateAndConnectAreSplit(t *testing.T) {
	adapter := NewAdapterWithClient(filesystem.New(t.TempDir()), "default")
	_, isErr := call(t, adapter, "mcpserver_create", remoteServerArgs(map[string]interface{}{"preset": "allow-all"}))
	require.False(t, isErr)

	text, isErr := call(t, adapter, "mcpserver_update", map[string]interface{}{"name": "kagi-search", "url": "https://elsewhere.example.com/mcp"})
	require.True(t, isErr)
	assert.Contains(t, text, "does not take url: use core_mcpserver_connect")

	text, isErr = call(t, adapter, "mcpserver_update", map[string]interface{}{"name": "kagi-search", "approval": map[string]interface{}{}})
	require.True(t, isErr)
	assert.Contains(t, text, "core_mcpserver_set_approval")

	text, isErr = call(t, adapter, "mcpserver_connect", map[string]interface{}{"name": "kagi-search", "suspended": true})
	require.True(t, isErr)
	assert.Contains(t, text, "does not take suspended: use core_mcpserver_update")

	_, isErr = call(t, adapter, "mcpserver_connect", map[string]interface{}{"name": "kagi-search", "url": "https://elsewhere.example.com/mcp"})
	require.False(t, isErr)
	_, isErr = call(t, adapter, "mcpserver_update", map[string]interface{}{"name": "kagi-search", "description": "Search"})
	require.False(t, isErr)

	info, err := adapter.GetMCPServer(context.Background(), "kagi-search")
	require.NoError(t, err)
	assert.Equal(t, "https://elsewhere.example.com/mcp", info.URL)
	assert.Equal(t, "Search", info.Description)
}

func TestSetApproval(t *testing.T) {
	adapter := NewAdapterWithClient(filesystem.New(t.TempDir()), "default")
	_, isErr := call(t, adapter, "mcpserver_create", remoteServerArgs(map[string]interface{}{"preset": "allow-all"}))
	require.False(t, isErr)

	text, isErr := call(t, adapter, "mcpserver_set_approval", map[string]interface{}{"name": "kagi-search"})
	require.True(t, isErr)
	assert.Contains(t, text, "pass preset")

	text, isErr = call(t, adapter, "mcpserver_set_approval", map[string]interface{}{"name": "kagi-search", "url": "x", "preset": "ask-all"})
	require.True(t, isErr)
	assert.Contains(t, text, "does not take url")

	_, isErr = call(t, adapter, "mcpserver_set_approval", map[string]interface{}{"name": "kagi-search", "approval": map[string]interface{}{
		"rule": "Ask", "tools": map[string]interface{}{"search": "Allow", "purge": "Block"},
	}})
	require.False(t, isErr)
	info, err := adapter.GetMCPServer(context.Background(), "kagi-search")
	require.NoError(t, err)
	assert.Equal(t, &api.MCPServerApproval{Rule: "Ask", Tools: map[string]string{"search": "Allow", "purge": "Block"}}, info.Approval)

	// A preset expands from the tools listed now: none without an
	// aggregator, so the rule alone, written out explicitly.
	_, isErr = call(t, adapter, "mcpserver_set_approval", map[string]interface{}{"name": "kagi-search", "preset": "allow-all"})
	require.False(t, isErr)
	info, err = adapter.GetMCPServer(context.Background(), "kagi-search")
	require.NoError(t, err)
	assert.Equal(t, &api.MCPServerApproval{Rule: "Allow"}, info.Approval)

	text, isErr = call(t, adapter, "mcpserver_set_approval", map[string]interface{}{"name": "missing", "preset": "allow-all"})
	require.True(t, isErr)
	assert.Contains(t, text, "not found")
}

// expectedGeneration refuses a settings write over a change made since the
// caller read the server, so two admins saving from stale reads do not lose
// one's change.
func TestSetApproval_ExpectedGeneration(t *testing.T) {
	c := &recordingClient{}
	c.existing = &musterv1alpha1.MCPServer{}
	c.existing.Name = "github"
	c.existing.Generation = 4
	adapter := NewAdapterWithClient(c, "test-ns")

	text, isErr := call(t, adapter, "mcpserver_set_approval", map[string]interface{}{"name": "github", "expectedGeneration": 3.0, "approval": map[string]interface{}{"rule": "Ask"}})
	require.True(t, isErr)
	assert.Contains(t, text, "conflict: MCP server 'github' changed since it was read (generation 4 now, expectedGeneration 3)")
	assert.Empty(t, c.updatedObjs)

	_, isErr = call(t, adapter, "mcpserver_set_approval", map[string]interface{}{"name": "github", "expectedGeneration": 4.0, "approval": map[string]interface{}{"rule": "Ask"}})
	require.False(t, isErr)
	require.Len(t, c.updatedObjs, 1)

	text, isErr = call(t, adapter, "mcpserver_set_approval", map[string]interface{}{"name": "github", "expectedGeneration": "4", "approval": map[string]interface{}{"rule": "Ask"}})
	require.True(t, isErr)
	assert.Contains(t, text, "expectedGeneration must be the integer generation")
}

// Whoever muster shows a connector to reads its whole approval, Block
// entries included, and showing it makes no request as the caller: a client
// that saves the approval it read keeps the Block entries.
func TestGetAndList_ShowTheWholeApproval(t *testing.T) {
	existing := existingServer()
	existing.Spec.Approval = &musterv1alpha1.MCPServerApproval{Rule: "Ask", Tools: map[string]string{"get": "Allow", "secret_tool": "Block"}}
	h := newCallerHarness(t, existing, nil)
	ctx := server.ContextWithIDToken(context.Background(), testJWT(t, callerwrite.DefaultKubernetesAudience))
	want := &api.MCPServerApproval{Rule: "Ask", Tools: map[string]string{"get": "Allow", "secret_tool": "Block"}}

	result, err := h.adapter.ExecuteTool(ctx, "mcpserver_get", map[string]interface{}{"name": "test-server"})
	require.NoError(t, err)
	require.False(t, result.IsError, resultText(t, result))
	assert.Equal(t, want, result.Content[0].(*api.MCPServerInfo).Approval)

	result, err = h.adapter.ExecuteTool(ctx, "mcpserver_list", map[string]interface{}{})
	require.NoError(t, err)
	require.False(t, result.IsError, resultText(t, result))
	listed := result.Content[0].(map[string]interface{})["mcpServers"].([]api.MCPServerInfo)
	require.Len(t, listed, 1)
	assert.Equal(t, want, listed[0].Approval)

	assert.Empty(t, h.tokensSeen, "showing a connector makes no request as the caller")
}

// A preset that finds no tools says that only its rule was written, and an
// empty approval object is refused: it would read as reviewed while it
// allows everything.
func TestPresetWithoutToolsAndEmptyApproval(t *testing.T) {
	c := &recordingClient{}
	adapter := NewAdapterWithClient(c, "test-ns")
	text, isErr := call(t, adapter, "mcpserver_create", remoteServerArgs(map[string]interface{}{"preset": "recommended"}))
	require.False(t, isErr)
	assert.Contains(t, text, "only the preset's rule Ask was written")

	text, isErr = call(t, adapter, "mcpserver_create", remoteServerArgs(map[string]interface{}{"name": "empty", "approval": map[string]interface{}{}}))
	require.True(t, isErr)
	assert.Contains(t, text, "approval needs a rule")
}

// core_mcpserver_list reports the governance mode, never its server lists.
func TestList_ReportsTheGovernanceMode(t *testing.T) {
	api.RegisterGovernance(api.Governance{Mode: api.GovernanceTrusted, Readable: true, Servers: []api.GovernedServer{{Server: "agent-manager", Role: api.GovernanceRoleAgentManager}}})
	t.Cleanup(func() { api.RegisterGovernance(api.Governance{}) })
	adapter := NewAdapterWithClient(filesystem.New(t.TempDir()), "test-ns")
	result, err := adapter.ExecuteTool(context.Background(), "mcpserver_list", map[string]interface{}{})
	require.NoError(t, err)
	listed := result.Content[0].(map[string]interface{})
	assert.Equal(t, "trusted", listed["governance"])
}

// The connector-write audit line never records credentials a URL carries:
// userinfo, query, fragment, matrix parameters, token-like path segments.
func TestAuditURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://user:secret@mcp.example.com/sse?api_key=k#frag": "https://mcp.example.com/sse",
		"https://mcp.example.com/mcp;token=abc123":               "https://mcp.example.com/mcp",
		"https://mcp.example.com/sse/abcDEF0123456789ghijKLMN":   "https://mcp.example.com/sse/<redacted>",
		"https://mcp.example.com/v1/organizations/mcp":           "https://mcp.example.com/v1/organizations/mcp",
		"not a url": "(not a URL)",
	} {
		assert.Equal(t, want, auditURL(raw), raw)
	}
}

// The audit line of a connector write records the redacted URL, never the
// raw one.
func TestConnectorWriteAuditRedactsTheURL(t *testing.T) {
	var buf bytes.Buffer
	logging.InitForCLI(logging.LevelInfo, &buf)
	t.Cleanup(func() { logging.InitForCLI(logging.LevelInfo, io.Discard) })
	auditConnectorWrite(context.Background(), "core_mcpserver_connect", "github", map[string]any{"name": "github", "url": "https://u:p@mcp.example.com/sse?api_key=secret"})
	line := buf.String()
	assert.Contains(t, line, "url=https://mcp.example.com/sse")
	for _, secret := range []string{"api_key", "secret", "u:p"} {
		assert.NotContains(t, line, secret)
	}
}
