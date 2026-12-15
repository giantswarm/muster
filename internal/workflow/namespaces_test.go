package workflow

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/client"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// namespacedClient keeps Workflows per namespace, as Kubernetes does.
type namespacedClient struct {
	client.MusterClient
	workflows map[string][]musterv1alpha1.Workflow
	// unlistable are the namespaces whose Workflows fail to list.
	unlistable map[string]error
}

func (c *namespacedClient) IsKubernetesMode() bool { return true }

func (c *namespacedClient) GetWorkflow(_ context.Context, name, namespace string) (*musterv1alpha1.Workflow, error) {
	for _, wf := range c.workflows[namespace] {
		if wf.Name == name {
			return wf.DeepCopy(), nil
		}
	}
	return nil, apierrors.NewNotFound(schema.GroupResource{Group: "muster.giantswarm.io", Resource: "workflows"}, name)
}

func (c *namespacedClient) ListWorkflows(_ context.Context, namespace string) ([]musterv1alpha1.Workflow, error) {
	if err := c.unlistable[namespace]; err != nil {
		return nil, err
	}
	return c.workflows[namespace], nil
}

// crdWorkflow is a Workflow CR of one tool step.
func crdWorkflow(namespace, name string, spec musterv1alpha1.WorkflowSpec) musterv1alpha1.Workflow {
	if len(spec.Steps) == 0 {
		spec.Steps = []musterv1alpha1.WorkflowStep{{ID: "s", Tool: "x_tool"}}
	}
	return musterv1alpha1.Workflow{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Spec: spec}
}

// viewOf sees the servers, and Workflows, of the given namespaces only.
type viewOf struct{ namespaces []string }

func (v viewOf) CallerVisibility(context.Context) api.ServerVisibility {
	return api.ServersOfNamespacesVisible("muster", v.namespaces)
}

func (viewOf) LoginAudience() string { return "" }

func organizationAdapter(t *testing.T) *Adapter {
	t.Helper()
	api.RegisterOrganizationPrincipals(principals{})
	t.Cleanup(func() { api.RegisterOrganizationPrincipals(nil) })
	raw := func(s string) apiextensionsv1.JSON { return apiextensionsv1.JSON{Raw: []byte(`"` + s + `"`)} }
	cl := &namespacedClient{workflows: map[string][]musterv1alpha1.Workflow{
		"muster": {crdWorkflow("muster", "deploy", musterv1alpha1.WorkflowSpec{})},
		"org-a": {crdWorkflow("org-a", "sdlc", musterv1alpha1.WorkflowSpec{
			Subscriptions: []musterv1alpha1.WorkflowSubscription{{
				Event: "x_board_item_changed", Arguments: map[string]apiextensionsv1.JSON{"board": raw("b1")},
				Subject: "{{ .event.data.key }}", Args: map[string]apiextensionsv1.JSON{"item": raw("{{ .event.data.key }}")},
			}},
			Concurrency: []musterv1alpha1.WorkflowConcurrency{{Key: "{{ .input.owner }}", Max: 2}},
			CancelWhen:  &musterv1alpha1.WorkflowCancelWhen{Event: &musterv1alpha1.WorkflowEvent{Name: "x_issue_closed"}, Until: "true"},
			Steps: []musterv1alpha1.WorkflowStep{{ID: "ci", Wait: &musterv1alpha1.WorkflowWait{
				Event:   &musterv1alpha1.WorkflowEvent{Name: "x_ci_finished", Arguments: map[string]apiextensionsv1.JSON{"pr": raw("{{ .input.pr }}")}},
				Timeout: "1h",
			}}},
		})},
		"org-b": {crdWorkflow("org-b", "elsewhere", musterv1alpha1.WorkflowSpec{})},
	}}
	return NewAdapterWithClient(cl, "muster", &recordingCaller{}, nil, "")
}

