package api

import (
	"context"
	"sync"
	"time"
)

// WorkflowRunStatus is where a workflow run is in its life.
type WorkflowRunStatus string

// The statuses of a workflow run. Queued, running and waiting runs are open.
const (
	WorkflowRunQueued    WorkflowRunStatus = "queued"
	WorkflowRunRunning   WorkflowRunStatus = "running"
	WorkflowRunWaiting   WorkflowRunStatus = "waiting"
	WorkflowRunCompleted WorkflowRunStatus = "completed"
	WorkflowRunFailed    WorkflowRunStatus = "failed"
	WorkflowRunCancelled WorkflowRunStatus = "cancelled"
)

// WorkflowRunSummary is a workflow run as a list shows it.
type WorkflowRunSummary struct {
	// RunID identifies the run (a UUID).
	RunID string `json:"run_id"`
	// Namespace is the namespace of the run's Workflow.
	Namespace    string            `json:"namespace"`
	WorkflowName string            `json:"workflow_name"`
	Status       WorkflowRunStatus `json:"status"`
	// Subject is what the run is about, when it names one.
	Subject string `json:"subject,omitempty"`
	// ParentRunID is the run whose step started this one.
	ParentRunID string `json:"parent_run_id,omitempty"`
	// StartedBy is the subject of the person or organization principal the
	// run acts as.
	StartedBy string     `json:"started_by,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	StartedAt *time.Time `json:"started_at,omitempty"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
	// DurationMs is how long an ended run ran; 0 while it is open.
	DurationMs int64 `json:"duration_ms"`
	// WakeAt is when a waiting run is due again.
	WakeAt *time.Time `json:"wake_at,omitempty"`
	// Held says which concurrency limit holds a queued run back.
	Held            string `json:"held,omitempty"`
	CancelRequested bool   `json:"cancel_requested,omitempty"`
	// Error is why a failed run failed.
	Error string `json:"error,omitempty"`
	// Truncated is set when a payload of the run or of one of its steps was
	// cut to the run store's size limit.
	Truncated bool `json:"truncated,omitempty"`
	// DryRun marks a run that holds every write it would make.
	DryRun bool `json:"dry_run,omitempty"`
}

// WorkflowRun is a workflow run with its input, result and steps.
type WorkflowRun struct {
	WorkflowRunSummary
	// Waiting is what a waiting run waits for, or the limit a held run
	// waits for room in.
	Waiting *WorkflowRunWait  `json:"waiting,omitempty"`
	Input   interface{}       `json:"input,omitempty"`
	Result  interface{}       `json:"result,omitempty"`
	Steps   []WorkflowRunStep `json:"steps,omitempty"`
	// HeldWrites counts the writes a dry run held so far.
	HeldWrites int `json:"held_writes,omitempty"`
}

// WorkflowRunWait is what a waiting run waits for, and until when.
type WorkflowRunWait struct {
	// Step is the step that waits: its ID, in a repeat body qualified by
	// the repeat's ("loop.ci").
	Step string `json:"step,omitempty"`
	// For says what the step waits for, in words.
	For string `json:"for"`
	// Signal is the signal that ends a wait on one.
	Signal string `json:"signal,omitempty"`
	// ChildRunID is the child run a workflow step waits for.
	ChildRunID string `json:"child_run_id,omitempty"`
	// Event is the MCP event type a wait on an event waits for.
	Event string `json:"event,omitempty"`
	// NextCheck is when a wait checks again; Deadline is when it times
	// out.
	NextCheck *time.Time `json:"next_check,omitempty"`
	Deadline  *time.Time `json:"deadline,omitempty"`
}

// SignalWorkflowRunRequest names a signal sent to a workflow run.
type SignalWorkflowRunRequest struct {
	RunID string `json:"run_id"`
	// Name is the signal's name (ValidateSignalName).
	Name string `json:"name"`
	// Data is what the signal carries; the run sees it as
	// .signals.<name>.data.
	Data interface{} `json:"data,omitempty"`
}

