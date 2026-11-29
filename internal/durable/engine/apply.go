package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/muster/v5/internal/durable/call"
	"github.com/giantswarm/muster/v5/internal/durable/expr"
	"github.com/giantswarm/muster/v5/internal/durable/history"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// maxSettleSteps bounds the transitions one change may fire, so states that
// move on without steps can't loop forever.
const maxSettleSteps = 64

// maxResultBytes bounds a step's answer as the run keeps it.
const maxResultBytes = 4 << 10

// OutcomeDryRun is the outcome of a dry run that stopped at a call it held.
const OutcomeDryRun = "dryRun"

// CallOutcome is how a call ended, as ApplyCall folds it in.
type CallOutcome struct {
	Class call.Class
	// Answer is the tool's answer as an object; nil when it gave none.
	Answer map[string]any
	// Message is the refusal's or error's text.
	Message string
	// Principal is the subject the call was made as.
	Principal string
	// Args are the arguments the call was made with.
	Args map[string]any
}

// ApplyCall folds the outcome of action, a Call, into the run. An answered
// call advances the step. A refusal holds its arguments and a bug parks the
// run. Transient failures leave the checkpoint available for another try.
func ApplyCall(rev *Revision, run Run, action Action, out CallOutcome, now time.Time) musterv1alpha1.ProcedureRunStatus {
	r := &runner{rev: rev, run: copyRun(run), now: now}
	if out.Class == call.Transient {
		return r.run.Status
	}
	st := &r.run.Status
	st.PendingCall = nil
	row := musterv1alpha1.ProcedureRunHistoryEntry{
		Kind: string(history.KindCalled), State: action.State, Step: action.Step, Attempt: action.Attempt,
		Tool: action.Tool, IdempotencyKey: action.Key, Principal: out.Principal, Outcome: string(out.Class),
		Arguments: encodeJSON(out.Args),
	}
	r.record(row)
	switch out.Class {
	case call.Bug:
		r.bug("CallBug", fmt.Sprintf("%s: %s", action.Tool, out.Message))
	case call.Refusal:
		r.refuse(action, out.Message)
	default:
		r.succeeded(action, out.Answer)
		r.settle()
	}
	return *st
}

// ApplyHeld folds a call a dry run held into the run: the call is recorded as
// held and the run ends with outcome dryRun, since nothing after it can rely
// on an answer it never got. A run that is leaving its state holds its
// cleanup the same way and goes on leaving.
func ApplyHeld(rev *Revision, run Run, action Action, now time.Time) musterv1alpha1.ProcedureRunStatus {
	r := &runner{rev: rev, run: copyRun(run), now: now}
	st := &r.run.Status
	r.record(musterv1alpha1.ProcedureRunHistoryEntry{
		Kind: string(history.KindHeld), State: action.State, Step: action.Step, Attempt: action.Attempt,
		Tool: action.Tool, IdempotencyKey: action.Key, Outcome: "held", Arguments: encodeJSON(action.Args),
	})
	st.PendingCall = nil
	if st.Leaving == nil {
		r.end(OutcomeDryRun)
		return *st
	}
	if action.task != "" || action.background {
		r.succeeded(action, nil)
	}
	r.settle()
	return *st
}

// ApplyObservation folds an answer to action, an Observe, made at now, into
// the run. It reports whether the status changed: an answer equal to the
// last one, before the deadline and without the condition holding, changes
// nothing, so an idle wait writes nothing.
func ApplyObservation(rev *Revision, run Run, action Action, answer map[string]any, now time.Time) (musterv1alpha1.ProcedureRunStatus, bool) {
	r := &runner{rev: rev, run: copyRun(run), now: now}
	st := &r.run.Status
	s := rev.states[st.State].steps[st.Step]
	r.reobserved()
	if s.def.Ask != "" {
		readAnswered(st, action)
		r.answer(s, answer)
		r.settle()
		return r.run.Status, !reflect.DeepEqual(run.Status, r.run.Status)
	}
	results := decodeResults(st.Results)
	if prev, seen := results[s.name]; !seen || !reflect.DeepEqual(normalise(prev), normalise(answer)) {
		r.record(musterv1alpha1.ProcedureRunHistoryEntry{
			Kind: string(history.KindObserved), State: st.State, Step: s.name, Attempt: st.Attempts[st.State],
			Tool: s.observe, Arguments: encodeJSON(answer),
		})
		r.keepResult(s.name, answer)
		at := r.at()
		st.Wait.ObservedAt = &at
	}
	values := activation(rev, r.run)
	if s.each != nil {
		values[s.def.As] = action.values[s.def.As]
	}
	holds, err := r.waitHolds(s, values)
	if err != nil && !errors.Is(err, expr.ErrUnknown) {
		r.bug("ExpressionError", err.Error())
		return *st, true
	}
	switch {
	case holds:
		r.waitPassed(s)
		st.Wait = nil
		r.finishElement(s, answer)
		r.settle()
	case !action.HoldDeadline && !now.Before(action.Deadline):
		r.deadlinePassed(s, action.Deadline, values)
		r.settle()
	}
	return *st, !reflect.DeepEqual(run.Status, *st)
}

