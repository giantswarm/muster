package metatools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/toolset"
)

// connectorAdminManager is an MCPServer manager that answers
// IsConnectorAdmin per namespace, as Kubernetes RBAC does, from a fixed set
// keyed by the server key's namespace ("" for muster's own), counting the
// reviews per namespace.
type connectorAdminManager struct {
	api.MCPServerManagerHandler
	admins  map[string]bool
	failing map[string]bool
	reviews map[string]int
}

func (m *connectorAdminManager) IsConnectorAdmin(_ context.Context, server string) (bool, error) {
	namespace, _ := api.SplitMCPServerKey(server)
	m.reviews[namespace]++
	if m.failing[namespace] {
		return true, errors.New("review failed")
	}
	return m.admins[namespace], nil
}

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

func registerConnectorAdmins(t *testing.T, admins, failing map[string]bool) *connectorAdminManager {
	t.Helper()
	manager := &connectorAdminManager{admins: admins, failing: failing, reviews: map[string]int{}}
	api.RegisterMCPServerManager(manager)
	t.Cleanup(func() { api.RegisterMCPServerManager(nil) })
	return manager
}

func TestFilterTools_ReportsApprovalAndConnectorAdmin(t *testing.T) {
	defer registerMockHandler(approvalCatalogue())()
	manager := registerConnectorAdmins(t, map[string]bool{"": true}, nil)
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

	require.NotNil(t, byName["x_github_get_issue"].ConnectorAdmin)
	assert.True(t, *byName["x_github_get_issue"].ConnectorAdmin)
	require.NotNil(t, byName["x_kubernetes_list_pods"].ConnectorAdmin)
	assert.False(t, *byName["x_kubernetes_list_pods"].ConnectorAdmin, "a family tool needs every member")
	assert.Nil(t, byName["core_config_save"].ConnectorAdmin)
	assert.Nil(t, byName["workflow_triage"].ConnectorAdmin)

	assert.Equal(t, map[string]int{"": 1, "team-b": 1}, manager.reviews, "each namespace is reviewed once per request")
}

func TestFilterTools_ApprovalWireFormat(t *testing.T) {
	defer registerMockHandler(approvalCatalogue())()
	registerConnectorAdmins(t, map[string]bool{"": true}, nil)
	p := NewProvider()

	result, err := p.ExecuteTool(withHeader("", false), "filter_tools", map[string]any{"pattern": "x_github_merge"})
	require.NoError(t, err)
	var raw struct {
		Tools []map[string]any `json:"tools"`
	}
	require.NoError(t, json.Unmarshal([]byte(result.Content[0].(string)), &raw))
	require.Len(t, raw.Tools, 1)
	assert.Equal(t, map[string]any{"setting": "ask", "source": "connector", "new": true}, raw.Tools[0]["approval"])
	assert.Equal(t, true, raw.Tools[0]["connectorAdmin"])
}

func TestFilterTools_FailedReviewIsNoConnectorAdmin(t *testing.T) {
	defer registerMockHandler(approvalCatalogue())()
	registerConnectorAdmins(t, nil, map[string]bool{"": true})
	resp := filterTools(t, NewProvider(), map[string]any{"pattern": "x_github_get_issue"})
	require.Len(t, resp.Tools, 1)
	require.NotNil(t, resp.Tools[0].ConnectorAdmin)
	assert.False(t, *resp.Tools[0].ConnectorAdmin)
}

func TestFilterTools_NoConnectorAdminWithoutAReviewer(t *testing.T) {
	defer registerMockHandler(approvalCatalogue())()
	api.RegisterMCPServerManager(nil)
	resp := filterTools(t, NewProvider(), map[string]any{"pattern": "x_github_get_issue"})
	require.Len(t, resp.Tools, 1)
	assert.Nil(t, resp.Tools[0].ConnectorAdmin)
	assert.NotNil(t, resp.Tools[0].Approval)
}

func TestDescribeTool_ReportsApprovalAndConnectorAdmin(t *testing.T) {
	defer registerMockHandler(approvalCatalogue())()
	registerConnectorAdmins(t, map[string]bool{"": false}, nil)
	p := NewProvider()

	result, err := p.ExecuteTool(withHeader("", false), "describe_tool", map[string]any{"name": "x_github_merge"})
	require.NoError(t, err)
	require.False(t, result.IsError)
	var resp DescribeToolResponse
	require.NoError(t, json.Unmarshal([]byte(result.Content[0].(string)), &resp))
	assert.Equal(t, &api.ToolApproval{Setting: api.ApprovalSettingAsk, Source: api.ApprovalSourceConnector, New: true}, resp.Approval)
	require.NotNil(t, resp.ConnectorAdmin)
	assert.False(t, *resp.ConnectorAdmin)

	result, err = p.ExecuteTool(withHeader("", false), "describe_tool", map[string]any{"name": "workflow_triage"})
	require.NoError(t, err)
	resp = DescribeToolResponse{}
	require.NoError(t, json.Unmarshal([]byte(result.Content[0].(string)), &resp))
	assert.Nil(t, resp.Approval)
	assert.Nil(t, resp.ConnectorAdmin)
}

// A fleet tool names one server per installation, all in one namespace:
// describing it reviews that namespace once, not once per server.
func TestDescribeTool_ReviewsAFleetToolsNamespaceOnce(t *testing.T) {
	members := make([]string, 25)
	for i := range members {
		members[i] = fmt.Sprintf("mc-%02d-kubernetes", i)
	}
	allow := api.ToolApproval{Setting: api.ApprovalSettingAllow, Source: api.ApprovalSourceTool}
	defer registerMockHandler(&mockMetaToolsHandler{tools: []mcp.Tool{
		approved(tagged("x_kubernetes_get", toolset.ToolOrigin{Kind: toolset.OriginKindTool, Server: "kubernetes", Servers: members, InstanceArg: "management_cluster", Tool: "get"}), allow),
	}})()
	manager := registerConnectorAdmins(t, map[string]bool{"": true}, nil)

	result, err := NewProvider().ExecuteTool(withHeader("", false), "describe_tool", map[string]any{"name": "x_kubernetes_get"})
	require.NoError(t, err)
	require.False(t, result.IsError)
	var resp DescribeToolResponse
	require.NoError(t, json.Unmarshal([]byte(result.Content[0].(string)), &resp))
	require.NotNil(t, resp.ConnectorAdmin)
	assert.True(t, *resp.ConnectorAdmin)
	assert.Equal(t, map[string]int{"": 1}, manager.reviews)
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
