package engine

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/muster/v5/internal/durable/expr"
	"github.com/giantswarm/muster/v5/internal/durable/history"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// ConditionStalled is set on a run whose followed task reports a heartbeat
// older than its step's maxSilence (reason HeartbeatSilent), or whose wait
// is past its deadline and can't be re-observed (reason DeadlinePassed).
const ConditionStalled = "Stalled"

// The reasons of the Stalled condition.
const (
	StallHeartbeatSilent = "HeartbeatSilent"
	StallDeadlinePassed  = "DeadlinePassed"
)

// deadlineGrace is how long a wait may stay past its deadline without a
// successful re-observation before the run is stalled.
const deadlineGrace = 5 * time.Minute

// handled says whether a step's call answers a handle, a task's or a
// decision's, that a lost response would leave the run without.
func (s *step) handled() bool { return s.def.Start != "" || s.def.Ask != "" }

// replay gives a start or ask the request frozen for its slot, so a retry
// after a lost response carries the same key and arguments.
func (r *runner) replay(a Action) Action {
	p := r.run.Status.PendingCall
	if a.Kind != Call || !a.operation.handled() || p == nil || p.Slot != a.slot {
		return a
	}
	args := decodeResults(p.Args)
	a.Tool, a.Key, a.Args, a.digest = p.Tool, p.Key, args, digest(args)
	return a
}

// freeze checkpoints a start or ask request before its first delivery.
func (r *runner) freeze(a Action) {
	st := &r.run.Status
	if a.Kind != Call || !a.operation.handled() || st.PendingCall != nil {
		return
	}
	st.PendingCall = &v1.ProcedurePendingCall{Slot: a.slot, Tool: a.Tool, Key: a.Key, Args: encodeJSON(a.Args)}
}

// replayOnExit replays a frozen start while the run leaves its state: the
// provider may have begun the task, and the handle it answers is what
// cancels it. A frozen ask has nothing to release and is dropped.
func (r *runner) replayOnExit(values map[string]any) (Action, bool) {
	st := &r.run.Status
	p := st.PendingCall
	if p == nil {
		return Action{}, false
	}
	steps := r.rev.states[st.State].steps
	if st.Step >= len(steps) || steps[st.Step].def.Start == "" {
		st.PendingCall = nil
		return Action{}, false
	}
	s := steps[st.Step]
	args := decodeResults(p.Args)
	a := Action{
		Kind: Call, State: st.State, Attempt: st.Attempts[st.State], Step: s.name, Tool: p.Tool, Args: args, Key: p.Key,
		Timeout: s.timeout, operation: s, values: values, slot: p.Slot, digest: digest(args),
	}
	if st.Iteration != nil {
		a.element = st.Iteration.Index
	}
	return a, true
}

// waitHolds evaluates a wait: its condition, or each named condition, the
// unmet ones listed on the wait, and the party it waits for.
func (r *runner) waitHolds(s *step, values map[string]any) (bool, error) {
	w := r.run.Status.Wait
	if s.party != nil {
		party, err := s.party.Render(values)
		switch {
		case errors.Is(err, expr.ErrUnknown):
		case err != nil:
			return false, err
		default:
			if text, ok := party.(string); ok {
				w.Party = text
			}
		}
	}
	if s.until != nil {
		return s.until.Holds(values)
	}
	var unmet []string
	for _, name := range slices.Sorted(maps.Keys(s.conditions)) {
		holds, err := s.conditions[name].Holds(values)
		if err != nil && !errors.Is(err, expr.ErrUnknown) {
			return false, fmt.Errorf("%s.waitUntil.%s: %w", s.name, name, err)
		}
		if !holds {
			unmet = append(unmet, name)
		}
	}
	if !slices.Equal(w.Unmet, unmet) {
		w.Unmet = unmet
	}
	return len(unmet) == 0, nil
}

// waitPassed records how long a wait whose deadline is estimated took, for
// the estimates of later runs.
func (r *runner) waitPassed(s *step) {
	st := &r.run.Status
	if s.sample == nil || st.Wait == nil {
		return
	}
	r.record(v1.ProcedureRunHistoryEntry{
		Kind: string(history.KindWaitPassed), State: st.State, Step: s.name, Attempt: st.Attempts[st.State],
		Arguments: encodeJSON(map[string]any{"procedureUID": r.rev.ProcedureUID, "durationMs": r.now.Sub(st.Wait.Since.Time).Milliseconds()}),
	})
}

// SampleQuantile is the quantile of earlier waits a SampleDeadline needs.
func (a Action) SampleQuantile() float64 {
	if a.operation == nil || a.operation.sample == nil {
		return 0
	}
	return a.operation.sample.Quantile
}

// SampledDeadline fixes the deadline of a wait estimated from earlier runs:
// times the quantile of their durations, at least its atLeast.
func SampledDeadline(rev *Revision, run Run, a Action, quantile time.Duration, now time.Time) v1.ProcedureRunStatus {
	r := runner{rev: rev, run: copyRun(run), now: now}
	w, s := r.run.Status.Wait, a.operation
	if w == nil || s == nil || s.sample == nil {
		return r.run.Status
	}
	scaled := float64(quantile) * s.sample.Times
	if scaled >= math.MaxInt64 {
		r.bug("ExpressionError", fmt.Sprintf("the estimated deadline of %s exceeds the longest duration", s.name))
		return r.run.Status
	}
	w.Deadline = metav1.NewTime(w.Since.Add(max(time.Duration(scaled), s.deadline)))
	w.Sampled = true
	return r.run.Status
}

