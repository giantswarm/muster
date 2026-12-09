package workflow

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// toolSet is a tool checker that has the given tools and no other.
type toolSet []string

func (s toolSet) MissingToolsForSession(_ context.Context, names []string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return slices.Contains(s, name) })
}

// startsChild is a Workflow CR whose step starts a child run of child.
func startsChild(namespace, name, child string) musterv1alpha1.Workflow {
	return crdWorkflow(namespace, name, musterv1alpha1.WorkflowSpec{Steps: []musterv1alpha1.WorkflowStep{{ID: "child", Workflow: child}}})
}

// callsWorkflow is a Workflow CR whose step calls the workflow_<target> tool.
func callsWorkflow(namespace, name, target string) musterv1alpha1.Workflow {
	return crdWorkflow(namespace, name, musterv1alpha1.WorkflowSpec{Steps: []musterv1alpha1.WorkflowStep{{ID: "call", Tool: "workflow_" + target}}})
}

// childrenAdapter reads Workflows that nest others in muster's namespace and
// in org-a's, the namespace of an organization, whose tools are all there.
func childrenAdapter(t *testing.T) *Adapter {
	t.Helper()
	api.RegisterOrganizationPrincipals(principals{})
	t.Cleanup(func() { api.RegisterOrganizationPrincipals(nil) })
	cl := &namespacedClient{workflows: map[string][]musterv1alpha1.Workflow{
		"muster": {
			crdWorkflow("muster", "deploy", musterv1alpha1.WorkflowSpec{}),
			startsChild("muster", "release", "deploy"),
			startsChild("muster", "reach", "child"),
		},
		"org-a": {
			crdWorkflow("org-a", "child", musterv1alpha1.WorkflowSpec{}),
			startsChild("org-a", "parent", "child"),
			startsChild("org-a", "grandparent", "parent"),
			startsChild("org-a", "orphan", "deploy"),
			startsChild("org-a", "self", "self"),
			callsWorkflow("org-a", "catalogue", "deploy"),
			callsWorkflow("org-a", "uncatalogued", "child"),
		},
	}}
	return NewAdapterWithClient(cl, "muster", &recordingCaller{}, toolSet{"x_tool"}, "")
}

func TestChildWorkflowsResolveInTheirParentsNamespace(t *testing.T) {
	a := childrenAdapter(t)
	asPrincipal := api.WithOrganizationPrincipal(context.Background(), api.OrganizationPrincipal{Namespace: "org-a", ClientID: "org-a", MusterNamespace: "muster"})

	for _, tc := range []struct {
		namespace, name string
		missing         []string
		why             string
	}{
		{"org-a", "parent", nil, "its child is of its namespace"},
		{"org-a", "grandparent", nil, "a grandchild is of its parent's namespace, the same"},
		{"org-a", "orphan", []string{"workflow_deploy"}, "a child only muster's namespace has is not the organization's"},
		{"org-a", "self", nil, "a workflow that starts itself stops descending"},
		{"org-a", "catalogue", nil, "a workflow_<name> tool is the core catalogue's, of muster's namespace"},
		{"org-a", "uncatalogued", []string{"workflow_child"}, "the core catalogue serves no organization's workflow"},
		{"", "release", nil, "muster's namespace is unchanged"},
		{"", "reach", []string{"workflow_child"}, "muster's workflows start no organization's"},
	} {
		wf, err := a.lookupWorkflow(asPrincipal, tc.namespace, tc.name)
		require.NoError(t, err, tc.name)
		assert.Equal(t, tc.missing, a.findMissingTools(asPrincipal, wf), "%s: %s", tc.name, tc.why)
	}

	parent, err := a.visibleWorkflow(asPrincipal, "org-a", "parent")
	require.NoError(t, err)
	assert.True(t, parent.Available, "core_workflow_get")
	listed, err := a.handleList(asPrincipal, nil)
	require.NoError(t, err)
	assert.Contains(t, listed.Content[0].(map[string]interface{})["workflows"], map[string]interface{}{"name": "parent", "namespace": "org-a", "available": true})
	reconciled, err := a.GetWorkflowIn("org-a", "parent")
	require.NoError(t, err)
	assert.True(t, reconciled.Available, "the status the reconciler writes")

	result, err := a.handleWorkflowAvailable(asPrincipal, map[string]interface{}{"name": "parent", "namespace": "org-a"})
	require.NoError(t, err)
	require.False(t, result.IsError, "%v", result.Content)
	assert.Equal(t, map[string]interface{}{"name": "parent", "namespace": "org-a", "available": true}, result.Content[0])
	result, err = a.handleWorkflowAvailable(asPrincipal, map[string]interface{}{"name": "orphan", "namespace": "org-a"})
	require.NoError(t, err)
	assert.Equal(t, false, result.Content[0].(map[string]interface{})["available"])
	result, err = a.handleWorkflowAvailable(asPrincipal, map[string]interface{}{"name": "parent"})
	require.NoError(t, err)
	assert.True(t, result.IsError, "muster's namespace has no parent")
	result, err = a.handleWorkflowAvailable(asPrincipal, map[string]interface{}{"name": "release"})
	require.NoError(t, err)
	assert.Equal(t, map[string]interface{}{"name": "release", "available": true}, result.Content[0])
}

func TestRunOfAnOrganizationStartsAChildOfItsNamespace(t *testing.T) {
	a := childrenAdapter(t)
	a.runs.cfg.ready = func() bool { return true }
	ctx := context.Background()
	parent, err := a.lookupWorkflow(ctx, "org-a", "parent")
	require.NoError(t, err)
	starter, err := principalStarter("org-a")
	require.NoError(t, err)

	run, err := a.runs.enqueue(ctx, enqueueRequest{Workflow: parent, Starter: starter, Namespace: "org-a"})
	require.NoError(t, err)
	settle(t, a.runs)

	store := a.runs.cfg.store
	kept := keptRun(t, store, run.ID)
	assert.Equal(t, runstore.StatusCompleted, kept.Status, "its tools were there: %s", kept.Error)
	page, err := store.List(ctx, runstore.ListOptions{Namespaces: []string{"org-a"}, ParentID: run.ID})
	require.NoError(t, err)
	children := page.Runs
	require.Len(t, children, 1, "the parent started its child")
	assert.Equal(t, "child", children[0].Workflow)
	assert.Equal(t, "org-a", children[0].Namespace)
	assert.Equal(t, runstore.StatusCompleted, children[0].Status)
}
