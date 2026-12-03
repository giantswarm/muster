package api

import (
	"fmt"
	"strings"
)

// AuthoringWarnings returns non-fatal authoring lint messages for a workflow.
// Each string is a complete, log-ready sentence describing the workflow itself
// (the caller prefixes it with the workflow name). It is the single source of
// truth shared by the structured create/validate path and the CRD reconciler so
// the same nudge is emitted regardless of how a workflow is authored. Returns an
// empty slice when there is nothing to warn about.
func AuthoringWarnings(wf *Workflow) []string {
	if wf == nil {
		return nil
	}
	var warnings []string
	if ids := deprecatedStoreIDs(wf); len(ids) > 0 {
		warnings = append(warnings, fmt.Sprintf("uses the deprecated 'store' flag on: %s. 'store' is a backwards-compatible alias for 'output' and now only controls result visibility; referencing a step result no longer requires it. Prefer 'output'.", strings.Join(ids, ", ")))
	}
	if len(wf.Output) > 0 {
		if ids := outputFlaggedIDs(wf); len(ids) > 0 {
			warnings = append(warnings, fmt.Sprintf("declares a workflow-level 'output' template, which replaces the default response, so the per-step 'output'/'store' flags on these steps have no effect on the returned document: %s. Remove them or drop the output template.", strings.Join(ids, ", ")))
		}
	}
	return warnings
}

// deprecatedStoreIDs returns the IDs of every step and sub-step that still uses
// the deprecated `store` flag, i.e. store is set while the superseding `output`
// flag is not. Sub-steps are qualified by their parent step and group.
func deprecatedStoreIDs(wf *Workflow) []string {
	usesStore := func(output *bool, store bool) bool { return store && output == nil }
	return collectStepIDs(wf, func(output *bool, store bool) bool { return usesStore(output, store) })
}

// outputFlaggedIDs returns the IDs of every step and sub-step that sets an
// effective output/store flag. It is used to flag flags rendered inert by a
// workflow-level output template.
func outputFlaggedIDs(wf *Workflow) []string {
	return collectStepIDs(wf, OutputEnabled)
}

// collectStepIDs walks every step, forEach/parallel sub-step, and onFailure
// handler, returning the (qualified) IDs for which match reports true.
func collectStepIDs(wf *Workflow, match func(output *bool, store bool) bool) []string {
	var ids []string
	var collect func(label string, subs []WorkflowSubStep)
	collect = func(label string, subs []WorkflowSubStep) {
		for _, sub := range subs {
			if match(sub.Output, sub.Store) {
				ids = append(ids, label+sub.ID)
			}
			if sub.ForEach != nil {
				collect(label+sub.ID+".forEach.", sub.ForEach.Steps)
			}
		}
	}
	for _, step := range wf.Steps {
		if match(step.Output, step.Store) {
			ids = append(ids, step.ID)
		}
		if step.ForEach != nil {
			collect(step.ID+".forEach.", step.ForEach.Steps)
		}
		collect(step.ID+".parallel.", step.Parallel)
	}
	collect("onFailure.", wf.OnFailure)
	return ids
}
