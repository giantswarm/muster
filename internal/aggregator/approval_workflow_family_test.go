package aggregator

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/toolset"
	"github.com/giantswarm/muster/v5/pkg/toolapproval"
)

// withKubernetesFamily registers two instances of the kubernetes family,
// both offering list_pods (x_kubernetes_list_pods), with the given rules.
func withKubernetesFamily(t *testing.T, rig *workflowRig, ruleA, ruleB string) {
	t.Helper()
	ctx := context.Background()
	family := &api.MCPServerFamily{Name: "kubernetes", InstanceArg: "cluster"}
	for _, member := range []string{"k8s-a", "k8s-b"} {
		client := &countingMCPClient{mockMCPClient: mockMCPClient{tools: []mcp.Tool{{Name: "list_pods"}}}}
		require.NoError(t, rig.server.RegisterServer(ctx, ServerRegistration{Name: member, Family: family}, client))
	}
	_ = rig.server.registry.GetAllTools()
	manager := api.GetMCPServerManager().(*stubMCPServerManager)
	manager.servers["k8s-a"] = api.MCPServerInfo{Name: "k8s-a", Type: "streamable-http", Approval: &api.MCPServerApproval{Rule: ruleA}}
	manager.servers["k8s-b"] = api.MCPServerInfo{Name: "k8s-b", Type: "streamable-http", Approval: &api.MCPServerApproval{Rule: ruleB}}
}

// reportWorkflow lists the workflow with one step as filter_tools reports it.
func reportWorkflow(t *testing.T, rig *workflowRig, name string, step api.WorkflowStep) api.ToolApproval {
	t.Helper()
	rig.workflows.defs[name] = &api.Workflow{Name: name, Steps: []api.WorkflowStep{step}}
	tools := rig.server.applyApprovals(rig.ctx, []mcp.Tool{approvalCoreTool("workflow_"+name, toolset.OriginKindWorkflow)})
	got, found := approvalOf(t, tools, "workflow_"+name)
	require.True(t, found)
	return got
}

// A workflow step on a tool more than one instance offers is reported as the
// gate resolves it: the named instance's setting, or the strictest instance's
// when the step leaves the instance to the run; never as unavailable.
func TestWorkflowReport_FamilyStep(t *testing.T) {
	ask := api.ResolveConnectorApproval(&api.MCPServerApproval{Rule: toolapproval.ApprovalAsk}, "list_pods")
	allow := api.ResolveConnectorApproval(&api.MCPServerApproval{Rule: toolapproval.ApprovalAllow}, "list_pods")

	t.Run("every instance Allow reports Allow", func(t *testing.T) {
		rig := newWorkflowRig(t)
		withKubernetesFamily(t, rig, toolapproval.ApprovalAllow, toolapproval.ApprovalAllow)
		got := reportWorkflow(t, rig, "pods", api.WorkflowStep{ID: "list", Tool: "x_kubernetes_list_pods", Args: map[string]any{}})
		assert.Equal(t, allow, got)
	})
	t.Run("one instance Ask reports the strictest instance", func(t *testing.T) {
		rig := newWorkflowRig(t)
		withKubernetesFamily(t, rig, toolapproval.ApprovalAllow, toolapproval.ApprovalAsk)
		got := reportWorkflow(t, rig, "pods", api.WorkflowStep{ID: "list", Tool: "x_kubernetes_list_pods", Args: map[string]any{"cluster": "{{cluster}}"}})
		assert.Equal(t, ask, got)
	})
	t.Run("a step naming its instance reports that instance", func(t *testing.T) {
		rig := newWorkflowRig(t)
		withKubernetesFamily(t, rig, toolapproval.ApprovalAllow, toolapproval.ApprovalAsk)
		assert.Equal(t, allow, reportWorkflow(t, rig, "pods-a", api.WorkflowStep{ID: "list", Tool: "x_kubernetes_list_pods", Args: map[string]any{"cluster": "k8s-a"}}))
		assert.Equal(t, ask, reportWorkflow(t, rig, "pods-b", api.WorkflowStep{ID: "list", Tool: "x_kubernetes_list_pods", Args: map[string]any{"cluster": "k8s-b"}}))
	})
	t.Run("a step naming an instance that does not offer the tool stays unavailable", func(t *testing.T) {
		rig := newWorkflowRig(t)
		withKubernetesFamily(t, rig, toolapproval.ApprovalAllow, toolapproval.ApprovalAllow)
		got := reportWorkflow(t, rig, "pods-c", api.WorkflowStep{ID: "list", Tool: "x_kubernetes_list_pods", Args: map[string]any{"cluster": "k8s-c"}})
		assert.Equal(t, api.ToolApproval{Setting: api.ApprovalSettingAsk, Source: api.ApprovalSourceUnavailable}, got)
	})
	t.Run("an unknown step tool stays unavailable", func(t *testing.T) {
		rig := newWorkflowRig(t)
		withKubernetesFamily(t, rig, toolapproval.ApprovalAllow, toolapproval.ApprovalAllow)
		got := reportWorkflow(t, rig, "unknown", api.WorkflowStep{ID: "any", Tool: "x_unknown_anything", Args: map[string]any{}})
		assert.Equal(t, api.ToolApproval{Setting: api.ApprovalSettingAsk, Source: api.ApprovalSourceUnavailable}, got)
	})
}

// The report and the gate agree on a family step: the workflow is reported
// Ask exactly when its run asks first.
func TestWorkflowReport_FamilyStepAgreesWithTheGate(t *testing.T) {
	for _, tt := range []struct {
		name         string
		ruleA, ruleB string
		wantAsk      bool
	}{
		{"both Allow", toolapproval.ApprovalAllow, toolapproval.ApprovalAllow, false},
		{"one Ask", toolapproval.ApprovalAllow, toolapproval.ApprovalAsk, true},
		{"both Ask", toolapproval.ApprovalAsk, toolapproval.ApprovalAsk, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rig := newWorkflowRig(t)
			withKubernetesFamily(t, rig, tt.ruleA, tt.ruleB)
			step := api.WorkflowStep{ID: "list", Tool: "x_kubernetes_list_pods", Args: map[string]any{"cluster": "{{cluster}}"}}
			reported := reportWorkflow(t, rig, "pods", step)
			rig.workflows.defs["pods"].Args = map[string]api.ArgDefinition{"cluster": {Type: "string"}}

			result, err := rig.run(t, "workflow_pods", map[string]any{"cluster": "k8s-a"})
			require.NoError(t, err)
			gateAsks := approvalLink(result) != ""

			assert.Equal(t, tt.wantAsk, gateAsks, "the gate")
			assert.Equal(t, gateAsks, reported.Setting == api.ApprovalSettingAsk, "the report says what the gate does")
			assert.NotEqual(t, api.ApprovalSourceUnavailable, reported.Source)
		})
	}
}
