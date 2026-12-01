package workflow

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

// toolsSeenBy lists x_board_claim as read-only to an organization
// principal and as a write to anyone else, x_read as read-only, x_put as an
// idempotent, non-destructive write and x_bare with no hints at all.
type toolsSeenBy struct{ api.MetaToolsDataProvider }

func (toolsSeenBy) ListToolsForContext(ctx context.Context) []mcp.Tool {
	yes, no := true, false
	_, principal := api.OrganizationPrincipalFromContext(ctx)
	return []mcp.Tool{
		{Name: "x_board_claim", Annotations: mcp.ToolAnnotation{ReadOnlyHint: &principal}},
		{Name: "x_read", Annotations: mcp.ToolAnnotation{ReadOnlyHint: &yes}},
		{Name: "x_put", Annotations: mcp.ToolAnnotation{ReadOnlyHint: &no, DestructiveHint: &no, IdempotentHint: &yes}},
		{Name: "x_bare"},
	}
}

func TestADryRunHoldsTheToolsItsStarterSeesAsWrites(t *testing.T) {
	api.RegisterMetaToolsDataProvider(toolsSeenBy{})
	t.Cleanup(func() { api.RegisterMetaToolsDataProvider(nil) })
	we := NewWorkflowExecutor(&recordingCaller{}, nil)
	dry := func(ctx context.Context) context.Context {
		return withRunCalls(ctx, &runState{RunID: "r1", DryRun: true, Next: 2})
	}
	person := dry(api.WithSubject(context.Background(), "alice"))
	principal := dry(api.WithOrganizationPrincipal(context.Background(), api.OrganizationPrincipal{Namespace: "org-a", ClientID: "org-a"}))

	assert.Nil(t, we.heldWrite(person, "read", "x_read"), "readOnlyHint true is a read")
	assert.Nil(t, we.heldWrite(principal, "claim", "x_board_claim"), "as the principal sees it")
	held := we.heldWrite(person, "claim", "x_board_claim")
	require.NotNil(t, held, "as the person sees it, readOnlyHint false")
	assert.Equal(t, api.WorkflowRunHeldWrite{IdempotencyKey: "r1/claim/1", DestructiveHint: true, Position: 2}, *held)
	assert.Equal(t, api.WorkflowRunHeldWrite{IdempotencyKey: "r1/put/1", IdempotentHint: true, Position: 2}, *we.heldWrite(person, "put", "x_put"))
	assert.NotNil(t, we.heldWrite(person, "bare", "x_bare"), "a missing hint is a write")
	assert.NotNil(t, we.heldWrite(person, "gone", "x_unknown"), "so is a tool the starter does not see")

	live := withRunCalls(context.Background(), &runState{RunID: "r2"})
	assert.Nil(t, we.heldWrite(live, "claim", "x_board_claim"), "a live run holds nothing")
	assert.Nil(t, we.heldWrite(context.Background(), "claim", "x_board_claim"), "nor does a call outside a run")
}

func TestADryRunListsItsStartersToolsOncePerDrive(t *testing.T) {
	lists := 0
	we := NewWorkflowExecutor(&recordingCaller{}, nil)
	we.listTools = func(context.Context) []mcp.Tool {
		lists++
		return nil
	}
	st := &runState{RunID: "r1", DryRun: true}
	for range 3 {
		we.heldWrite(withRunCalls(context.Background(), st), "s", "x_write")
	}
	assert.Equal(t, 1, lists)
}

func TestReservedFlags(t *testing.T) {
	args := map[string]interface{}{"_dryRun": "true", "_debug": true, "a": 1, "_other": false}
	assert.True(t, takeReservedFlag(args, api.DryRunArgKey))
	assert.True(t, takeReservedFlag(args, debugArgKey))
	assert.False(t, takeReservedFlag(args, "_missing"))
	args["_n"] = 1
	assert.False(t, takeReservedFlag(args, "_n"), "only true or \"true\"")
	assert.Equal(t, map[string]interface{}{"a": 1, "_other": false}, args, "the flags are taken out")
}

func TestStoppedAtReadsWhereADryRunStopped(t *testing.T) {
	result, _ := json.Marshal(map[string]interface{}{dryRunStoppedField: "write", api.FieldMessage: "dry run stopped at write: " + noAnswer})
	stopped := &runstore.Run{DryRun: true, Status: runstore.StatusCompleted, Result: result}
	assert.Equal(t, "write", stoppedAt(stopped))
	live := *stopped
	live.DryRun = false
	assert.Empty(t, stoppedAt(&live), "only a dry run stops at a write")
	failed := *stopped
	failed.Status = runstore.StatusFailed
	assert.Empty(t, stoppedAt(&failed))
	finished := *stopped
	finished.Result = json.RawMessage(`"done"`)
	assert.Empty(t, stoppedAt(&finished))
}

func TestADryRunAnswerAppliesToToolStepsOnly(t *testing.T) {
	wf := &api.Workflow{Name: "w", Steps: []api.WorkflowStep{
		{ID: "ok", Tool: "x_write", DryRun: map[string]interface{}{"n": 1}},
		{ID: "loop", ForEach: &api.WorkflowForEach{Items: "{{ .input.items }}", Steps: []api.WorkflowSubStep{{ID: "put", Tool: "x_put", DryRun: true}}}},
	}}
	require.NoError(t, validateLongSteps(wf))
	wf.Steps = append(wf.Steps, api.WorkflowStep{ID: "child", Workflow: "other", DryRun: "x"})
	assert.ErrorContains(t, validateLongSteps(wf), "step child: dryRun applies to a tool step only")
	wf.Steps[2] = api.WorkflowStep{ID: "fan", Parallel: []api.WorkflowSubStep{{ID: "p", Tool: "x"}}, DryRun: "x"}
	assert.ErrorContains(t, validateLongSteps(wf), "step fan: dryRun applies to a tool step only")
}
