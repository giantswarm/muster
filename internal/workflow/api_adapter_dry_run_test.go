package workflow

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

// answered is a tool step with a dryRun answer.
func answered(id string) api.WorkflowSubStep {
	return api.WorkflowSubStep{ID: id, Tool: "x_" + id, DryRun: map[string]interface{}{"id": id, "n": float64(1)}}
}

func TestWorkflowCRDRoundTripKeepsDryRun(t *testing.T) {
	a := &Adapter{}
	wf := &api.Workflow{
		Name: "dry", DryRun: true,
		Steps: []api.WorkflowStep{
			{ID: "top", Tool: "x_top", DryRun: "{{ .input.x }}"},
			{ID: "each", ForEach: &api.WorkflowForEach{Items: "{{ .input.items }}", Steps: []api.WorkflowSubStep{
				answered("body"),
				{ID: "inner", ForEach: &api.WorkflowForEach{Items: "{{ .vars.item.list }}", As: "x", Steps: []api.WorkflowSubStep{answered("nested")}}},
			}}},
			{ID: "both", Parallel: []api.WorkflowSubStep{answered("left")}},
			{ID: "ci", Wait: &api.WorkflowWait{Steps: []api.WorkflowSubStep{answered("read")}, Until: "{{ true }}", Timeout: "1h"}},
			{ID: "loop", Repeat: &api.WorkflowRepeat{Until: "{{ true }}", Max: 2, Steps: []api.WorkflowStep{{ID: "round", Tool: "x_round", DryRun: []interface{}{"a"}}}}},
		},
		OnFailure:  []api.WorkflowSubStep{answered("undo")},
		CancelWhen: &api.WorkflowCancelWhen{Until: "{{ false }}", Steps: []api.WorkflowSubStep{answered("check")}},
		OnCancel:   []api.WorkflowSubStep{answered("unclaim")},
	}
	crd := a.convertWorkflowToCRD(wf)
	assert.True(t, crd.Spec.DryRun)
	back := a.convertCRDToWorkflow(crd)
	assert.True(t, back.DryRun)
	assert.JSONEq(t, jsonOf(t, wf.Steps), jsonOf(t, back.Steps))
	assert.JSONEq(t, jsonOf(t, wf.OnFailure), jsonOf(t, back.OnFailure))
	assert.JSONEq(t, jsonOf(t, wf.CancelWhen), jsonOf(t, back.CancelWhen))
	assert.JSONEq(t, jsonOf(t, wf.OnCancel), jsonOf(t, back.OnCancel))

	plain := a.convertWorkflowToCRD(&api.Workflow{Name: "p", Steps: []api.WorkflowStep{{ID: "s", Tool: "x"}}})
	assert.False(t, plain.Spec.DryRun)
	assert.Nil(t, plain.Spec.Steps[0].DryRun, "a step without an answer keeps none, not null")
}

func TestConvertToWorkflowReadsDryRun(t *testing.T) {
	wf, err := convertToWorkflow(map[string]interface{}{
		"name": "dry", "dryRun": true,
		"steps": []interface{}{
			map[string]interface{}{"id": "open", "tool": "x_open", "dryRun": map[string]interface{}{"number": 1}},
			map[string]interface{}{"id": "fan", "parallel": []interface{}{
				map[string]interface{}{"id": "put", "tool": "x_put", "dryRun": "ok"},
			}},
		},
	})
	require.NoError(t, err)
	assert.True(t, wf.DryRun)
	assert.Equal(t, map[string]interface{}{"number": 1}, wf.Steps[0].DryRun)
	assert.Equal(t, "ok", wf.Steps[1].Parallel[0].DryRun)

	_, err = convertToWorkflow(map[string]interface{}{"name": "dry", "dryRun": "yes", "steps": []interface{}{}})
	assert.ErrorContains(t, err, "dryRun must be a boolean")

	err = (&Adapter{}).ValidateWorkflowFromStructured(map[string]interface{}{
		"name": "bad", "steps": []interface{}{map[string]interface{}{"id": "end", "end": true, "dryRun": 1}},
	})
	assert.ErrorContains(t, err, "dryRun applies to a tool step only")
}
