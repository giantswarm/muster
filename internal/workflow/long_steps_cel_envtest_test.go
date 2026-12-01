package workflow

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	kubernetesclient "github.com/giantswarm/muster/v5/internal/client/kubernetes"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// TestLongStepsCELEnvtest applies Workflows with wait, repeat, workflow and
// end steps, cancelWhen and onCancel to a real API server: the CRD with its
// validation rules installs within the API server's CEL cost budget, a
// well-formed definition is admitted and read back intact, and a step that
// is not exactly one kind, a repeat body step likewise, a timeout that is no
// Go duration and a repeat without max are rejected at apply time. What the
// rules leave out to stay within that budget -- a wait with nothing to wait
// for, a subject without a workflow -- api.ValidateLongSteps holds.
//
// Requires envtest binaries: run via `make test-envtest`, which resolves
// KUBEBUILDER_ASSETS with setup-envtest. Skipped otherwise.
func TestLongStepsCELEnvtest(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run via `make test-envtest`")
	}
	testEnv := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "helm", "muster", "crds")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := testEnv.Start()
	// A control plane that started but refused the CRDs is stopped too.
	t.Cleanup(func() {
		if err := testEnv.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})
	require.NoError(t, err, "start envtest: the CRD installs")
	k8s, err := kubernetesclient.New(cfg)
	require.NoError(t, err)

	read := []musterv1alpha1.WorkflowNestedStep{{ID: "status", Tool: "x_ci"}}
	wait := &musterv1alpha1.WorkflowWait{Steps: read, Until: "{{ .results.status.green }}", Every: "5m", Signal: "proof", Timeout: "720h"}
	repeat := &musterv1alpha1.WorkflowRepeat{Until: "{{ true }}", Max: 3, Steps: []musterv1alpha1.WorkflowRepeatStep{
		{ID: "change", Workflow: "sdlc-change", Subject: "{{ .input.pr }}"},
		{ID: "decision", Wait: &musterv1alpha1.WorkflowWait{Signal: "decision", Timeout: "24h"}},
		{ID: "stop", End: true},
		{ID: "note", Tool: "x_note"},
	}}
	tests := []struct {
		name     string
		spec     musterv1alpha1.WorkflowSpec
		rejected string
	}{
		{name: "long", spec: musterv1alpha1.WorkflowSpec{
			Steps: []musterv1alpha1.WorkflowStep{
				{ID: "ci", Wait: wait}, {ID: "loop", Repeat: repeat}, {ID: "child", Workflow: "other", Subject: "x"}, {ID: "done", End: true},
			},
			CancelWhen: &musterv1alpha1.WorkflowCancelWhen{Steps: read, Until: "{{ false }}", Every: "10m"},
			OnCancel:   []musterv1alpha1.WorkflowNestedStep{{ID: "unclaim", Tool: "x_unclaim"}},
		}},
		{name: "events", spec: musterv1alpha1.WorkflowSpec{
			Steps: []musterv1alpha1.WorkflowStep{{ID: "ci", Wait: &musterv1alpha1.WorkflowWait{
				Event: &musterv1alpha1.WorkflowEvent{Name: "x_ci_finished", Arguments: map[string]apiextensionsv1.JSON{"pr": {Raw: []byte(`"{{ .input.pr }}"`)}}},
				Until: "{{ .event.data.green }}", Timeout: "24h",
			}}},
			CancelWhen: &musterv1alpha1.WorkflowCancelWhen{Event: &musterv1alpha1.WorkflowEvent{Name: "x_issue_closed"}, Until: "{{ true }}"},
			Subscriptions: []musterv1alpha1.WorkflowSubscription{{
				Event: "x_pro_board_item_changed", Arguments: map[string]apiextensionsv1.JSON{"status": {Raw: []byte(`"Up Next"`)}},
				When: "{{ .event.data.ready }}", Subject: "{{ .event.data.key }}", Args: map[string]apiextensionsv1.JSON{"item": {Raw: []byte(`"{{ .event.data.url }}"`)}},
			}},
			Concurrency: []musterv1alpha1.WorkflowConcurrency{{Key: "{{ .input.owner }}", Max: 2}, {Key: "{{ .input.repo }}", Max: 1}},
		}},
		{name: "concurrency-max-zero", spec: musterv1alpha1.WorkflowSpec{Steps: []musterv1alpha1.WorkflowStep{{ID: "s", Tool: "x"}},
			Concurrency: []musterv1alpha1.WorkflowConcurrency{{Key: "k"}}}, rejected: "spec.concurrency[0].max"},
		{name: "tool-and-wait", spec: musterv1alpha1.WorkflowSpec{Steps: []musterv1alpha1.WorkflowStep{{ID: "s", Tool: "x", Wait: wait}}},
			rejected: "exactly one of tool, forEach, parallel, wait, repeat, workflow or end must be set"},
		{name: "end-false", spec: musterv1alpha1.WorkflowSpec{Steps: []musterv1alpha1.WorkflowStep{{ID: "s", End: false}}},
			rejected: "exactly one of tool, forEach, parallel, wait, repeat, workflow or end must be set"},
		{name: "wait-bad-timeout", spec: musterv1alpha1.WorkflowSpec{Steps: []musterv1alpha1.WorkflowStep{{ID: "s", Wait: &musterv1alpha1.WorkflowWait{Signal: "go", Timeout: "30d"}}}},
			rejected: "spec.steps[0].wait.timeout"},
		{name: "repeat-body-two-kinds", spec: musterv1alpha1.WorkflowSpec{Steps: []musterv1alpha1.WorkflowStep{{ID: "s", Repeat: &musterv1alpha1.WorkflowRepeat{
			Until: "x", Max: 1, Steps: []musterv1alpha1.WorkflowRepeatStep{{ID: "b", Tool: "x", End: true}},
		}}}}, rejected: "exactly one of tool, wait, workflow or end must be set"},
		{name: "repeat-max-zero", spec: musterv1alpha1.WorkflowSpec{Steps: []musterv1alpha1.WorkflowStep{{ID: "s", Repeat: &musterv1alpha1.WorkflowRepeat{
			Until: "x", Steps: []musterv1alpha1.WorkflowRepeatStep{{ID: "b", Tool: "x"}},
		}}}}, rejected: "spec.steps[0].repeat.max"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wf := &musterv1alpha1.Workflow{ObjectMeta: metav1.ObjectMeta{Name: tt.name, Namespace: "default"}, Spec: tt.spec}
			err := k8s.Create(t.Context(), wf)
			if tt.rejected != "" {
				require.True(t, apierrors.IsInvalid(err), "want an admission rejection, got %v", err)
				require.ErrorContains(t, err, tt.rejected)
				return
			}
			require.NoError(t, err)
			got := &musterv1alpha1.Workflow{}
			require.NoError(t, k8s.Get(t.Context(), client.ObjectKeyFromObject(wf), got))
			require.Equal(t, tt.spec.Steps, got.Spec.Steps)
			require.Equal(t, tt.spec.CancelWhen, got.Spec.CancelWhen)
			require.Equal(t, tt.spec.OnCancel, got.Spec.OnCancel)
			require.Equal(t, tt.spec.Subscriptions, got.Spec.Subscriptions)
			require.Equal(t, tt.spec.Concurrency, got.Spec.Concurrency)
		})
	}
}
