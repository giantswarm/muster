package workflow

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

// longWorkflow uses every step that makes a run wait, loop, start a child
// or end, and cancelWhen and onCancel.
func longWorkflow() *api.Workflow {
	return &api.Workflow{
		Name: "sdlc",
		Steps: []api.WorkflowStep{
			{ID: "ci", Wait: &api.WorkflowWait{
				Steps: []api.WorkflowSubStep{{ID: "status", Tool: "x_ci", Args: map[string]interface{}{"pr": "{{ .input.pr }}"}}},
				Every: "5m", Signal: "proof", Until: "{{ .results.status.green }}", Timeout: "720h",
			}, AllowFailure: true},
			{ID: "implement", Repeat: &api.WorkflowRepeat{
				Steps: []api.WorkflowStep{
					{ID: "change", Workflow: "sdlc-change", Subject: "{{ .input.pr }}", Args: map[string]interface{}{"round": "{{ .repeat.round }}"}},
					{ID: "decision", Wait: &api.WorkflowWait{Signal: "decision", Timeout: "24h"}},
					{ID: "give-up", End: true, Condition: &api.WorkflowCondition{Template: "{{ .signals.decision.data.stop }}"}},
					{ID: "note", Tool: "x_note", JQ: ".ok"},
				},
				Until: "{{ eq .results.change.status \"completed\" }}",
				Max:   3,
			}},
			{ID: "done", End: true},
		},
		CancelWhen: &api.WorkflowCancelWhen{
			Steps: []api.WorkflowSubStep{{ID: "issue", Tool: "x_issue"}},
			Every: "10m", Until: "{{ .results.issue.closed }}",
		},
		OnCancel: []api.WorkflowSubStep{{ID: "unclaim", Tool: "x_unclaim"}},
	}
}

func TestWorkflowCRDRoundTripKeepsLongSteps(t *testing.T) {
	a := &Adapter{}
	wf := longWorkflow()
	back := a.convertCRDToWorkflow(a.convertWorkflowToCRD(wf))
	// The conversion gives a step without arguments empty ones: compare as
	// JSON, which leaves both out.
	assert.JSONEq(t, jsonOf(t, wf.Steps), jsonOf(t, back.Steps))
	assert.JSONEq(t, jsonOf(t, wf.CancelWhen), jsonOf(t, back.CancelWhen))
	assert.JSONEq(t, jsonOf(t, wf.OnCancel), jsonOf(t, back.OnCancel))

	plain := a.convertCRDToWorkflow(a.convertWorkflowToCRD(&api.Workflow{Name: "p", Steps: []api.WorkflowStep{{ID: "s", Tool: "x"}}}))
	assert.Nil(t, plain.CancelWhen)
	assert.Nil(t, plain.OnCancel, "a workflow without them gets none")
}

func jsonOf(t *testing.T, v interface{}) string {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return string(raw)
}

func TestConvertToWorkflowReadsLongSteps(t *testing.T) {
	args := map[string]interface{}{
		"name": "sdlc",
		"steps": []interface{}{
			map[string]interface{}{"id": "ci", "allowFailure": true, "wait": map[string]interface{}{
				"steps": []interface{}{map[string]interface{}{"id": "status", "tool": "x_ci", "args": map[string]interface{}{"pr": "{{ .input.pr }}"}}},
				"every": "5m", "signal": "proof", "until": "{{ .results.status.green }}", "timeout": "720h",
			}},
			map[string]interface{}{"id": "implement", "repeat": map[string]interface{}{
				"steps": []interface{}{
					map[string]interface{}{"id": "change", "workflow": "sdlc-change", "subject": "{{ .input.pr }}", "args": map[string]interface{}{"round": "{{ .repeat.round }}"}},
					map[string]interface{}{"id": "decision", "wait": map[string]interface{}{"signal": "decision", "timeout": "24h"}},
					map[string]interface{}{"id": "give-up", "end": true, "condition": map[string]interface{}{"template": "{{ .signals.decision.data.stop }}"}},
					map[string]interface{}{"id": "note", "tool": "x_note", "jq": ".ok"},
				},
				"until": "{{ eq .results.change.status \"completed\" }}",
				"max":   float64(3),
			}},
			map[string]interface{}{"id": "done", "end": true},
		},
		"cancelWhen": map[string]interface{}{
			"steps": []interface{}{map[string]interface{}{"id": "issue", "tool": "x_issue"}},
			"every": "10m", "until": "{{ .results.issue.closed }}",
		},
		"onCancel": []interface{}{map[string]interface{}{"id": "unclaim", "tool": "x_unclaim"}},
	}
	wf, err := convertToWorkflow(args)
	require.NoError(t, err)
	want := longWorkflow()
	assert.Equal(t, want.Steps, wf.Steps)
	assert.Equal(t, want.CancelWhen, wf.CancelWhen)
	assert.Equal(t, want.OnCancel, wf.OnCancel)
	require.NoError(t, (&Adapter{}).ValidateWorkflowFromStructured(args))
	err = api.ParseRequest(args, &api.WorkflowCreateRequest{})
	require.NoError(t, err, "core_workflow_create takes them")
}

