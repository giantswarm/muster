package api

import (
	"strings"
	"testing"
)

func TestValidateWorkflowEvents(t *testing.T) {
	event := &WorkflowEvent{Name: "x_ci_finished", Arguments: map[string]interface{}{"pr": "{{ .input.pr }}"}}
	wait := func(w WorkflowWait) *Workflow {
		return &Workflow{Steps: []WorkflowStep{{ID: "w", Wait: &w}}}
	}
	many := func(n int) []WorkflowSubscription {
		return make([]WorkflowSubscription, n)
	}
	for name, tt := range map[string]struct {
		wf      *Workflow
		wantErr string
	}{
		"event wait":          {wf: wait(WorkflowWait{Event: event, Until: "{{ .event.data.green }}", Timeout: "1h"})},
		"any occurrence":      {wf: wait(WorkflowWait{Event: event, Timeout: "1h"})},
		"event without name":  {wf: wait(WorkflowWait{Event: &WorkflowEvent{}, Timeout: "1h"}), wantErr: "event: name is required"},
		"event and signal":    {wf: wait(WorkflowWait{Event: event, Signal: "go", Timeout: "1h"}), wantErr: "excludes steps, every and signal"},
		"event and steps":     {wf: wait(WorkflowWait{Event: event, Until: "x", Steps: []WorkflowSubStep{{ID: "r", Tool: "x"}}, Timeout: "1h"}), wantErr: "excludes steps"},
		"cancelWhen event":    {wf: &Workflow{CancelWhen: &WorkflowCancelWhen{Event: event, Until: "x"}}},
		"cancelWhen and read": {wf: &Workflow{CancelWhen: &WorkflowCancelWhen{Event: event, Until: "x", Every: "1m"}}, wantErr: "excludes steps and every"},
		"cancelWhen unnamed":  {wf: &Workflow{CancelWhen: &WorkflowCancelWhen{Event: &WorkflowEvent{}, Until: "x"}}, wantErr: "cancelWhen: event: name is required"},
		"on":                  {wf: &Workflow{On: []WorkflowSubscription{{Event: "x_board_item_changed", Subject: "{{ .event.data.key }}"}}}},
		"on without event":    {wf: &Workflow{On: []WorkflowSubscription{{Subject: "x"}}}, wantErr: "on[0]: event is required"},
		"too many on":         {wf: &Workflow{On: many(MaxWorkflowSubscriptions + 1)}, wantErr: "at most 20 subscriptions"},
		"concurrency":         {wf: &Workflow{Concurrency: []WorkflowConcurrency{{Key: "{{ .input.owner }}", Max: 2}}}},
		"concurrency no key":  {wf: &Workflow{Concurrency: []WorkflowConcurrency{{Key: " ", Max: 2}}}, wantErr: "concurrency[0]: key is required"},
		"concurrency no max":  {wf: &Workflow{Concurrency: []WorkflowConcurrency{{Key: "k"}}}, wantErr: "max must be between 1 and 10000"},
		"too many limits":     {wf: &Workflow{Concurrency: make([]WorkflowConcurrency, MaxConcurrencyLimits+1)}, wantErr: "at most 10 limits"},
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

func TestValidateWorkflowNamespace(t *testing.T) {
	on := &Workflow{Namespace: "muster", On: []WorkflowSubscription{{Event: "x"}}}
	if err := ValidateWorkflowNamespace(on, true); err != nil {
		t.Fatalf("on: in an organization's namespace: %v", err)
	}
	err := ValidateWorkflowNamespace(on, false)
	if err == nil || !strings.Contains(err.Error(), `on: is valid only in a namespace with an organization principal`) || !strings.Contains(err.Error(), `"muster"`) {
		t.Fatalf("error %v", err)
	}
	if err := ValidateWorkflowNamespace(&Workflow{}, false); err != nil {
		t.Fatalf("no on: is valid anywhere: %v", err)
	}
}
