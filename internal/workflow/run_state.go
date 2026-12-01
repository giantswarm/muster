package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"

	"github.com/mark3labs/mcp-go/mcp"
)

// runState is what a run needs to go on from its next top-level step after
// its replica stopped: the position of that step and what the steps before
// it produced. The run store keeps it as the run's state (JSON).
type runState struct {
	// RunID is the run's ID; not kept, the run row has it.
	RunID string `json:"-"`
	// Next is the index of the next top-level step to run.
	Next int `json:"next"`
	// Attempt is the attempt of step Next, from 1; 0 counts as 1.
	Attempt int `json:"attempt,omitempty"`
	// InFlight is set while step Next runs: a replica that finds it set
	// on a run it claims knows the step was interrupted.
	InFlight bool `json:"inFlight,omitempty"`

	Input        map[string]interface{} `json:"input"`
	Vars         map[string]interface{} `json:"vars,omitempty"`
	Results      map[string]interface{} `json:"results,omitempty"`
	Records      []stepMetadata         `json:"records,omitempty"`
	TemplateVars []string               `json:"templateVars,omitempty"`

	// LastStepID is the last plain tool step that returned a result, which
	// the default response merges in. LastIsError marks an error result,
	// whose content LastErrorData holds.
	LastStepID    string      `json:"lastStepId,omitempty"`
	LastIsError   bool        `json:"lastIsError,omitempty"`
	LastErrorData interface{} `json:"lastErrorData,omitempty"`

	// Debug is the reserved _debug argument the run was started with.
	Debug bool `json:"debug,omitempty"`
	// Redacted marks a run whose input held a value passed to a sensitive
	// tool argument: muster keeps no such value, so the run cannot resume.
	Redacted bool `json:"redacted,omitempty"`
	// StepSeq is the sequence number of the run's last step row.
	StepSeq int `json:"stepSeq,omitempty"`
	// WaitingForTools is when a resumed run first found tools of its
	// workflow missing.
	WaitingForTools *time.Time `json:"waitingForTools,omitempty"`

	// Progress is how far step Next got when it is a wait, repeat or
	// workflow step that made the run wait; nil otherwise.
	Progress *stepProgress `json:"progress,omitempty"`
	// Waiting is what a waiting run waits for.
	Waiting *api.WorkflowRunWait `json:"waiting,omitempty"`
	// Depth is how deep the run is in a chain of child runs: 0 for a run
	// no workflow step started.
	Depth int `json:"depth,omitempty"`
	// Signals are the latest signal of each name the run has read, up to
	// the run event SignalSeq; Taken is, per name, the sequence number of
	// the signal a wait took.
	Signals   map[string]runSignal `json:"signals,omitempty"`
	SignalSeq int64                `json:"signalSeq,omitempty"`
	Taken     map[string]int64     `json:"taken,omitempty"`
	// CancelChecked is when cancelWhen was last checked, CancelChecks how
	// often it was.
	CancelChecked *time.Time `json:"cancelChecked,omitempty"`
	CancelChecks  int        `json:"cancelChecks,omitempty"`
	// CancelSubscription is the subscription of cancelWhen's event, and
	// CancelSeq the last delivered run event cancelWhen looked at.
	CancelSubscription string `json:"cancelSubscription,omitempty"`
	CancelSeq          int64  `json:"cancelSeq,omitempty"`
	// DeliveredSeq is the last delivered run event the run read: a wait on
	// an event that begins looks at the occurrences after it.
	DeliveredSeq int64 `json:"deliveredSeq,omitempty"`

	// signalView is Signals as templates see them (signalValues).
	signalView map[string]interface{}
}

// newRunState is the state of a run about to start with input.
func newRunState(input map[string]interface{}, debug bool) *runState {
	return &runState{
		Input:        input,
		Vars:         map[string]interface{}{},
		Results:      map[string]interface{}{},
		TemplateVars: []string{},
		Debug:        debug,
	}
}

// decodeRunState reads a state a run kept.
func decodeRunState(raw json.RawMessage) (*runState, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("the run kept no state")
	}
	var st runState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("the run's state is unreadable: %w", err)
	}
	if st.Input == nil {
		st.Input = map[string]interface{}{}
	}
	if st.Vars == nil {
		st.Vars = map[string]interface{}{}
	}
	if st.Results == nil {
		st.Results = map[string]interface{}{}
	}
	if st.TemplateVars == nil {
		st.TemplateVars = []string{}
	}
	return &st, nil
}

