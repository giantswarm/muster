package reconciler

import (
	"context"
	"fmt"
	"sort"

	"k8s.io/client-go/util/retry"

	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/jq"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// WorkflowManager is an interface for accessing Workflow definitions.
type WorkflowManager interface {
	GetWorkflows() []api.Workflow
	GetWorkflow(name string) (*api.Workflow, error)
	// GetWorkflowIn returns a workflow of namespace (muster's when empty).
	GetWorkflowIn(namespace, name string) (*api.Workflow, error)
	// IsOrganizationNamespace reports whether namespace has an
	// organization principal, which subscriptions need.
	IsOrganizationNamespace(namespace string) bool
	// WorkflowsChanged tells the manager a Workflow changed.
	WorkflowsChanged()
}

// WorkflowReconciler reconciles Workflow resources.
//
// It ensures that Workflow definitions (from CRDs or YAML files) are
// synchronized with the system's understanding of available workflows.
//
// Reconciliation logic:
//   - Create: Validate and register the Workflow definition
//   - Update: Re-validate and update the Workflow configuration
//   - Delete: Remove the Workflow from the system
//
// After each reconciliation, the reconciler syncs validation status
// back to the CRD's Status field. See ADR 007 for details.
type WorkflowReconciler struct {
	BaseStatusConfig

	// workflowManager provides access to Workflow definitions
	workflowManager WorkflowManager
}

// NewWorkflowReconciler creates a new Workflow reconciler.
func NewWorkflowReconciler(
	workflowManager WorkflowManager,
) *WorkflowReconciler {
	return &WorkflowReconciler{
		BaseStatusConfig: BaseStatusConfig{Namespace: DefaultNamespace},
		workflowManager:  workflowManager,
	}
}

// WithStatusUpdater sets the status updater for syncing status back to CRDs.
func (r *WorkflowReconciler) WithStatusUpdater(updater StatusUpdater, namespace string) *WorkflowReconciler {
	r.SetStatusUpdater(updater, namespace)
	return r
}

// GetResourceType returns the resource type this reconciler handles.
func (r *WorkflowReconciler) GetResourceType() ResourceType {
	return ResourceTypeWorkflow
}

// Reconcile processes a single Workflow reconciliation request.
func (r *WorkflowReconciler) Reconcile(ctx context.Context, req ReconcileRequest) ReconcileResult {
	logging.Debug("WorkflowReconciler", "Reconciling Workflow: %s", req.Name)

	// Fetch the desired state from the definition source
	workflow, err := r.workflowManager.GetWorkflowIn(req.Namespace, req.Name)
	if err != nil {
		// If not found, this might be a delete operation
		if IsNotFoundError(err) {
			return r.reconcileDelete(ctx, req)
		}
		return ReconcileResult{
			Error:   fmt.Errorf("failed to get Workflow definition: %w", err),
			Requeue: true,
		}
	}

	// Workflow exists, ensure it's valid and properly registered
	result := r.reconcileCreateOrUpdate(ctx, req, workflow)

	// Sync status back to CRD after reconciliation
	r.syncStatus(ctx, req.Name, req.Namespace, workflow, result.Error)

	return result
}

// syncStatus syncs the validation status to the Workflow CRD status.
//
// This function implements retry-on-conflict logic to handle optimistic locking
// failures that occur when the CRD is modified between read and update operations.
// The retry logic re-fetches the CRD and re-applies the status on each attempt.
//
// Status sync is a best-effort operation - failures are logged with backoff
// to avoid log spam when a resource continuously fails. Failures are tracked
// in metrics for monitoring.
func (r *WorkflowReconciler) syncStatus(ctx context.Context, name, namespace string, wf *api.Workflow, reconcileErr error) {
	if r.StatusUpdater == nil {
		return
	}

	namespace = r.GetNamespace(namespace)

	// Initialize status sync helper
	helper := NewStatusSyncHelper(ResourceTypeWorkflow, name, "WorkflowReconciler")
	helper.RecordAttempt()

	// Extract referenced tools from steps (computed once)
	referencedTools := r.extractReferencedTools(wf)

	// Validate the spec (computed once)
	validationErrors := []string{}
	if validateErr := r.validateWorkflow(wf); validateErr != nil {
		validationErrors = append(validationErrors, validateErr.Error())
	}
	if nsErr := api.ValidateWorkflowNamespace(withNamespace(wf, namespace), r.workflowManager.IsOrganizationNamespace(namespace)); nsErr != nil {
		validationErrors = append(validationErrors, nsErr.Error())
	}

	// Calculate step count (computed once)
	stepCount := 0
	if wf != nil {
		stepCount = len(wf.Steps)
	}

	// Use retry-on-conflict to handle optimistic locking failures.
	var lastErr error
	retryErr := retry.OnError(StatusSyncRetryBackoff, IsConflictError, func() error {
		// Get the current CRD (re-fetch on each attempt to get latest resource version)
		workflow, err := r.StatusUpdater.GetWorkflow(ctx, name, namespace)
		if err != nil {
			lastErr = err
			return nil // Return nil to exit retry loop (non-retryable)
		}

		// Apply status
		r.applyStatus(workflow, referencedTools, validationErrors, stepCount)

		// Update the CRD status
		if err := r.StatusUpdater.UpdateWorkflowStatus(ctx, workflow); err != nil {
			lastErr = err
			return err // Return error to trigger retry if it's a conflict
		}
		lastErr = nil
		return nil
	})

	// Handle the result and log on success
	helper.HandleResult(retryErr, lastErr)
	if helper.WasSuccessful(retryErr, lastErr) {
		logging.Debug("WorkflowReconciler", "Synced Workflow %s status: valid=%t, steps=%d, tools=%v",
			name, len(validationErrors) == 0, stepCount, referencedTools)
	}
}

// applyStatus applies the computed status to the Workflow CRD.
func (r *WorkflowReconciler) applyStatus(workflow *musterv1alpha1.Workflow, referencedTools []string, validationErrors []string, stepCount int) {
	workflow.Status.Valid = len(validationErrors) == 0
	workflow.Status.ValidationErrors = validationErrors
	workflow.Status.ReferencedTools = referencedTools
	workflow.Status.StepCount = stepCount
}

// extractReferencedTools extracts all tool names referenced in the Workflow
// steps, sorted for a deterministic status.
func (r *WorkflowReconciler) extractReferencedTools(wf *api.Workflow) []string {
	tools := api.WorkflowStepTools(wf)
	if tools == nil {
		return []string{}
	}
	sort.Strings(tools)
	return tools
}

// reconcileCreateOrUpdate handles creating or updating a Workflow.
func (r *WorkflowReconciler) reconcileCreateOrUpdate(ctx context.Context, req ReconcileRequest, wf *api.Workflow) ReconcileResult {
	logging.Info("WorkflowReconciler", "Reconciling Workflow: %s", req.Name)

	// The Workflow's subscriptions follow it, valid or not.
	r.workflowManager.WorkflowsChanged()

	// Validate the Workflow definition
	if err := r.validateWorkflow(wf); err != nil {
		logging.Warn("WorkflowReconciler", "Workflow %s validation failed: %v", req.Name, err)
		return ReconcileResult{
			Error:   fmt.Errorf("workflow validation failed: %w", err),
			Requeue: true,
		}
	}
	namespace := r.GetNamespace(req.Namespace)
	if err := api.ValidateWorkflowNamespace(withNamespace(wf, namespace), r.workflowManager.IsOrganizationNamespace(namespace)); err != nil {
		logging.Warn("WorkflowReconciler", "Workflow %s/%s is invalid in its namespace: %v", namespace, req.Name, err)
		return ReconcileResult{Error: fmt.Errorf("workflow validation failed: %w", err)}
	}

	// Surface non-fatal authoring nudges (deprecated `store`, inert per-step
	// output flags under an output template) for workflows applied directly as
	// CRDs, which never pass through the structured create/validate path.
	for _, w := range api.AuthoringWarnings(wf) {
		logging.Warn("WorkflowReconciler", "Workflow %q %s", req.Name, w)
	}

	// Workflow definitions are primarily static - they define execution templates.
	// The main reconciliation is ensuring the definition is valid and registered.
	// Tool availability is checked dynamically when workflows are executed.

	// The aggregator keeps the core catalogue -- one workflow_<name> tool per
	// definition -- until told a definition changed. A resource applied or
	// edited outside muster's own tools arrives here and nowhere else.
	refreshAggregatorCapabilities(req.Name)

	logging.Info("WorkflowReconciler", "Successfully reconciled Workflow: %s (available=%t)", req.Name, wf.Available)
	return ReconcileResult{}
}

// reconcileDelete handles deleting a Workflow.
func (r *WorkflowReconciler) reconcileDelete(ctx context.Context, req ReconcileRequest) ReconcileResult {
	logging.Info("WorkflowReconciler", "Workflow %s was deleted", req.Name)

	// Workflow deletion is handled by the filesystem/Kubernetes watching.
	// The WorkflowManager will automatically remove deleted definitions.
	// Here we acknowledge the deletion and let the aggregator drop the
	// workflow's execution tool from the core catalogue, and its
	// subscriptions go.
	r.workflowManager.WorkflowsChanged()
	refreshAggregatorCapabilities(req.Name)

	logging.Debug("WorkflowReconciler", "Workflow %s deletion acknowledged", req.Name)
	return ReconcileResult{}
}

// refreshAggregatorCapabilities tells the aggregator that a workflow
// definition changed, so the core catalogue it serves to every session is
// rebuilt on the next listing. No aggregator (tests, bootstrap order) means
// nothing to refresh.
func refreshAggregatorCapabilities(workflowName string) {
	aggregator := api.GetAggregator()
	if aggregator == nil {
		return
	}
	logging.Debug("WorkflowReconciler", "Refreshing aggregator capabilities after reconciling workflow %s", workflowName)
	aggregator.UpdateCapabilities()
}

// validateWorkflow performs validation on a Workflow definition.
func (r *WorkflowReconciler) validateWorkflow(wf *api.Workflow) error {
	if wf.Name == "" {
		return fmt.Errorf("workflow name is required")
	}

	if len(wf.Steps) == 0 {
		return fmt.Errorf("workflow must have at least one step")
	}

	// Validate each step has required fields
	stepIDs := make(map[string]bool)
	for i, step := range wf.Steps {
		if step.ID == "" {
			return fmt.Errorf("step %d: ID is required", i)
		}
		if stepIDs[step.ID] {
			return fmt.Errorf("step %d: duplicate step ID '%s'", i, step.ID)
		}
		stepIDs[step.ID] = true

		// A step is exactly one kind: a tool call, a forEach loop, a
		// parallel group, a wait, a repeat, a child workflow or an end.
		if err := api.ValidateStepKind(fmt.Sprintf("step '%s'", step.ID), step); err != nil {
			return err
		}

		// Sub-steps of a container require a tool of their own; in a forEach
		// body a sub-step may instead be a nested forEach.
		for j, sub := range step.Parallel {
			if sub.Tool == "" && sub.ForEach == nil {
				return fmt.Errorf("step '%s': parallel sub-step %d (%s): tool is required", step.ID, j, sub.ID)
			}
		}
		if step.ForEach != nil {
			for j, sub := range step.ForEach.Steps {
				if sub.Tool == "" && sub.ForEach == nil {
					return fmt.Errorf("step '%s': forEach sub-step %d (%s): tool is required", step.ID, j, sub.ID)
				}
			}
		}
	}

	if err := api.ValidateLoopsPagingAndJQ(wf, jq.Check); err != nil {
		return err
	}
	if err := api.ValidateLongSteps(wf, jq.Check); err != nil {
		return err
	}

	// Validate argument definitions
	for argName, argDef := range wf.Args {
		if argDef.Type == "" {
			return fmt.Errorf("argument '%s': type is required", argName)
		}
	}

	return nil
}

// withNamespace is wf as it is in namespace, for messages naming it.
func withNamespace(wf *api.Workflow, namespace string) *api.Workflow {
	c := *wf
	c.Namespace = namespace
	return &c
}
