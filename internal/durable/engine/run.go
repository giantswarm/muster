package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/muster/v5/internal/durable/expr"
	"github.com/giantswarm/muster/v5/internal/durable/history"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// Run is what the engine reads of a ProcedureRun.
type Run struct {
	// CancelRequest is the reason already present on a run before its first checkpoint.
	CancelRequest string
	DryRun        bool
	Namespace     string
	Input         *apiextensionsv1.JSON
	// Queue and Fields are a triggered run's admission request: it waits
	// in Queue before its first step.
	Queue   string
	Fields  *apiextensionsv1.JSON
	UID     string
	Subject string
	Status  musterv1alpha1.ProcedureRunStatus
}

// ActionKind is the kind of external thing a run needs next.
type ActionKind int

const (
	// None: the run needs nothing; it has ended or is blocked.
	None ActionKind = iota
	// Call: make the step's call.
	Call
	// Observe: poll the step's observation, now or when it is due.
	Observe
	// Settle: the status is between steps (after a migration or a crash
	// before the next step was reached); Settle moves it on.
	Settle
	// Child: start or recover the run step's child by ChildKey.
	Child
	// CancelChildren: ask each live child to cancel.
	CancelChildren
	// SampleDeadline: fix a wait's deadline from earlier runs' durations,
	// the SampleQuantile of them, with SampledDeadline.
	SampleDeadline
	// Admit: request a lease in Queue with Args {class, fields}, or wait
	// for it; ApplyAdmission folds the grant in.
	Admit
	// Release: return the lease in Queue with ApplyAdmission.
	Release
)

// Action is the one external thing a run needs next.
type Action struct {
	// HoldDeadline keeps a deadline action pending while another source it reads is unobserved.
	HoldDeadline bool
	// Principal is the subject of the reading being applied, empty for muster.
	Principal  string
	element    int
	background bool
	operation  *step
	values     map[string]any
	slot       string
	digest     string
	version    int64
	task       string
	// ChildKey identifies one child across retries, independent of its object name.
	ChildKey string
	Timeout  time.Duration
	Kind     ActionKind
	State    string
	// Step is the step's id, or "#<n>" for one without.
	Step    string
	Attempt int
	// Tool is the call's or observation's tool, as <MCPServer>.<tool>.
	Tool string
	// Args are the evaluated arguments.
	Args map[string]any
	// Key is a call's idempotency key.
	Key string
	// Deadline is when an observed wait's deadline passes.
	Deadline time.Time
	// Queue is the Queue an Admit or a Release names.
	Queue string
	// Implicit marks the admission a triggered run waits for before its
	// first step, which is no step of the revision.
	Implicit bool
	// InputError says why an Admit's fields can't be rendered yet.
	InputError string
}

// Start pins rev on a run that has no status yet and enters the start
// state.
func Start(rev *Revision, run Run, now time.Time) musterv1alpha1.ProcedureRunStatus {
	st := musterv1alpha1.ProcedureRunStatus{
		Signals:        run.Status.Signals,
		HistorySeq:     run.Status.HistorySeq,
		PendingHistory: run.Status.PendingHistory,
		Revision:       &musterv1alpha1.ProcedureRunRevision{Generation: rev.Generation, ProcedureUID: rev.ProcedureUID},
		Mode:           rev.Spec.Mode,
	}
	if st.Mode == "" || run.DryRun {
		st.Mode = musterv1alpha1.ProcedureModeDryRun
	}
	run.Status = st
	r := &runner{rev: rev, run: run, now: now}
	r.enter(rev.Spec.Start)
	if run.CancelRequest != "" {
		return Cancel(rev, r.run, run.CancelRequest, now)
	}
	r.settle()
	return r.run.Status
}

// Next returns what the run needs next. It errs only for a status that
// doesn't fit the revision, such as a state the revision doesn't have.
func Next(rev *Revision, run Run) (Action, error) {
	st := run.Status
	if st.Ended || st.State == "" {
		return Action{}, nil
	}
	s, ok := rev.states[st.State]
	if !ok {
		return Action{}, fmt.Errorf("revision %d of %s has no state %q", rev.Generation, rev.Name, st.State)
	}
	if st.Step < 0 || st.Step > len(s.steps) {
		return Action{}, fmt.Errorf("invalid step %d in %s", st.Step, st.State)
	}
	r := runner{rev: rev, run: copyRun(run)}
	action := r.plan()
	if !reflect.DeepEqual(r.run.Status, run.Status) {
		return Action{Kind: Settle}, nil
	}
	return action, nil
}

