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

// maxResultBytes bounds one step's answer as the run keeps it. Real tool
// answers, such as CI verdicts with many checks, run to several KiB.
const maxResultBytes = 64 << 10

// maxResultsBytes bounds all the answers a run keeps, its steps' results and
// its named observations together, so its status stays well below the API
// server's object size limit. The results come first; see keptObservation.
const maxResultsBytes = 512 << 10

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
	// Compare what the run would keep: an answer kept as too large is the
	// same note on every poll until its size changes.
	if prev, seen := results[s.name]; !seen || !reflect.DeepEqual(normalise(prev), normalise(r.kept(s.name, answer).value)) {
		r.record(musterv1alpha1.ProcedureRunHistoryEntry{
			Kind: string(history.KindObserved), State: st.State, Step: s.name, Attempt: st.Attempts[st.State],
			Tool: s.observe, Principal: action.Principal, Arguments: encodeJSON(answer),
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
	r.record(musterv1alpha1.ProcedureRunHistoryEntry{Kind: string(history.KindDecided), State: st.State, Step: s.name, Attempt: st.Attempts[st.State], Outcome: "deadline", Arguments: encodeJSON(map[string]any{"deadline": deadline, "atDeadline": s.atDeadline, "unmet": unmet})})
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
		delete(st.HeldUnknowns, s.id)
	}
	if len(st.HeldUnknowns) == 0 {
		st.HeldUnknowns = nil
	}
	st.Results = encodeJSON(results)
	r.record(musterv1alpha1.ProcedureRunHistoryEntry{Kind: string(history.KindEntered), State: name, Attempt: st.Attempts[name]})
}

// end ends the run with an outcome. A dry run that held at least one write
// records OutcomeDryRun and keeps the transition's outcome in status.dryRun.wouldEnd.
func (r *runner) end(outcome string) {
	st := &r.run.Status
	if st.Mode == musterv1alpha1.ProcedureModeDryRun && st.HeldWrites > 0 &&
		outcome != OutcomeDryRun && st.CancelReason == "" && outcome != "blocked" {
		st.DryRun = &musterv1alpha1.ProcedureRunDryRun{WouldEnd: outcome}
		outcome = OutcomeDryRun
	}
	r.endRaw(outcome)
}

func (r *runner) endRaw(outcome string) {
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

// keptResult is what the run keeps of a step's answer.
type keptResult struct {
	value any
	// limit is "step" or "run" when value is the note that the answer was
	// too large: past maxResultBytes, or past maxResultsBytes with the run's
	// other kept answers. Empty when value is the answer.
	limit string
	bytes int
}

// kept is what keepResult would keep of answer as the result of step id.
func (r *runner) kept(id string, answer any) keptResult {
	return r.keptWithin(id, answer, maxResultBytes)
}

// keptWithin is kept with its own bound for this one answer: a fan-out's
// views carry each child's kept answers, so they are bounded by the run's
// budget only.
func (r *runner) keptWithin(id string, answer any, bound int) keptResult {
	raw, err := json.Marshal(answer)
	k := keptResult{value: answer, bytes: len(raw)}
	switch {
	case err != nil || len(raw) > bound:
		k.limit = "step"
	default:
		results := decodeResults(r.run.Status.Results)
		results[id] = answer
		if sizeOf(results) > maxResultsBytes {
			k.limit = "run"
		}
	}
	return k.noted()
}

// keptObservation is what the run would keep of answer as the reading of
// its named source name: up to maxResultBytes, within what the run's results
// leave of maxResultsBytes. The results come first: a step's answer is kept
// once, while a source is read again, so a reading kept as too large for the
// budget is kept whole once the results leave room for it.
func (r *runner) keptObservation(name string, answer any) keptResult {
	raw, err := json.Marshal(answer)
	k := keptResult{value: answer, bytes: len(raw)}
	switch {
	case err != nil || len(raw) > maxResultBytes:
		k.limit = "step"
	default:
		observed := decodeResults(r.run.Status.Observations)
		observed[name] = answer
		if sizeOf(decodeResults(r.run.Status.Results))+sizeOf(observed) > maxResultsBytes {
			k.limit = "run"
		}
	}
	return k.noted()
}

// noted replaces the value of a kept result past a bound with the note of
// its size.
func (k keptResult) noted() keptResult {
	if k.limit != "" {
		k.value = map[string]any{"tooLarge": true, "bytes": k.bytes}
	}
	return k
}

// sizeOf is m's encoded size; one that cannot be encoded is past any
// bound.
func sizeOf(m map[string]any) int {
	all := encodeJSON(m)
	if all == nil {
		return maxResultsBytes + 1
	}
	return len(all.Raw)
}

// keepResult keeps a step's answer by its id. An answer past maxResultBytes,
// or one that would take the run's kept answers past maxResultsBytes, is
// replaced by a note of its size, and the history says which bound it passed.
func (r *runner) keepResult(id string, answer any) {
	r.keep(id, r.kept(id, answer))
}

// keep keeps k as the result of step id.
func (r *runner) keep(id string, k keptResult) {
	if id == "" {
		return
	}
	st := &r.run.Status
	results := decodeResults(st.Results)
	r.recordTooLarge(id, results[id], k)
	results[id] = k.value
	st.Results = encodeJSON(results)
}

// recordTooLarge records a resultTooLarge row for id when k is the note that
// its answer was too large and old, what the run kept before, is not that
// same note.
func (r *runner) recordTooLarge(id string, old any, k keptResult) {
	if k.limit == "" || reflect.DeepEqual(normalise(old), normalise(k.value)) {
		return
	}
	r.record(musterv1alpha1.ProcedureRunHistoryEntry{
		Kind: "resultTooLarge", State: r.run.Status.State, Step: id,
		Arguments: encodeJSON(map[string]any{"bytes": k.bytes, "limit": k.limit}),
	})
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
