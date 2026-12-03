package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

// Who sees a run: the caller who started it, and every caller who sees the
// Workflows of its namespace. Every caller sees the Workflows of muster's
// namespace, so every caller sees the runs there; the runs of an
// organization's namespace are seen by whoever sees its MCPServers
// (namespaces.go).

// visibleNamespaces are the namespaces whose runs the caller of ctx sees.
func (d *driver) visibleNamespaces(ctx context.Context) []string {
	if d.cfg.namespaces == nil {
		return []string{d.cfg.namespace}
	}
	return d.cfg.namespaces(ctx)
}

// visible reports whether the caller of ctx sees run.
func (d *driver) visible(ctx context.Context, run *runstore.Run) bool {
	for _, ns := range d.visibleNamespaces(ctx) {
		if run.Namespace == ns {
			return true
		}
	}
	caller := starterOf(ctx)
	return caller.Subject != "" && caller.Subject == run.Starter.Subject
}

// errRunNotFound answers a run the caller does not see as one that does not
// exist.
func errRunNotFound(id string) error {
	return fmt.Errorf("workflow run %s not found", id)
}

// list returns a page of the runs the caller of ctx sees.
func (d *driver) list(ctx context.Context, req *api.ListWorkflowRunsRequest) (*api.ListWorkflowRunsResponse, error) {
	opts := runstore.ListOptions{
		Namespaces: d.visibleNamespaces(ctx),
		StartedBy:  starterOf(ctx).Subject,
		Workflow:   req.WorkflowName,
		Status:     runstore.Status(req.Status),
		Subject:    req.Subject,
		DryRun:     req.DryRun,
		After:      req.Cursor,
		Limit:      req.Limit,
	}
	if req.Mine {
		if opts.StartedBy == "" {
			return &api.ListWorkflowRunsResponse{Runs: []api.WorkflowRunSummary{}}, nil
		}
		opts.Namespaces = nil
	}
	page, err := d.cfg.store.List(ctx, opts)
	if err != nil {
		return nil, err
	}
	resp := &api.ListWorkflowRunsResponse{Runs: make([]api.WorkflowRunSummary, 0, len(page.Runs)), NextCursor: page.Next}
	for _, run := range page.Runs {
		resp.Runs = append(resp.Runs, summaryOf(run))
	}
	return resp, nil
}

