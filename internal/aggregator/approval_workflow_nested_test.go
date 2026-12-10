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

// withParent adds "parent", which calls "readonly" (two Allow steps).
func withParent(rig *workflowRig) {
	rig.workflows.defs["parent"] = &api.Workflow{Name: "parent", Steps: []api.WorkflowStep{
		{ID: "child", Tool: "workflow_readonly", Args: map[string]any{}},
	}}
}

// A nested workflow's own agent setting holds for the run that calls it,
// although every step of it is Allow: Block refuses the whole run up front,
// Ask makes it ask once, and the setting is applied again when the nested
// workflow is dispatched.
func TestWorkflowGate_NestedWorkflowsOwnSetting(t *testing.T) {
	t.Run("Block refuses the parent up front", func(t *testing.T) {
		rig := newWorkflowRig(t)
		withParent(rig)
		ctx := boundAgent(rig.gateRig, &api.AgentApproval{Entries: []api.AgentApprovalEntry{{Entry: "workflow:readonly", Setting: toolapproval.ApprovalBlock}}})
		_, err := rig.server.CallToolInternal(ctx, "workflow_parent", map[string]any{})
		require.ErrorContains(t, err, "workflow parent cannot run: step tool not found: workflow_readonly")
		assert.Empty(t, rig.workflows.ran)
		assert.Zero(t, rig.client.count("get_issue"))
	})
	t.Run("Ask makes the parent ask once", func(t *testing.T) {
		rig := newWorkflowRig(t)
		withParent(rig)
		ctx := boundAgent(rig.gateRig, &api.AgentApproval{Entries: []api.AgentApprovalEntry{{Entry: "workflow:readonly", Setting: toolapproval.ApprovalAsk}}})
		result, err := rig.server.CallToolInternal(ctx, "workflow_parent", map[string]any{})
		require.NoError(t, err)
		id := approvalIDOf(t, result)
		assert.Empty(t, rig.workflows.ran, "asking runs nothing")

		require.NoError(t, rig.store.Decide(context.Background(), id, true, alice))
		_, err = rig.server.CallToolInternal(ctx, "workflow_parent", map[string]any{})
		require.NoError(t, err)
		assert.Equal(t, []string{"find", "find-again", "child"}, rig.workflows.ran)
	})
	t.Run("Block set after the check stops the nested dispatch", func(t *testing.T) {
		rig := newWorkflowRig(t)
		withParent(rig)
		settings := &api.AgentApproval{}
		ctx := boundAgent(rig.gateRig, settings)
		rig.workflows.beforeSteps = func() {
			settings.Entries = []api.AgentApprovalEntry{{Entry: "workflow:readonly", Setting: toolapproval.ApprovalBlock}}
		}
		_, err := rig.server.CallToolInternal(ctx, "workflow_parent", map[string]any{})
		require.ErrorContains(t, err, "step child: tool not found: workflow_readonly")
		assert.Zero(t, rig.client.count("get_issue"))
	})
	t.Run("Ask set after the check stops an unapproved nested dispatch", func(t *testing.T) {
		rig := newWorkflowRig(t)
		withParent(rig)
		settings := &api.AgentApproval{}
		ctx := boundAgent(rig.gateRig, settings)
		rig.workflows.beforeSteps = func() {
			settings.Entries = []api.AgentApprovalEntry{{Entry: "workflow:readonly", Setting: toolapproval.ApprovalAsk}}
		}
		_, err := rig.server.CallToolInternal(ctx, "workflow_parent", map[string]any{})
		require.ErrorContains(t, err, "step tool workflow_readonly asks before it runs")
		assert.Zero(t, rig.client.count("get_issue"))
	})
}

// A listing reports the parent with the nested workflow's own setting,
// although every step is Allow: Ask on the child reports the parent Ask,
// Block reports it blocked (an agent's Block stays listed when reporting
// for its settings).
func TestWorkflowReport_NestedWorkflowsOwnSetting(t *testing.T) {
	for _, tt := range []struct{ entry, want string }{
		{toolapproval.ApprovalAsk, api.ApprovalSettingAsk},
		{toolapproval.ApprovalBlock, api.ApprovalSettingBlock},
	} {
		t.Run(tt.entry, func(t *testing.T) {
			rig := newWorkflowRig(t)
			withParent(rig)
			report := api.WithAgentApproval(rig.ctx, &api.AgentApproval{Reporting: true, Entries: []api.AgentApprovalEntry{{Entry: "workflow:readonly", Setting: tt.entry}}})
			tools := rig.server.applyApprovals(report, []mcp.Tool{approvalCoreTool("workflow_parent", toolset.OriginKindWorkflow)})
			got, found := approvalOf(t, tools, "workflow_parent")
			require.True(t, found)
			assert.Equal(t, tt.want, got.Setting)
		})
	}
}