// encode returns the state as the run keeps it.
func (st *runState) encode() (json.RawMessage, error) {
	raw, err := json.Marshal(st)
	if err != nil {
		return nil, fmt.Errorf("failed to encode the run's state: %w", err)
	}
	return raw, nil
}

// attempt is the attempt of step Next, from 1.
func (st *runState) attempt() int {
	return max(st.Attempt, 1)
}

// context is the execution context the run's steps run in, sharing the
// state's maps: what the steps record lands in the state.
func (st *runState) context() *executionContext {
	return &executionContext{
		input:        st.Input,
		variables:    st.Vars,
		results:      st.Results,
		templateVars: st.TemplateVars,
		stepMetadata: st.Records,
		signals:      st.signalValues(),
	}
}

// sync takes over what a step appended to the execution context.
func (st *runState) sync(execCtx *executionContext) {
	st.Records = execCtx.stepMetadata
	st.TemplateVars = execCtx.templateVars
}

// noteLast remembers the result of the plain tool step stepID.
func (st *runState) noteLast(stepID string, result *mcp.CallToolResult) {
	st.LastStepID, st.LastIsError, st.LastErrorData = stepID, result.IsError, nil
	if result.IsError {
		st.LastErrorData = parseResultContent(result)
	}
}

// callScope names the tool calls of a run in their idempotency keys:
// "<run>/<prefix><step><suffix>/<attempt>".
type callScope struct {
	runID   string
	attempt int
	// prefix is "onFailure." for the cleanup steps.
	prefix string
	// suffix is "_<index>" in a forEach iteration, "_<outer>_<index>" in a
	// nested one: the suffix of the iteration's result keys.
	suffix string
}

type callScopeKey struct{}

// withRunCalls returns ctx whose tool calls are those of attempt of the
// current top-level step of run runID; ctx unchanged without a run.
func withRunCalls(ctx context.Context, runID string, attempt int) context.Context {
	if runID == "" {
		return ctx
	}
	return context.WithValue(ctx, callScopeKey{}, callScope{runID: runID, attempt: attempt})
}

// withCallPrefix prefixes the step names of ctx's calls.
func withCallPrefix(ctx context.Context, prefix string) context.Context {
	scope, ok := ctx.Value(callScopeKey{}).(callScope)
	if !ok {
		return ctx
	}
	scope.prefix += prefix
	return context.WithValue(ctx, callScopeKey{}, scope)
}

// withCallSuffix appends suffix to the step names of ctx's calls.
func withCallSuffix(ctx context.Context, suffix string) context.Context {
	scope, ok := ctx.Value(callScopeKey{}).(callScope)
	if !ok {
		return ctx
	}
	scope.suffix += suffix
	return context.WithValue(ctx, callScopeKey{}, scope)
}

// runOf returns the run whose step makes the calls of ctx, "" outside a run.
func runOf(ctx context.Context) string {
	scope, _ := ctx.Value(callScopeKey{}).(callScope)
	return scope.runID
}

// idempotencyKey is the key of the call of step in ctx's run, and false
// outside a run.
func idempotencyKey(ctx context.Context, step string) (string, bool) {
	scope, ok := ctx.Value(callScopeKey{}).(callScope)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("%s/%s%s%s/%d", scope.runID, scope.prefix, step, scope.suffix, max(scope.attempt, 1)), true
}

// keyed returns ctx whose tool call carries the idempotency key of step in
// _meta (api.IdempotencyKeyRequestMetaKey): a repeat of the same attempt
// sends the same key, so a tool that honours keys makes its effect once.
func keyed(ctx context.Context, step string) context.Context {
	key, ok := idempotencyKey(ctx, step)
	if !ok {
		return ctx
	}
	entries := maps.Clone(api.CallerMeta(ctx))
	if entries == nil {
		entries = map[string]any{}
	}
	entries[api.IdempotencyKeyRequestMetaKey] = key
	withKey, err := api.WithCallerMeta(ctx, entries)
	if err != nil {
		return ctx
	}
	return withKey
}