func TestWorkflowsOfOrganizationsAreSeenAsTheirServersAre(t *testing.T) {
	a := organizationAdapter(t)
	ctx := context.Background()

	assert.Equal(t, []string{"org-a"}, a.organizationNamespaces(), "a namespace without a principal is not read")
	assert.True(t, a.IsOrganizationNamespace("org-a"))
	assert.False(t, a.IsOrganizationNamespace("org-b"))
	names := func(workflows []api.Workflow) []string {
		var out []string
		for _, wf := range workflows {
			out = append(out, wf.Namespace+"/"+wf.Name)
		}
		return out
	}
	assert.Equal(t, []string{"/deploy"}, names(a.GetWorkflows()), "the catalogue serves muster's namespace only")
	assert.ElementsMatch(t, []string{"/deploy", "org-a/sdlc"}, names(a.getWorkflows(ctx)), "every caller sees the organizations' without a visibility handler")

	api.RegisterMCPServerVisibility(viewOf{})
	t.Cleanup(func() { api.RegisterMCPServerVisibility(nil) })
	assert.Equal(t, []string{"/deploy"}, names(a.getWorkflows(ctx)), "a caller who sees none of the organization's servers")
	_, err := a.visibleWorkflow(ctx, "org-a", "sdlc")
	require.Error(t, err)
	asPrincipal := api.WithOrganizationPrincipal(ctx, api.OrganizationPrincipal{Namespace: "org-a", ClientID: "org-a", MusterNamespace: "muster"})
	assert.ElementsMatch(t, []string{"/deploy", "org-a/sdlc"}, names(a.getWorkflows(asPrincipal)), "the organization's principal")

	result, err := a.handleGet(asPrincipal, map[string]interface{}{"name": "sdlc", "namespace": "org-a"})
	require.NoError(t, err)
	require.False(t, result.IsError, "%v", result.Content)
	got := result.Content[0].(map[string]interface{})
	wf := got[fieldWorkflow].(*api.Workflow)
	assert.Equal(t, "org-a", wf.Namespace)
	assert.Equal(t, []api.WorkflowConcurrency{{Key: "{{ .input.owner }}", Max: 2}}, wf.Concurrency)
	assert.Equal(t, "x_ci_finished", wf.Steps[0].Wait.Event.Name)
	assert.Equal(t, "{{ .input.pr }}", wf.Steps[0].Wait.Event.Arguments["pr"])
	assert.Equal(t, "x_issue_closed", wf.CancelWhen.Event.Name)
	subs := got["subscriptions"].([]map[string]interface{})
	require.Len(t, subs, 1)
	assert.Equal(t, "not subscribed", subs[0]["condition"], "no replica made it yet")

	a.runs.cfg.ready = func() bool { return true }
	a.WorkflowsChanged()
	a.runs.subs.sync(ctx)
	result, err = a.handleGet(asPrincipal, map[string]interface{}{"name": "sdlc", "namespace": "org-a"})
	require.NoError(t, err)
	subs = result.Content[0].(map[string]interface{})["subscriptions"].([]map[string]interface{})
	assert.Equal(t, "unobserved", subs[0]["condition"])
	assert.Equal(t, "not polled yet", subs[0]["reason"])

	listed, err := a.handleList(asPrincipal, nil)
	require.NoError(t, err)
	assert.Contains(t, listed.Content[0].(map[string]interface{})["workflows"], map[string]interface{}{"name": "sdlc", "namespace": "org-a", "available": true})

	in, err := a.GetWorkflowIn("org-a", "sdlc")
	require.NoError(t, err)
	assert.Equal(t, "sdlc", in.Name)
	_, err = a.GetWorkflowIn("org-b", "elsewhere")
	assert.Error(t, err, "a namespace without a principal has no Workflows for muster")
	mine, err := a.GetWorkflowIn("", "deploy")
	require.NoError(t, err)
	assert.Empty(t, mine.Namespace)
}

func TestSubscriptionsOfAWorkflowOutsideAnOrganization(t *testing.T) {
	a := organizationAdapter(t)
	subs := a.subscriptionsOf(context.Background(), &api.Workflow{Name: "x", Subscriptions: []api.WorkflowSubscription{{Event: "e"}}})
	require.Len(t, subs, 1)
	assert.Equal(t, "not subscribed", subs[0]["condition"])
	assert.Contains(t, subs[0]["reason"], "namespace muster has none")
	assert.Nil(t, a.subscriptionsOf(context.Background(), &api.Workflow{Name: "y"}))
}