// polls says whether the run's wait polls its own observe tool, as an ask
// or a waitUntil with observe does, rather than reading named sources.
func (r *runner) polls() bool {
	st := r.run.Status
	state := r.rev.states[st.State]
	return st.Wait != nil && state != nil && st.Step >= 0 && st.Step < len(state.steps) && (state.steps[st.Step].observe != "" || state.steps[st.Step].def.Ask != "")
}

// Observed applies a refresh of the named sources and followed tasks:
// a failed dependency marks the wait unobserved. Task heartbeat age is
// measured at the time its own poll answered.
func Observed(rev *Revision, run Run, failed, tasksPolled bool, taskAnswers map[string]time.Time, now time.Time) v1.ProcedureRunStatus {
	r := runner{rev: rev, run: copyRun(run), now: now}
	if !r.polls() {
		if failed {
			r.unobserved()
		} else {
			if w := r.run.Status.Wait; w != nil {
				w.UnobservedSince = nil
			}
			r.unstall(StallDeadlinePassed)
		}
	}
	if tasksPolled {
		if silent := r.silentTask(taskAnswers); silent != "" {
			r.stall(StallHeartbeatSilent, silent)
		} else {
			r.unstall(StallHeartbeatSilent)
		}
	}
	return r.run.Status
}

// InlineWait reports whether the current wait polls its own tool or decision.
func InlineWait(rev *Revision, run Run) bool { return (&runner{rev: rev, run: run}).polls() }

// FailedObservation records a failed poll of a wait's own observe tool.
func FailedObservation(rev *Revision, run Run, a Action, unanswered bool, now time.Time) v1.ProcedureRunStatus {
	r := runner{rev: rev, run: copyRun(run), now: now}
	r.unobserved()
	if s := a.operation; s != nil && len(s.conditions) > 0 {
		values := activation(rev, r.run)
		if unanswered && s.id != "" {
			values[s.id] = expr.Unknown(s.id)
		}
		if s.each != nil {
			values[s.def.As] = a.values[s.def.As]
		}
		if _, err := r.waitHolds(s, values); err != nil && !errors.Is(err, expr.ErrUnknown) {
			r.bug("ExpressionError", err.Error())
		}
	}
	return r.run.Status
}

// unobserved marks the wait unobserved since the first failed poll, and
// stalls it once it is past its deadline by more than the grace.
func (r *runner) unobserved() {
	w := r.run.Status.Wait
	if w == nil {
		return
	}
	if w.UnobservedSince == nil {
		at := r.at()
		w.UnobservedSince = &at
	}
	if !r.now.Before(w.Deadline.Add(deadlineGrace)) {
		r.stall(StallDeadlinePassed, fmt.Sprintf("wait %s is past its deadline %s and can't be re-observed since %s",
			w.On, w.Deadline.UTC().Format(time.RFC3339), w.UnobservedSince.UTC().Format(time.RFC3339)))
	}
}

// reobserved clears what a successful poll of the wait's own tool settles.
func (r *runner) reobserved() {
	if w := r.run.Status.Wait; w != nil {
		w.UnobservedSince = nil
	}
	r.unstall(StallDeadlinePassed)
}

// silentTask describes the first followed task whose last answer reports a
// heartbeat older than its step's maxSilence; empty for none.
func (r *runner) silentTask(answers map[string]time.Time) string {
	st := r.run.Status
	results := decodeResults(st.Results)
	for _, slot := range slices.Sorted(maps.Keys(st.Tasks)) {
		task := st.Tasks[slot]
		s := r.stepByID(task.ResultID)
		if !task.Observed || s == nil || s.silence == 0 {
			continue
		}
		reading, _ := results[task.ResultID].(map[string]any)
		if task.Element != nil {
			values, _ := results[task.ResultID].([]any)
			if st.Iteration != nil {
				values = decodeList(st.Iteration.Answers)
			}
			reading = nil
			if *task.Element < len(values) {
				reading, _ = values[*task.Element].(map[string]any)
			}
		}
		beat, _ := reading["heartbeatAt"].(string)
		at, err := time.Parse(time.RFC3339Nano, beat)
		if fresh := answers[slot]; err == nil && !fresh.IsZero() && fresh.Sub(at) > s.silence {
			return fmt.Sprintf("task %s last reported a heartbeat at %s, longer ago than its maxSilence %s", task.Handle, beat, s.silence)
		}
	}
	return ""
}

// observedAny says whether the run holds a reading of a named source or a
// followed task.
func (r *runner) observedAny() bool {
	st := r.run.Status
	for _, task := range st.Tasks {
		if task.Observed {
			return true
		}
	}
	return len(decodeResults(st.Observations)) > 0
}

func (r *runner) stepByID(id string) *step {
	for _, s := range r.rev.states[r.run.Status.State].steps {
		if s.id == id {
			return s
		}
	}
	return nil
}

func (r *runner) stall(reason, message string) {
	meta.SetStatusCondition(&r.run.Status.Conditions, metav1.Condition{
		Type: ConditionStalled, Status: metav1.ConditionTrue, Reason: reason, Message: message, LastTransitionTime: r.at(),
	})
}

// unstall clears a Stalled condition of one of reasons, all when none is given.
func (r *runner) unstall(reasons ...string) {
	c := meta.FindStatusCondition(r.run.Status.Conditions, ConditionStalled)
	if c != nil && (len(reasons) == 0 || slices.Contains(reasons, c.Reason)) {
		meta.RemoveStatusCondition(&r.run.Status.Conditions, ConditionStalled)
	}
}
