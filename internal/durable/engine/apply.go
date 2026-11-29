package engine

import (
	"encoding/json"
	"fmt"
	"reflect"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/muster/v5/internal/durable/call"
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
// call is recorded and the run moves on; a refusal or a bug is recorded and
// escalates the run (or blocks it without an escalate state); a transient
// failure changes nothing, so the controller tries again later with the
// same key.
func ApplyCall(rev *Revision, run Run, action Action, out CallOutcome, now time.Time) musterv1alpha1.ProcedureRunStatus {
	r := &runner{rev: rev, run: copyRun(run), now: now}
	if out.Class == call.Transient {
		return r.run.Status
	}
	st := &r.run.Status
	row := musterv1alpha1.ProcedureRunHistoryEntry{
		Kind: string(history.KindCalled), State: action.State, Step: action.Step, Attempt: action.Attempt,
		Tool: action.Tool, IdempotencyKey: action.Key, Principal: out.Principal, Outcome: string(out.Class),
		Arguments: encodeJSON(out.Args),
	}
	r.record(row)
	if out.Class != call.OK {
		r.escalate(fmt.Sprintf("the call %s of step %s was refused (%s): %s", action.Tool, action.Step, out.Class, out.Message))
		r.settle()
		return *st
	}
	r.keepResult(action.Step, out.Answer)
	st.Step++
	r.settle()
	return *st
}

// ApplyHeld folds a call a dry run held into the run: the call is recorded as
// held and the run ends with outcome dryRun, since nothing after it can rely
// on an answer it never got.
func ApplyHeld(rev *Revision, run Run, action Action, now time.Time) musterv1alpha1.ProcedureRunStatus {
	r := &runner{rev: rev, run: copyRun(run), now: now}
	r.record(musterv1alpha1.ProcedureRunHistoryEntry{
		Kind: string(history.KindHeld), State: action.State, Step: action.Step, Attempt: action.Attempt,
		Tool: action.Tool, IdempotencyKey: action.Key, Outcome: "held", Arguments: encodeJSON(action.Args),
	})
	r.end(OutcomeDryRun)
	return r.run.Status
}

// ApplyObservation folds an answer to action, an Observe, made at now, into
// the run. It reports whether the status changed: an answer equal to the
// last one, before the deadline and without the condition holding, changes
// nothing, so an idle wait writes nothing.
func ApplyObservation(rev *Revision, run Run, action Action, answer map[string]any, now time.Time) (musterv1alpha1.ProcedureRunStatus, bool) {
	r := &runner{rev: rev, run: copyRun(run), now: now}
	st := &r.run.Status
	s := rev.states[st.State].steps[st.Step]
	results := decodeResults(st.Results)
	if prev, seen := results[s.id]; !seen || !reflect.DeepEqual(normalise(prev), normalise(answer)) {
		r.record(musterv1alpha1.ProcedureRunHistoryEntry{
			Kind: string(history.KindObserved), State: st.State, Step: s.name, Attempt: st.Attempts[st.State],
			Tool: s.observe, Arguments: encodeJSON(answer),
		})
		r.keepResult(s.id, answer)
		at := r.at()
		st.Wait.ObservedAt = &at
	}
	holds, _ := s.until.Holds(activation(rev, r.run))
	switch {
	case holds:
		st.Wait = nil
		st.Step++
		r.settle()
	case !now.Before(action.Deadline):
		r.deadlinePassed(s, action.Deadline)
		r.settle()
	}
	return *st, !reflect.DeepEqual(run.Status, *st)
}

// deadlinePassed acts on a wait's atDeadline after an observation at or
// after its deadline didn't satisfy the condition.
func (r *runner) deadlinePassed(s *step, deadline time.Time) {
	reason := fmt.Sprintf("deadline %s of step %s passed; re-observed at %s, %s still unmet",
		deadline.UTC().Format(time.RFC3339), s.name, r.now.UTC().Format(time.RFC3339), s.until.String())
	if s.atDeadline == AtDeadlineEscalate {
		r.escalate(reason)
		return
	}
	r.run.Status.Escalation = &musterv1alpha1.ProcedureRunEscalation{From: r.run.Status.State, Reason: reason}
	r.enter(s.atDeadline)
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
	r.enter(esc)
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
	st.Step = 0
	st.Wait = nil
	at := r.at()
	st.EnteredAt = &at
	results := decodeResults(st.Results)
	for _, s := range r.rev.states[name].steps {
		delete(results, s.id)
	}
	st.Results = encodeJSON(results)
	r.record(musterv1alpha1.ProcedureRunHistoryEntry{Kind: string(history.KindEntered), State: name, Attempt: st.Attempts[name]})
}

// end ends the run with an outcome.
func (r *runner) end(outcome string) {
	st := &r.run.Status
	st.Ended, st.Outcome, st.Wait = true, outcome, nil
	at := r.at()
	st.EndedAt = &at
	r.record(musterv1alpha1.ProcedureRunHistoryEntry{Kind: string(history.KindEnded), State: st.State, Outcome: outcome})
}

// settle moves the run on until it needs something from outside: a call,
// an observation, or nothing because it ended.
func (r *runner) settle() {
	st := &r.run.Status
	for range maxSettleSteps {
		if st.Ended {
			return
		}
		s := r.rev.states[st.State]
		if st.Step < len(s.steps) {
			if step := s.steps[st.Step]; step.isWait() && st.Wait == nil {
				st.Wait = &musterv1alpha1.ProcedureRunWait{
					On: step.name, Since: r.at(), Deadline: metav1.NewTime(r.at().Add(step.deadline)), AtDeadline: step.atDeadline,
				}
			}
			return
		}
		r.transition(s)
	}
	r.block(fmt.Sprintf("more than %d transitions without a step between them", maxSettleSteps))
}

// transition fires the first transition of s whose condition holds.
func (r *runner) transition(s *state) {
	a := activation(r.rev, r.run)
	for _, t := range s.transitions {
		if t.when != nil {
			if holds, _ := t.when.Holds(a); !holds {
				continue
			}
		}
		if t.end != "" {
			r.end(t.end)
			return
		}
		r.enter(t.to)
		return
	}
	r.escalate(fmt.Sprintf("no transition of state %s holds", s.name))
}

// keepResult keeps a step's answer by its id, small: a larger answer is
// replaced by a note that it was too large.
func (r *runner) keepResult(id string, answer map[string]any) {
	if id == "" {
		return
	}
	st := &r.run.Status
	results := decodeResults(st.Results)
	var v any = answer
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