func TestStructuredLongStepsAreValidated(t *testing.T) {
	for name, tt := range map[string]struct {
		step    map[string]interface{}
		wantErr string
	}{
		"wait not an object":  {step: map[string]interface{}{"id": "w", "wait": "soon"}, wantErr: "wait must be an object"},
		"wait timeout type":   {step: map[string]interface{}{"id": "w", "wait": map[string]interface{}{"timeout": 5}}, wantErr: "timeout must be a string"},
		"wait without until":  {step: map[string]interface{}{"id": "w", "wait": map[string]interface{}{"timeout": "1h"}}, wantErr: "until, signal or event is required"},
		"repeat without body": {step: map[string]interface{}{"id": "r", "repeat": map[string]interface{}{"until": "x", "max": float64(1)}}, wantErr: "steps is required"},
		"repeat max zero":     {step: map[string]interface{}{"id": "r", "repeat": map[string]interface{}{"until": "x", "max": float64(0), "steps": []interface{}{map[string]interface{}{"id": "b", "tool": "x"}}}}, wantErr: "max must be an integer between 1 and 1000"},
		"end not a bool":      {step: map[string]interface{}{"id": "e", "end": "yes"}, wantErr: "end must be a boolean"},
		"two kinds":           {step: map[string]interface{}{"id": "e", "end": true, "tool": "x"}, wantErr: "mutually exclusive"},
		"bad condition":       {step: map[string]interface{}{"id": "e", "end": true, "condition": map[string]interface{}{"tool": "x"}}, wantErr: "requires expect or expectNot"},
	} {
		t.Run(name, func(t *testing.T) {
			err := (&Adapter{}).ValidateWorkflowFromStructured(map[string]interface{}{"name": "bad", "steps": []interface{}{tt.step}})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
	err := (&Adapter{}).ValidateWorkflowFromStructured(map[string]interface{}{
		"name": "bad", "steps": []interface{}{map[string]interface{}{"id": "s", "tool": "x"}},
		"cancelWhen": map[string]interface{}{"every": "1m"},
	})
	assert.ErrorContains(t, err, "cancelWhen: until is required")
}

func TestCreateToolSchemaDescribesLongSteps(t *testing.T) {
	step := getWorkflowStepsSchema()[api.SchemaKeyItems].(map[string]interface{})
	properties := step[api.SchemaKeyProperties].(map[string]interface{})
	for _, kind := range []string{"wait", "repeat", "workflow", "subject", "end"} {
		assert.Contains(t, properties, kind)
	}
	body := properties["repeat"].(map[string]interface{})[api.SchemaKeyProperties].(map[string]interface{})[api.FieldSteps].(map[string]interface{})[api.SchemaKeyItems].(map[string]interface{})
	bodyProperties := body[api.SchemaKeyProperties].(map[string]interface{})
	for _, kind := range []string{"forEach", "parallel", "repeat"} {
		assert.NotContains(t, bodyProperties, kind, "a repeat body holds no %s", kind)
	}
	assert.Contains(t, bodyProperties, "wait")
	assert.Contains(t, properties, fieldDryRun, "a tool step's dryRun answer")
	assert.Contains(t, bodyProperties, fieldDryRun)
	names := map[string]bool{}
	for _, arg := range longWorkflowArgs() {
		names[arg.Name] = true
	}
	assert.Equal(t, map[string]bool{"cancelWhen": true, "onCancel": true, "concurrency": true, "dryRun": true}, names)
}