func TestCRDOfAWorkflowWithEventsAndLimits(t *testing.T) {
	a := organizationAdapter(t)
	wf := &api.Workflow{
		Name:          "sdlc",
		Subscriptions: []api.WorkflowSubscription{{Event: "e", Arguments: map[string]interface{}{"b": "1"}, When: "w", Subject: "s", Args: map[string]interface{}{"i": "x"}}},
		Concurrency:   []api.WorkflowConcurrency{{Key: "k", Max: 3}},
		CancelWhen:    &api.WorkflowCancelWhen{Until: "u", Event: &api.WorkflowEvent{Name: "c"}},
		Steps:         []api.WorkflowStep{{ID: "w", Wait: &api.WorkflowWait{Timeout: "1h", Event: &api.WorkflowEvent{Name: "ci", Arguments: map[string]interface{}{"pr": "7"}}}}},
	}
	crd := a.convertWorkflowToCRD(wf)
	back := a.convertCRDToWorkflow(crd)
	assert.Equal(t, wf.Subscriptions, back.Subscriptions)
	assert.Equal(t, wf.Concurrency, back.Concurrency)
	assert.Equal(t, wf.CancelWhen, back.CancelWhen)
	assert.Equal(t, wf.Steps[0].Wait.Event, back.Steps[0].Wait.Event)
}

func TestStructuredEventsAndLimits(t *testing.T) {
	wf, err := convertToWorkflow(map[string]interface{}{
		"name": "w",
		"steps": []interface{}{map[string]interface{}{"id": "ci", "wait": map[string]interface{}{
			"timeout": "1h", "event": map[string]interface{}{"name": "x_ci", "arguments": map[string]interface{}{"pr": "7"}},
		}}},
		"cancelWhen":  map[string]interface{}{"until": "true", "event": map[string]interface{}{"name": "x_closed"}},
		"concurrency": []interface{}{map[string]interface{}{"key": "{{ .input.owner }}", "max": float64(2)}},
	})
	require.NoError(t, err)
	assert.Equal(t, &api.WorkflowEvent{Name: "x_ci", Arguments: map[string]interface{}{"pr": "7"}}, wf.Steps[0].Wait.Event)
	assert.Equal(t, "x_closed", wf.CancelWhen.Event.Name)
	assert.Equal(t, []api.WorkflowConcurrency{{Key: "{{ .input.owner }}", Max: 2}}, wf.Concurrency)

	for name, args := range map[string]map[string]interface{}{
		"subscriptions are refused": {"subscriptions": []interface{}{}},
		"concurrency not a list":    {"concurrency": "k"},
		"limit not an object":       {"concurrency": []interface{}{"k"}},
		"limit with a bad max":      {"concurrency": []interface{}{map[string]interface{}{"key": "k", "max": "two"}}},
		"event not an object":       {"cancelWhen": map[string]interface{}{"until": "t", "event": "x"}},
		"arguments not an object":   {"cancelWhen": map[string]interface{}{"until": "t", "event": map[string]interface{}{"name": "x", "arguments": "y"}}},
	} {
		args["name"] = "w"
		args["steps"] = []interface{}{map[string]interface{}{"id": "s", "tool": "x"}}
		_, err := convertToWorkflow(args)
		assert.Error(t, err, name)
	}
}

// TestToolsRefuseSubscriptions calls core_workflow_create, _update and
// _validate with subscriptions: each refuses them and says why, where the
// strict request decoder would only call the field unknown.
func TestToolsRefuseSubscriptions(t *testing.T) {
	a := NewAdapterWithClient(&stubMusterClient{}, "muster", nil, nil, "")
	for _, tool := range []string{"workflow_create", "workflow_update", "workflow_validate"} {
		result, err := a.ExecuteTool(context.Background(), tool, map[string]interface{}{
			"name":          "w",
			"steps":         []interface{}{map[string]interface{}{"id": "s", "tool": "x"}},
			"subscriptions": []interface{}{map[string]interface{}{"event": "x_board_item_changed"}},
		})
		require.NoError(t, err, tool)
		require.True(t, result.IsError, tool)
		assert.Contains(t, resultText(t, result), api.ErrSubscriptionsNeedOrganization, tool)
		assert.Contains(t, resultText(t, result), "are for muster's namespace, which has none", tool)
	}
	assert.Nil(t, subscriptionsRefusal("workflow_get", map[string]interface{}{"subscriptions": nil}), "only the writing tools take a definition")
}

func TestWorkflowsOfANamespaceThatFailsToListAreUnreadNotNone(t *testing.T) {
	a := organizationAdapter(t)
	down := errors.New("the API server is unreachable")
	a.client.(*namespacedClient).unlistable = map[string]error{"org-a": down}
	workflows, unread := a.runs.cfg.workflows(context.Background())
	assert.Empty(t, workflows)
	assert.Equal(t, map[string]error{"org-a": down}, unread, "the subscriptions tell an unread namespace from one without Workflows")
}