// SettleRun moves a status that sits between steps on to its next step or
// transition.
func SettleRun(rev *Revision, run Run, now time.Time) musterv1alpha1.ProcedureRunStatus {
	r := &runner{rev: rev, run: copyRun(run), now: now}
	r.plan()
	return r.run.Status
}

// activation is what expressions read: the subject, the run and the answer
// of every step that has one.
func activation(rev *Revision, run Run) map[string]any {
	st := run.Status
	runVars := map[string]any{
		"state":        st.State,
		"previous":     st.Previous,
		"cancelReason": st.CancelReason,
		"visited":      toAnySlice(st.Visited),
		"attempts":     toAnyMap(st.Attempts),
	}
	if st.Escalation != nil {
		runVars["escalation"] = map[string]any{"from": st.Escalation.From, "reason": st.Escalation.Reason}
	}
	a := map[string]any{varSubject: run.Subject, varRun: runVars, varSignals: expr.Signals(decodeResults(st.Signals)), "input": decodeResults(run.Input)}
	results := decodeResults(st.Results)
	for _, id := range rev.stepIDs {
		if v, ok := results[id]; ok {
			a[id] = v
		}
	}
	for id := range st.HeldUnknowns {
		a[id] = expr.Unknown(id)
	}
	for id, task := range st.Tasks {
		if !task.Observed {
			if task.ResultID != "" {
				id = task.ResultID
			}
			a[id] = expr.Unknown(id)
		}
	}
	observed := decodeResults(st.Observations)
	for name := range rev.sources {
		if v, ok := observed[name]; ok {
			a[name] = v
		} else {
			a[name] = expr.Unknown(name)
		}
	}
	for _, name := range rev.letOrder {
		v, err := rev.let[name].Render(a)
		switch {
		case errors.Is(err, expr.ErrUnknown):
			if names := expr.UnknownNames(err); len(names) > 0 {
				a[name] = expr.Unknown(names...)
			} else {
				a[name] = expr.Unknown(name)
			}
		case err != nil:
			a[name] = expr.DeferredError(err)
		default:
			a[name] = v
		}
	}
	return a
}

func toAnySlice(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

func toAnyMap(m map[string]int) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = int64(v)
	}
	return out
}

func decodeResults(j *apiextensionsv1.JSON) map[string]any {
	out := map[string]any{}
	if j != nil && len(j.Raw) > 0 {
		_ = json.Unmarshal(j.Raw, &out)
	}
	return out
}

func encodeJSON(v any) *apiextensionsv1.JSON {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return &apiextensionsv1.JSON{Raw: raw}
}

func copyRun(run Run) Run {
	run.Status = *run.Status.DeepCopy()
	return run
}

// runner applies one change to a copy of a run's status.
type runner struct {
	rev *Revision
	run Run
	now time.Time
}

func (r *runner) at() metav1.Time { return metav1.NewTime(r.now.UTC().Truncate(time.Second)) }

// record appends a history row to the status's pending history.
func (r *runner) record(e musterv1alpha1.ProcedureRunHistoryEntry) {
	st := &r.run.Status
	if e.Arguments != nil {
		e.Arguments = &apiextensionsv1.JSON{Raw: history.BoundedArguments(e.Arguments.Raw)}
	}
	st.HistorySeq++
	e.Seq, e.At = st.HistorySeq, r.at()
	st.PendingHistory = append(st.PendingHistory, e)
}

// HistoryEntries converts a status's pending rows into history entries of
// the run.
func HistoryEntries(runUID, namespace, name, procedure string, st musterv1alpha1.ProcedureRunStatus) []history.Entry {
	out := make([]history.Entry, 0, len(st.PendingHistory))
	revision := ""
	if st.Revision != nil {
		revision = fmt.Sprint(st.Revision.Generation)
	}
	for _, p := range st.PendingHistory {
		e := history.Entry{
			RunUID: runUID, Seq: p.Seq, At: p.At.UTC(), Namespace: namespace, Run: name, Procedure: procedure,
			Revision: revision, Mode: string(st.Mode), Kind: history.Kind(p.Kind), State: p.State, Step: p.Step,
			Attempt: p.Attempt, Tool: p.Tool, Server: p.Server, Listed: p.Listed, Destructive: p.Destructive,
			Idempotent: p.Idempotent, IdempotencyKey: p.IdempotencyKey, Principal: p.Principal, Outcome: p.Outcome,
		}
		if p.Arguments != nil {
			e.Arguments = p.Arguments.Raw
		}
		if p.ObservationVersions != nil {
			e.ObservationVersions = p.ObservationVersions.Raw
		}
		out = append(out, e)
	}
	return out
}
