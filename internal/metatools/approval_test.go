package metatools

import (
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/toolset"
)

func approved(tool mcp.Tool, approval api.ToolApproval) mcp.Tool {
	api.SetToolApproval(&tool, approval)
	return tool
}

func approvalCatalogue() *mockMetaToolsHandler {
	ask := api.ToolApproval{Setting: api.ApprovalSettingAsk, Source: api.ApprovalSourceConnector, New: true}
	allow := api.ToolApproval{Setting: api.ApprovalSettingAllow, Source: api.ApprovalSourceTool}
	return &mockMetaToolsHandler{tools: []mcp.Tool{
		approved(tagged("x_github_get_issue", toolset.ToolOrigin{Kind: toolset.OriginKindTool, Server: "github", Tool: "get_issue"}), allow),
		approved(tagged("x_github_merge", toolset.ToolOrigin{Kind: toolset.OriginKindTool, Server: "github", Tool: "merge"}), ask),
		approved(tagged("x_kubernetes_list_pods", toolset.ToolOrigin{Kind: toolset.OriginKindTool, Server: "kubernetes", Servers: []string{"k8s-a", "team-b/k8s-b"}, InstanceArg: "cluster", Tool: "list_pods"}), allow),
		approved(tagged("core_config_save", toolset.ToolOrigin{Kind: toolset.OriginKindCore}), api.ToolApproval{Setting: api.ApprovalSettingAsk, Source: api.ApprovalSourceBuiltin}),
		tagged("workflow_triage", toolset.ToolOrigin{Kind: toolset.OriginKindWorkflow}),
	}}
}

func TestFilterTools_ReportsApproval(t *testing.T) {
	defer registerMockHandler(approvalCatalogue())()
	p := NewProvider()

	resp := listTools(t, p, map[string]any{"limit": 10})
	byName := map[string]ToolInfo{}
	for _, info := range resp.Tools {
		byName[info.Name] = info
	}

	assert.Equal(t, &api.ToolApproval{Setting: api.ApprovalSettingAllow, Source: api.ApprovalSourceTool}, byName["x_github_get_issue"].Approval)
	assert.Equal(t, &api.ToolApproval{Setting: api.ApprovalSettingAsk, Source: api.ApprovalSourceConnector, New: true}, byName["x_github_merge"].Approval)
	assert.Equal(t, &api.ToolApproval{Setting: api.ApprovalSettingAsk, Source: api.ApprovalSourceBuiltin}, byName["core_config_save"].Approval)
	assert.Nil(t, byName["workflow_triage"].Approval)
}

func TestFilterTools_ApprovalWireFormat(t *testing.T) {
	defer registerMockHandler(approvalCatalogue())()
	p := NewProvider()

	result, err := p.ExecuteTool(withHeader("", false), "filter_tools", map[string]any{"pattern": "x_github_merge"})
	require.NoError(t, err)
	var raw struct {
		Tools []map[string]any `json:"tools"`
	}
	require.NoError(t, json.Unmarshal([]byte(result.Content[0].(string)), &raw))
	require.Len(t, raw.Tools, 1)
	assert.Equal(t, map[string]any{"setting": "ask", "source": "connector", "new": true}, raw.Tools[0]["approval"])
}

func TestDescribeTool_ReportsApproval(t *testing.T) {
	defer registerMockHandler(approvalCatalogue())()
	p := NewProvider()

	result, err := p.ExecuteTool(withHeader("", false), "describe_tool", map[string]any{"name": "x_github_merge"})
	require.NoError(t, err)
	require.False(t, result.IsError)
	var resp DescribeToolResponse
	require.NoError(t, json.Unmarshal([]byte(result.Content[0].(string)), &resp))
	assert.Equal(t, &api.ToolApproval{Setting: api.ApprovalSettingAsk, Source: api.ApprovalSourceConnector, New: true}, resp.Approval)

	result, err = p.ExecuteTool(withHeader("", false), "describe_tool", map[string]any{"name": "workflow_triage"})
	require.NoError(t, err)
	resp = DescribeToolResponse{}
	require.NoError(t, json.Unmarshal([]byte(result.Content[0].(string)), &resp))
	assert.Nil(t, resp.Approval)
}

// filter_tools reports the governance mode, and only the mode, to every
// caller: governed also when the configuration was unreadable.
func TestFilterTools_ReportsTheGovernanceMode(t *testing.T) {
	defer registerMockHandler(approvalCatalogue())()
	p := NewProvider()
	for _, tc := range []struct {
		governance api.Governance
		want       string
	}{
		{api.Governance{Mode: api.GovernanceTrusted, Readable: true, Servers: []api.GovernedServer{{Server: "agent-manager", Role: api.GovernanceRoleAgentManager}}}, "trusted"},
		{api.Governance{Mode: api.GovernanceGoverned, Readable: true}, "governed"},
		{api.Governance{}, "governed"},
	} {
		api.RegisterGovernance(tc.governance)
		result, err := p.ExecuteTool(withHeader("", false), "filter_tools", map[string]any{"pattern": "x_github_merge"})
		require.NoError(t, err)
		var raw map[string]any
		require.NoError(t, json.Unmarshal([]byte(result.Content[0].(string)), &raw))
		assert.Equal(t, tc.want, raw["governance"])
		assert.NotContains(t, result.Content[0].(string), "agent-manager", "server lists are not reported")
	}
	api.RegisterGovernance(api.Governance{})
}