// deadlinePassed acts on a wait's atDeadline after an observation at or
// after its deadline didn't satisfy the condition.
func (r *runner) deadlinePassed(s *step, deadline time.Time, values map[string]any) {
	st := &r.run.Status
	unmet := ""
	if s.until != nil {
		unmet = s.until.String()
	} else if st.Wait != nil {
		unmet = strings.Join(st.Wait.Unmet, ", ")
	}
	reason := fmt.Sprintf("deadline %s of step %s passed; re-observed at %s, %s still unmet",
		deadline.UTC().Format(time.RFC3339), s.name, r.now.UTC().Format(time.RFC3339), unmet)
	r.record(musterv1alpha1.ProcedureRunHistoryEntry{Kind: string(history.KindObserved), State: st.State, Step: s.name, Attempt: st.Attempts[st.State], Outcome: "deadline", Arguments: encodeJSON(map[string]any{"deadline": deadline, "atDeadline": s.atDeadline, "unmet": unmet})})
	switch {
	case s.fallback != nil:
		v, err := s.fallback.Render(values)
		if err != nil {
			r.bug("ExpressionError", fmt.Sprintf("%s.atDeadline.default: %v", s.name, err))
			return
		}
		st.Wait = nil
		r.finishElement(s, v)
	case s.outcome != "":
		r.beginExit("", s.outcome, "")
	case s.atDeadline == AtDeadlineEscalate:
		r.escalate(reason)
	case s.atDeadline == atDeadlinePass:
		st.Wait = nil
		r.finishElement(s, nil)
	case s.atDeadline == atDeadlineReobserve:
		duration := s.deadline
		if s.deadlineExpr != nil {
			var err error
			duration, err = expr.ParseDuration(st.Wait.Period)
			if err != nil {
				r.bug("ExpressionError", err.Error())
				return
			}
		}
		next := deadline.Add(duration)
		if !next.After(r.now) {
			next = r.now.Add(duration)
		}
		st.Wait.Deadline = metav1.NewTime(next)
	default:
		st.Escalation = &musterv1alpha1.ProcedureRunEscalation{From: st.State, Reason: reason}
		r.beginExit(s.atDeadline, "", "")
	}
}

// escalate moves the run to its escalate state, or blocks it there is none
// or it is already there.
func (r *runner) escalate(reason string) {
	st := &r.run.Status
	esc := r.rev.Spec.Escalate
	if esc == "" || st.State == esc {
		r.block(reason)
		return
	}
	st.Escalation = &musterv1alpha1.ProcedureRunEscalation{From: st.State, Reason: reason}
	r.beginExit(esc, "", "")
}

// block stops the run where it is until a new revision moves it: it ends
// with outcome blocked, recording why.
func (r *runner) block(reason string) {
	st := &r.run.Status
	st.Escalation = &musterv1alpha1.ProcedureRunEscalation{From: st.State, Reason: reason}
	r.end("blocked")
}

// enter makes the run enter a state: a new attempt of it, its first step
// next, its steps' earlier answers forgotten.
func (r *runner) enter(name string) {
	st := &r.run.Status
	if st.State != "" {
		st.Previous = st.State
	}
	st.State = name
	st.Visited = append(st.Visited, name)
	if st.Attempts == nil {
		st.Attempts = map[string]int{}
	}
	st.Attempts[name]++
	r.unstall()
	for slot := range st.Effects {
		if !strings.HasPrefix(slot, "ensure.") {
			delete(st.Effects, slot)
		}
	}
	st.Iteration = nil
	st.Refusals = nil
	st.Step = 0
	st.Wait = nil
	if a := st.Admission; a != nil && !a.Admitted {
		// Leaving the state withdraws a request its admit step made.
		st.Admission = nil
	}
	at := r.at()
	st.EnteredAt = &at
	results := decodeResults(st.Results)
	for _, s := range r.rev.states[name].steps {
		delete(results, s.id)
		// A wait without an id keeps its last answer by its path.
		delete(results, s.name)
	}
	st.Results = encodeJSON(results)
	r.record(musterv1alpha1.ProcedureRunHistoryEntry{Kind: string(history.KindEntered), State: name, Attempt: st.Attempts[name]})
}

// end ends the run with an outcome.
func (r *runner) end(outcome string) {
	st := &r.run.Status
	st.Ended, st.Outcome, st.Wait = true, outcome, nil
	r.unstall()
	at := r.at()
	st.EndedAt = &at
	r.record(musterv1alpha1.ProcedureRunHistoryEntry{Kind: string(history.KindEnded), State: st.State, Outcome: outcome})
}

// settle moves the run on until it needs something from outside: a call,
// an observation, or nothing because it ended.
func (r *runner) settle() {
	// Named source arguments can depend on the new state or a step result.
	// Refresh them at the controller boundary before taking another decision.
	if len(r.rev.sources) == 0 {
		r.plan()
	}
}

// forgetAnswer drops the last answer a wait without an id keeps by its
// path to tell a changed answer from an unchanged one.
func (r *runner) forgetAnswer(s *step) {
	if s.id != "" || s.observe == "" {
		return
	}
	results := decodeResults(r.run.Status.Results)
	if _, ok := results[s.name]; ok {
		delete(results, s.name)
		r.run.Status.Results = encodeJSON(results)
	}
}

// keepResult keeps a step's answer by its id, small: a larger answer is
// replaced by a note that it was too large.
func (r *runner) keepResult(id string, answer any) {
	if id == "" {
		return
	}
	st := &r.run.Status
	results := decodeResults(st.Results)
	v := answer
	if raw, err := json.Marshal(answer); err != nil || len(raw) > maxResultBytes {
		v = map[string]any{"tooLarge": true}
	}
	results[id] = v
	st.Results = encodeJSON(results)
}

// normalise round-trips a value through JSON so an answer compares equal to
// the same answer read back from the status.
func normalise(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	if json.Unmarshal(raw, &out) != nil {
		return v
	}
	return out
}
