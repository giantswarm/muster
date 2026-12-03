package api

import (
	"strings"
	"testing"
	"time"
)

func TestValidateStepKind(t *testing.T) {
	for name, tt := range map[string]struct {
		step    WorkflowStep
		wantErr string
	}{
		"tool":            {step: WorkflowStep{ID: "s", Tool: "x"}},
		"wait":            {step: WorkflowStep{ID: "s", Wait: &WorkflowWait{}}},
		"end":             {step: WorkflowStep{ID: "s", End: true}},
		"child":           {step: WorkflowStep{ID: "s", Workflow: "w", Subject: "x"}},
		"none":            {step: WorkflowStep{ID: "s"}, wantErr: "one of tool, forEach, parallel, wait, repeat, workflow or end is required"},
		"two":             {step: WorkflowStep{ID: "s", Tool: "x", End: true}, wantErr: "tool and end are mutually exclusive"},
		"stray subject":   {step: WorkflowStep{ID: "s", Tool: "x", Subject: "y"}, wantErr: "subject applies to a workflow step only"},
		"repeat and tool": {step: WorkflowStep{ID: "s", Tool: "x", Repeat: &WorkflowRepeat{}}, wantErr: "tool and repeat are mutually exclusive"},
	} {
		t.Run(name, func(t *testing.T) {
			err := ValidateStepKind("step s", tt.step)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestValidateLongSteps(t *testing.T) {
	wait := func(w WorkflowWait) *Workflow {
		return &Workflow{Steps: []WorkflowStep{{ID: "w", Wait: &w}}}
	}
	repeat := func(r WorkflowRepeat) *Workflow {
		return &Workflow{Steps: []WorkflowStep{{ID: "top", Tool: "x"}, {ID: "r", Repeat: &r}}}
	}
	for name, tt := range map[string]struct {
		wf      *Workflow
		wantErr string
	}{
		"signal wait":      {wf: wait(WorkflowWait{Signal: "go", Timeout: "1h"})},
		"read wait":        {wf: wait(WorkflowWait{Steps: []WorkflowSubStep{{ID: "r", Tool: "x"}}, Until: "{{ true }}", Every: "30s", Timeout: "720h"})},
		"no timeout":       {wf: wait(WorkflowWait{Signal: "go"}), wantErr: "timeout is required"},
		"bad timeout":      {wf: wait(WorkflowWait{Signal: "go", Timeout: "30d"}), wantErr: "not a positive Go duration"},
		"nothing to await": {wf: wait(WorkflowWait{Timeout: "1h"}), wantErr: "until, signal or event is required"},
		"steps no until":   {wf: wait(WorkflowWait{Signal: "go", Steps: []WorkflowSubStep{{ID: "r", Tool: "x"}}, Timeout: "1h"}), wantErr: "until is required with steps"},
		"fast checks":      {wf: wait(WorkflowWait{Until: "x", Every: "1s", Timeout: "1h"}), wantErr: "at least 10s"},
		"bad signal":       {wf: wait(WorkflowWait{Signal: "go-now", Timeout: "1h"}), wantErr: "letters, digits or underscores"},
		"read loop":        {wf: wait(WorkflowWait{Until: "x", Timeout: "1h", Steps: []WorkflowSubStep{{ID: "r", ForEach: &WorkflowForEach{}}}}), wantErr: "tool is required"},
		"repeat":           {wf: repeat(WorkflowRepeat{Steps: []WorkflowStep{{ID: "b", Tool: "x"}, {ID: "e", End: true}}, Until: "x", Max: 3})},
		"repeat no max":    {wf: repeat(WorkflowRepeat{Steps: []WorkflowStep{{ID: "b", Tool: "x"}}, Until: "x"}), wantErr: "max must be between 1 and 1000"},
		"repeat no until":  {wf: repeat(WorkflowRepeat{Steps: []WorkflowStep{{ID: "b", Tool: "x"}}, Max: 1}), wantErr: "until is required"},
		"repeat no body":   {wf: repeat(WorkflowRepeat{Until: "x", Max: 1}), wantErr: "at least one step"},
		"repeat nested":    {wf: repeat(WorkflowRepeat{Steps: []WorkflowStep{{ID: "b", Repeat: &WorkflowRepeat{}}}, Until: "x", Max: 1}), wantErr: "tool, wait, workflow and end steps only"},
		"repeat id clash":  {wf: repeat(WorkflowRepeat{Steps: []WorkflowStep{{ID: "top", Tool: "x"}}, Until: "x", Max: 1}), wantErr: `step id "top" is already used`},
		"repeat bad wait":  {wf: repeat(WorkflowRepeat{Steps: []WorkflowStep{{ID: "b", Wait: &WorkflowWait{Signal: "go"}}}, Until: "x", Max: 1}), wantErr: "timeout is required"},
		"child name":       {wf: &Workflow{Steps: []WorkflowStep{{ID: "c", Workflow: "a/b"}}}, wantErr: "path separators"},
		"cancelWhen":       {wf: &Workflow{CancelWhen: &WorkflowCancelWhen{Until: "x", Every: "1m"}}},
		"cancelWhen until": {wf: &Workflow{CancelWhen: &WorkflowCancelWhen{Every: "1m"}}, wantErr: "cancelWhen: until is required"},
		"onCancel":         {wf: &Workflow{OnCancel: []WorkflowSubStep{{ID: "c"}}}, wantErr: "onCancel step c: tool is required"},
	} {
		t.Run(name, func(t *testing.T) {
			err := ValidateLongSteps(tt.wf, nil)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestCheckInterval(t *testing.T) {
	if got := CheckInterval("", false); got != 0 {
		t.Errorf("no steps, no every: %s, want none", got)
	}
	if got := CheckInterval("", true); got != DefaultWaitEvery {
		t.Errorf("steps: %s, want the default", got)
	}
	if got := CheckInterval("90s", false); got != 90*time.Second {
		t.Errorf("every: %s, want 90s", got)
	}
}

func TestVisitToolStepsWalksEveryStepThatCallsATool(t *testing.T) {
	wf := &Workflow{
		Steps: []WorkflowStep{
			{ID: "a", Tool: "x_a"},
			{ID: "w", Wait: &WorkflowWait{Steps: []WorkflowSubStep{{ID: "read", Tool: "x_read"}}}},
			{ID: "r", Repeat: &WorkflowRepeat{Steps: []WorkflowStep{
				{ID: "b", Tool: "x_b", Condition: &WorkflowCondition{Tool: "x_gate"}},
				{ID: "c", Workflow: "child"},
				{ID: "rw", Wait: &WorkflowWait{Steps: []WorkflowSubStep{{ID: "deep", Tool: "x_deep"}}}},
			}}},
			{ID: "e", End: true},
		},
		CancelWhen: &WorkflowCancelWhen{Steps: []WorkflowSubStep{{ID: "guard", Tool: "x_guard"}}},
		OnFailure:  []WorkflowSubStep{{ID: "f", Tool: "x_fail"}},
		OnCancel:   []WorkflowSubStep{{ID: "u", Tool: "x_undo"}},
	}
	var paths []string
	_ = VisitToolSteps(wf, func(s WorkflowToolStep) error {
		mark := ""
		if s.Child {
			mark = "*"
		}
		paths = append(paths, s.Path+"="+s.Tool+mark)
		return nil
	})
	want := "a=x_a w.read=x_read r.b=x_b r.c=workflow_child* r.rw.deep=x_deep cancelWhen.guard=x_guard onFailure.f=x_fail onCancel.u=x_undo"
	if got := strings.Join(paths, " "); got != want {
		t.Fatalf("visited %s\nwant    %s", got, want)
	}
	if got := strings.Join(WorkflowStepTools(wf), ","); got != "x_a,x_read,x_gate,x_b,workflow_child,x_deep,x_guard,x_fail,x_undo" {
		t.Fatalf("WorkflowStepTools = %s", got)
	}
	if steps := StepToolSteps(wf.Steps[1]); len(steps) != 1 || steps[0].Path != "w.read" {
		t.Fatalf("StepToolSteps(w) = %v, want its read step", steps)
	}
	if !IsWorkflowManagementTool("workflow_run_signal") || IsWorkflowManagementTool("workflow_deploy") {
		t.Fatal("workflow_run_signal manages runs; workflow_deploy runs a workflow")
	}
}
