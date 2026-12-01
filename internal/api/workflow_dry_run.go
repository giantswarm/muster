package api

import "fmt"

// Dry runs: a run that is dry makes its reads for real and holds every
// write -- a call of a tool whose readOnlyHint is not true, as the run's
// starter sees it -- recording what it would have sent instead.

// DryRunArgKey is the reserved argument of a workflow_<name> call that
// makes its run dry ("_dryRun": true). It cannot make a run of a dry
// workflow live.
const DryRunArgKey = "_dryRun"

// WorkflowRunHeldWrite is what a dry run kept of a write it held: what the
// call would have carried and what the tool declares of itself.
type WorkflowRunHeldWrite struct {
	// IdempotencyKey is the key the call would have sent in _meta.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	// DestructiveHint and IdempotentHint are the tool's annotations as
	// the run's starter sees the tool, with the MCP defaults (destructive,
	// not idempotent) for one that leaves them out.
	DestructiveHint bool `json:"destructive_hint"`
	IdempotentHint  bool `json:"idempotent_hint"`
	// Position is the index of the run's top-level step the write was held
	// in, from 0.
	Position int `json:"position"`
	// Answered is set when the step's dryRun answer stood in for its
	// result; without one the run stopped there.
	Answered bool `json:"answered"`
}

// validateDryRunAnswers checks that only tool steps carry a dryRun answer:
// a dry run holds tool calls only.
func validateDryRunAnswers(wf *Workflow) error {
	return VisitToolSteps(wf, func(s WorkflowToolStep) error {
		if s.DryRun != nil && (s.Tool == "" || s.Child) {
			return fmt.Errorf("step %s: dryRun applies to a tool step only", s.Path)
		}
		return nil
	})
}