// WorkflowRunStep is one step a run ran, as its history keeps it.
type WorkflowRunStep struct {
	Seq        int        `json:"seq"`
	StepID     string     `json:"step_id"`
	Tool       string     `json:"tool,omitempty"`
	Status     string     `json:"status"`
	Attempt    int        `json:"attempt"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	EndedAt    *time.Time `json:"ended_at,omitempty"`
	DurationMs int64      `json:"duration_ms"`
	// Input is the step's resolved arguments; sensitive ones are redacted.
	Input  interface{} `json:"input,omitempty"`
	Result interface{} `json:"result,omitempty"`
	Error  string      `json:"error,omitempty"`
	// StoredAs is the key later steps read the result under.
	StoredAs  string `json:"stored_as,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	// Held is what a dry run kept of the write it held instead of making
	// (status held).
	Held *WorkflowRunHeldWrite `json:"held,omitempty"`
}

// ListWorkflowRunsRequest selects and pages workflow runs.
type ListWorkflowRunsRequest struct {
	WorkflowName string            `json:"workflow_name,omitempty"`
	Status       WorkflowRunStatus `json:"status,omitempty"`
	Subject      string            `json:"subject,omitempty"`
	// DryRun lists only the dry runs (true) or only the live ones (false).
	DryRun *bool `json:"dry_run,omitempty"`
	// Cursor is the next_cursor of the previous page.
	Cursor string `json:"cursor,omitempty"`
	// Limit bounds the page (default 50, at most 1000).
	Limit int `json:"limit,omitempty"`
	// Mine lists only the runs the caller started.
	Mine bool `json:"-"`
}

// ListWorkflowRunsResponse is a page of workflow runs, newest first.
type ListWorkflowRunsResponse struct {
	Runs []WorkflowRunSummary `json:"runs"`
	// NextCursor fetches the next page; empty on the last one.
	NextCursor string `json:"next_cursor,omitempty"`
}

// GetWorkflowRunRequest names a workflow run and how much of it to return.
type GetWorkflowRunRequest struct {
	RunID string `json:"run_id"`
	// IncludeSteps returns the run's steps (default true). Without them the
	// run's result leaves out the step records of a workflow's default
	// response too (steps, template_vars).
	IncludeSteps bool `json:"include_steps,omitempty"`
	// StepID returns only the steps with this ID.
	StepID string `json:"step_id,omitempty"`
}

// WorkflowRunIdentity tells who a call is for, and gives muster the context
// of a person's call back when it resumes a run the person started on
// another replica or after a restart. The aggregator implements it.
type WorkflowRunIdentity interface {
	// CallerOf returns the person ctx is a call of: their subject and their
	// muster session (token family); empty when ctx carries no person.
	CallerOf(ctx context.Context) (subject, sessionID string)

	// ContextFor returns ctx as a call of the person of subject in their
	// session sessionID, as muster serves the person's own calls: with their
	// login's ID token when muster signs people in. It fails when the session
	// holds no live login of the person any more; muster then acts as nobody
	// else.
	ContextFor(ctx context.Context, subject, sessionID string) (context.Context, error)
}

var (
	workflowRunIdentity      WorkflowRunIdentity
	workflowRunIdentityMutex sync.RWMutex
)

// RegisterWorkflowRunIdentity registers the identity of workflow runs; nil
// unregisters it.
func RegisterWorkflowRunIdentity(h WorkflowRunIdentity) {
	workflowRunIdentityMutex.Lock()
	defer workflowRunIdentityMutex.Unlock()
	workflowRunIdentity = h
}

// GetWorkflowRunIdentity returns the registered identity of workflow runs,
// or nil when no aggregator runs.
func GetWorkflowRunIdentity() WorkflowRunIdentity {
	workflowRunIdentityMutex.RLock()
	defer workflowRunIdentityMutex.RUnlock()
	return workflowRunIdentity
}

// workflowManagementTools are the tools under the workflow_ prefix that
// manage workflows and their runs rather than run a workflow.
var workflowManagementTools = map[string]bool{
	"workflow_list": true, "workflow_get": true, "workflow_create": true, "workflow_update": true,
	"workflow_delete": true, "workflow_validate": true, "workflow_available": true,
	"workflow_run_list": true, "workflow_run_get": true, "workflow_run_cancel": true,
	"workflow_run_retry": true, "workflow_run_signal": true,
}

// IsWorkflowManagementTool reports whether name (workflow_<verb>, without
// the core_ prefix) manages workflows or their runs rather than running a
// workflow_<name>.
func IsWorkflowManagementTool(name string) bool {
	return workflowManagementTools[name]
}