// get returns a run the caller of ctx sees, with its steps. Asked for the
// steps of one ID, it returns those steps and the run without its own input,
// result and error. A dry run says how many writes it held.
func (d *driver) get(ctx context.Context, req *api.GetWorkflowRunRequest) (*api.WorkflowRun, error) {
	run, err := d.cfg.store.Get(ctx, req.RunID)
	if errors.Is(err, runstore.ErrNotFound) || (err == nil && !d.visible(ctx, run)) {
		return nil, errRunNotFound(req.RunID)
	}
	if err != nil {
		return nil, err
	}
	out := &api.WorkflowRun{WorkflowRunSummary: summaryOf(run), Input: decoded(run.Input), Result: decoded(run.Result)}
	switch {
	case run.Held != "":
		out.Waiting = &api.WorkflowRunWait{For: run.Held}
	case run.Status == runstore.StatusWaiting:
		if st, err := decodeRunState(run.State); err == nil {
			out.Waiting = st.Waiting
		}
	}
	summaryOnly := !req.IncludeSteps && req.StepID == ""
	if summaryOnly && !run.DryRun {
		out.Result = withoutStepRecords(out.Result)
		return out, nil
	}
	steps, err := d.cfg.store.Steps(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	for _, s := range steps {
		if s.Held != nil {
			out.HeldWrites++
		}
	}
	if summaryOnly {
		out.Result = withoutStepRecords(out.Result)
		return out, nil
	}
	for _, s := range steps {
		if req.StepID != "" && s.StepID != req.StepID {
			continue
		}
		step := api.WorkflowRunStep{
			Seq: s.Seq, StepID: s.StepID, Tool: s.Tool, Status: s.Status, Attempt: s.Attempt,
			StartedAt: s.StartedAt, EndedAt: s.EndedAt, Input: decoded(s.Input), Result: decoded(s.Result),
			Error: s.Error, StoredAs: s.StoredAs, Truncated: s.Truncated, Held: heldOf(s.Held),
		}
		if s.StartedAt != nil && s.EndedAt != nil {
			step.DurationMs = s.EndedAt.Sub(*s.StartedAt).Milliseconds()
		}
		out.Steps = append(out.Steps, step)
	}
	if req.StepID != "" {
		if len(out.Steps) == 0 {
			return nil, fmt.Errorf("step not found: workflow run %s ran no step %s", req.RunID, req.StepID)
		}
		// The steps carry their own input, result and error.
		out.Input, out.Result, out.Error = nil, nil, ""
	}
	return out, nil
}

// cancel cancels a run the caller of ctx sees, and its open children
// (cancelRun). A cancelled run runs its onCancel steps, no onFailure steps.
func (d *driver) cancel(ctx context.Context, id string) (*api.WorkflowRun, error) {
	if _, err := d.visibleRun(ctx, id); err != nil {
		return nil, err
	}
	run, err := d.cancelRun(ctx, id)
	if err != nil {
		return nil, err
	}
	return &api.WorkflowRun{WorkflowRunSummary: summaryOf(run)}, nil
}

// retry queues a failed run the caller of ctx sees again, from the step that
// failed, as a new attempt of that step: a worker resumes it. The run acts
// as its starter still; a person retrying a run they started lends it their
// current session.
func (d *driver) retry(ctx context.Context, id string) (*api.WorkflowRun, error) {
	if _, err := d.visibleRun(ctx, id); err != nil {
		return nil, err
	}
	caller := starterOf(ctx)
	now := d.now()
	run, err := d.cfg.store.Update(ctx, id, func(r *runstore.Run) ([]runstore.Event, error) {
		if r.Status != runstore.StatusFailed {
			return nil, fmt.Errorf("only a failed workflow run can be retried: run %s is %s", r.ID, r.Status)
		}
		st, err := decodeRunState(r.State)
		if err != nil {
			return nil, fmt.Errorf("workflow run %s cannot be retried: it failed before its first step; start a new run", r.ID)
		}
		if st.Redacted {
			return nil, fmt.Errorf("workflow run %s cannot be retried: its input held a value for a sensitive argument, which muster does not keep; start a new run", r.ID)
		}
		st.Attempt, st.InFlight, st.WaitingForTools = st.attempt()+1, false, nil
		if r.State, err = st.encode(); err != nil {
			return nil, err
		}
		if caller.Kind == runstore.StarterPerson && caller.Subject == r.Starter.Subject && caller.SessionID != "" {
			r.Starter.SessionID = caller.SessionID
		}
		r.Status, r.Error, r.EndedAt, r.WakeAt = runstore.StatusQueued, "", nil, &now
		r.CancelRequested, r.LeaseOwner, r.LeaseUntil = false, "", nil
		return nil, nil
	})
	if err != nil {
		return nil, err
	}
	d.wakeWorker()
	return &api.WorkflowRun{WorkflowRunSummary: summaryOf(run)}, nil
}

// visibleRun returns a run the caller of ctx sees, and answers one it does
// not see as not found.
func (d *driver) visibleRun(ctx context.Context, id string) (*runstore.Run, error) {
	run, err := d.cfg.store.Get(ctx, id)
	if errors.Is(err, runstore.ErrNotFound) || (err == nil && !d.visible(ctx, run)) {
		return nil, errRunNotFound(id)
	}
	return run, err
}

// withoutStepRecords is a run's result without the step records of a
// workflow's default response, for a run returned without its steps.
func withoutStepRecords(result interface{}) interface{} {
	document, ok := result.(map[string]interface{})
	if !ok {
		return result
	}
	delete(document, api.FieldSteps)
	delete(document, "template_vars")
	return document
}

// summaryOf is a run as a list shows it.
func summaryOf(run *runstore.Run) api.WorkflowRunSummary {
	s := api.WorkflowRunSummary{
		RunID:           run.ID,
		Namespace:       run.Namespace,
		WorkflowName:    run.Workflow,
		Status:          api.WorkflowRunStatus(run.Status),
		Subject:         run.Subject,
		ParentRunID:     run.ParentID,
		StartedBy:       run.Starter.Subject,
		CreatedAt:       run.CreatedAt,
		StartedAt:       run.StartedAt,
		EndedAt:         run.EndedAt,
		WakeAt:          run.WakeAt,
		Held:            run.Held,
		CancelRequested: run.CancelRequested,
		Error:           run.Error,
		Truncated:       run.Truncated,
		DryRun:          run.DryRun,
	}
	if run.StartedAt != nil && run.EndedAt != nil {
		s.DurationMs = run.EndedAt.Sub(*run.StartedAt).Milliseconds()
	}
	return s
}

// heldOf is the held write a step row keeps, nil for none.
func heldOf(raw json.RawMessage) *api.WorkflowRunHeldWrite {
	if len(raw) == 0 {
		return nil
	}
	var held api.WorkflowRunHeldWrite
	if json.Unmarshal(raw, &held) != nil {
		return nil
	}
	return &held
}

// decoded is a payload as JSON values, nil without one.
func decoded(raw json.RawMessage) interface{} {
	if len(raw) == 0 {
		return nil
	}
	var v interface{}
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	return v
}
