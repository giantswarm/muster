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
		"subscription":        {wf: &Workflow{Subscriptions: []WorkflowSubscription{{Event: "x_board_item_changed", Subject: "{{ .event.data.key }}"}}}},
		"no event subscribed": {wf: &Workflow{Subscriptions: []WorkflowSubscription{{Subject: "x"}}}, wantErr: "subscriptions[0]: event is required"},
		"too many subs":       {wf: &Workflow{Subscriptions: many(MaxWorkflowSubscriptions + 1)}, wantErr: "subscriptions: at most 20, this workflow has 21"},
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
	subscribing := &Workflow{Namespace: "muster", Subscriptions: []WorkflowSubscription{{Event: "x"}}}
	if err := ValidateWorkflowNamespace(subscribing, true); err != nil {
		t.Fatalf("subscriptions in an organization's namespace: %v", err)
	}
	err := ValidateWorkflowNamespace(subscribing, false)
	if err == nil || !strings.Contains(err.Error(), `subscriptions are valid only in a namespace with an organization principal`) || !strings.Contains(err.Error(), `"muster"`) {
		t.Fatalf("error %v", err)
	}
	if err := ValidateWorkflowNamespace(&Workflow{}, false); err != nil {
		t.Fatalf("no subscriptions are valid anywhere: %v", err)
	}
}
