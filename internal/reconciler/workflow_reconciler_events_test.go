package reconciler

import (
	"context"
	"strings"
	"testing"

	"github.com/giantswarm/muster/v5/internal/api"
)

// TestWorkflowReconciler_SubscriptionsNeedAnOrganization reconciles a
// Workflow with subscriptions in muster's namespace and in an
// organization's: it is invalid in the first, with the reason in its
// status, valid in the second, and the manager's subscriptions follow both.
func TestWorkflowReconciler_SubscriptionsNeedAnOrganization(t *testing.T) {
	mgr := NewMockWorkflowManager()
	mgr.organizations = map[string]bool{"org-bumblebee": true}
	mgr.AddWorkflow(&api.Workflow{
		Name:          "sdlc",
		Steps:         []api.WorkflowStep{{ID: "s", Tool: "x"}},
		Subscriptions: []api.WorkflowSubscription{{Event: "x_board_item_changed"}},
	})
	for _, tt := range []struct {
		namespace string
		invalid   string
	}{
		{namespace: "muster", invalid: `subscriptions are valid only in a namespace with an organization principal, which muster subscribes and runs as; namespace "muster" has none`},
		{namespace: "org-bumblebee"},
	} {
		updater := NewMockStatusUpdater()
		r := NewWorkflowReconciler(mgr).WithStatusUpdater(updater, "muster")
		result := r.Reconcile(context.Background(), ReconcileRequest{Type: ResourceTypeWorkflow, Name: "sdlc", Namespace: tt.namespace, Attempt: 1})
		status := updater.LastUpdatedWorkflow.Status
		if tt.invalid == "" {
			if result.Error != nil || !status.Valid {
				t.Fatalf("%s: want valid, got %v %v", tt.namespace, result.Error, status.ValidationErrors)
			}
			continue
		}
		if result.Error == nil || !strings.Contains(result.Error.Error(), tt.invalid) {
			t.Fatalf("%s: error %v, want %q", tt.namespace, result.Error, tt.invalid)
		}
		if status.Valid || len(status.ValidationErrors) != 1 || status.ValidationErrors[0] != tt.invalid {
			t.Fatalf("%s: status %+v", tt.namespace, status)
		}
	}
	if mgr.changed != 2 {
		t.Fatalf("WorkflowsChanged called %d times, want 2", mgr.changed)
	}
}
