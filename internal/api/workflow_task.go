package api

import (
	"context"
	"sync"
	"time"
)

// WorkflowTask is what a task-augmented call of a workflow tool carries
// (MCP tasks): the run the call starts names itself here and goes on without
// the caller, and the call is answered with a task whose ID is the run's.
// Only the call's own workflow takes it, not the workflows its steps call.
type WorkflowTask struct {
	mu      sync.Mutex
	claimed bool
	runID   string
	created time.Time
}

type workflowTaskKey struct{}

// WithWorkflowTask returns ctx carrying task.
func WithWorkflowTask(ctx context.Context, task *WorkflowTask) context.Context {
	return context.WithValue(ctx, workflowTaskKey{}, task)
}

// WorkflowTaskFrom returns the task ctx carries, nil for a plain call.
func WorkflowTaskFrom(ctx context.Context) *WorkflowTask {
	task, _ := ctx.Value(workflowTaskKey{}).(*WorkflowTask)
	return task
}

// Claim reports whether the caller is the first to take the task.
func (t *WorkflowTask) Claim() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.claimed {
		return false
	}
	t.claimed = true
	return true
}

// Started names the run the call started, created at created.
func (t *WorkflowTask) Started(runID string, created time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.runID, t.created = runID, created
}

// Run returns the run the call started, false when it started none.
func (t *WorkflowTask) Run() (runID string, created time.Time, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.runID, t.created, t.runID != ""
}
