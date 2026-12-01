package workflow

import (
	"context"
	"slices"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// Workflows are read in muster's namespace and, in Kubernetes mode, in every
// namespace that has an organization principal. A Workflow of an
// organization's namespace is seen by whoever sees that namespace's
// MCPServers (api.CallerVisibility), its runs are in that namespace, and its
// workflow steps start children of that namespace's Workflows. It is no
// workflow_<name> tool: the tools of the core catalogue are those of
// muster's namespace, and an organization's Workflows are started by their
// on: subscriptions and by the runs of their namespace.

// organizationNamespaces are the namespaces with an organization principal
// whose Workflows muster reads: none outside Kubernetes mode, where a
// Workflow has no namespace.
func (a *Adapter) organizationNamespaces() []string {
	principals := api.GetOrganizationPrincipals()
	if principals == nil || !a.client.IsKubernetesMode() {
		return nil
	}
	return slices.DeleteFunc(principals.Namespaces(), func(ns string) bool { return ns == a.namespace })
}

// isOrganizationNamespace reports whether namespace has an organization
// principal whose Workflows muster reads.
func (a *Adapter) isOrganizationNamespace(namespace string) bool {
	return slices.Contains(a.organizationNamespaces(), namespace)
}

// workflowNamespaces are the namespaces whose Workflows and runs the caller
// of ctx sees: muster's, and the organizations' whose servers it sees.
func (a *Adapter) workflowNamespaces(ctx context.Context) []string {
	namespaces := []string{a.namespace}
	organizations := a.organizationNamespaces()
	if len(organizations) == 0 {
		return namespaces
	}
	visibility := api.CallerVisibility(ctx)
	for _, ns := range organizations {
		if visibility.SeesNamespace(ns) {
			namespaces = append(namespaces, ns)
		}
	}
	return namespaces
}

// namespaceOf is the namespace of a workflow: muster's when it names none.
func (a *Adapter) namespaceOf(namespace string) string {
	if namespace == "" {
		return a.namespace
	}
	return namespace
}

// GetWorkflowIn implements api.WorkflowHandler: the workflow of namespace
// (muster's when empty), with availability against the process-global
// tool view.
func (a *Adapter) GetWorkflowIn(namespace, name string) (*api.Workflow, error) {
	namespace = a.namespaceOf(namespace)
	if namespace != a.namespace && !a.isOrganizationNamespace(namespace) {
		return nil, api.NewWorkflowNotFoundError(name)
	}
	return a.workflowIn(context.Background(), namespace, name)
}

// workflowIn reads a workflow of namespace, with availability evaluated
// for the caller of ctx.
func (a *Adapter) workflowIn(ctx context.Context, namespace, name string) (*api.Workflow, error) {
	workflowCRD, err := a.client.GetWorkflow(ctx, name, namespace)
	if err != nil {
		return nil, api.NewWorkflowNotFoundError(name)
	}
	workflow := a.convertCRDToWorkflow(workflowCRD)
	workflow.Available = a.isWorkflowAvailable(ctx, workflow)
	return workflow, nil
}

// visibleWorkflow reads a workflow of namespace (muster's when empty) the
// caller of ctx sees.
func (a *Adapter) visibleWorkflow(ctx context.Context, namespace, name string) (*api.Workflow, error) {
	namespace = a.namespaceOf(namespace)
	if !slices.Contains(a.workflowNamespaces(ctx), namespace) {
		return nil, api.NewWorkflowNotFoundError(name)
	}
	return a.workflowIn(ctx, namespace, name)
}

// WorkflowsChanged implements api.WorkflowHandler: the subscriptions of
// the Workflows' on: are read again at once.
func (a *Adapter) WorkflowsChanged() {
	a.runs.subs.changed()
	a.runs.wakeWorker()
}

// IsOrganizationNamespace implements api.WorkflowHandler.
func (a *Adapter) IsOrganizationNamespace(namespace string) bool {
	return a.isOrganizationNamespace(namespace)
}

// listWorkflowsIn lists the Workflows of namespaces as their CRDs convert,
// without availability.
func (a *Adapter) listWorkflowsIn(ctx context.Context, namespaces []string) []api.Workflow {
	var workflows []api.Workflow
	for _, ns := range namespaces {
		crds, err := a.client.ListWorkflows(ctx, ns)
		if err != nil {
			logging.Error("WorkflowAdapter", err, "Failed to list the workflows of namespace %s", ns)
			continue
		}
		for i := range crds {
			workflows = append(workflows, *a.convertCRDToWorkflow(&crds[i]))
		}
	}
	return workflows
}
