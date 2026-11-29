package engine

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/muster/v5/internal/durable/expr"
	"github.com/giantswarm/muster/v5/internal/durable/history"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// plan drives local changes and returns the first effect whose result must be
// checkpointed before the run can go further.
func (r *runner) plan() Action {
	st := &r.run.Status
	visits := len(st.Visited)
	for range maxSettleSteps {
		if st.Ended || meta.IsStatusConditionTrue(st.Conditions, "Bug") {
			return Action{}
		}
		before := st.HistorySeq
		a, err := r.planState()
		if err != nil {
			if !errors.Is(err, expr.ErrUnknown) {
				r.bug("ExpressionError", err.Error())
			}
			return Action{}
		}
		if a.Kind != None || before == st.HistorySeq || len(r.rev.sources) > 0 {
			return a
		}
	}
	if len(st.Visited)-visits >= maxSettleSteps {
		r.block(fmt.Sprintf("more than %d transitions without a step between them", maxSettleSteps))
	}
	// A long sequence of local steps yields a checkpoint and continues on
	// the next reconcile.
	return Action{}
}

func (r *runner) planState() (Action, error) {
	st := &r.run.Status
	s := r.rev.states[st.State]
	if r.awaitsQueue() {
		return r.implicitAdmit(), nil
	}
	a := activation(r.rev, r.run)
	if st.Leaving != nil {
		return r.leave(a)
	}
	for _, rules := range [][]*transition{r.rev.always, s.always} {
		fired, _, err := r.transitions(rules, a)
		if fired || err != nil {
			return Action{}, err
		}
	}
	for _, steps := range [][]*step{r.rev.ensure, s.ensure} {
		effect, err := r.background(steps, a)
		if err != nil || effect.Kind != None {
			return effect, err
		}
	}
	// A run step remains subscribed for new elements throughout its state.
	for _, step := range s.steps[:st.Step] {
		if step.def.Run != "" {
			action, err := r.stepAction(step, a, true)
			if action.Kind != None || err != nil {
				return action, err
			}
		}
	}
	if st.Step < len(s.steps) {
		return r.stepAction(s.steps[st.Step], a, false)
	}
	fired, unknown, err := r.transitions(s.transitions, a)
	if !fired && !unknown && err == nil {
		r.escalate(fmt.Sprintf("no transition of state %s holds", s.name))
	}
	return Action{}, err
}

func (r *runner) transitions(rules []*transition, values map[string]any) (bool, bool, error) {
	st := &r.run.Status
	unknown := false
	for _, rule := range rules {
		if !rule.applies(st.State) {
			continue
		}
		if rule.when != nil {
			holds, err := rule.when.Holds(values)
			if errors.Is(err, expr.ErrUnknown) {
				unknown = true
				continue
			}
			if err != nil {
				return false, false, err
			}
			if !holds {
				continue
			}
		}
		switch {
		case rule.cancel != "":
			r.beginExit("", "cancelled", rule.cancel)
		case rule.end != "":
			r.beginExit("", rule.end, "")
		default:
			r.move(rule.to)
		}
		return true, false, nil
	}
	return false, unknown, nil
}

func (r *runner) move(target string) {
	st := &r.run.Status
	if target == "previous" {
		target = st.Previous
		if !r.rev.HasState(target) {
			r.bug("ExpressionError", "to: previous has no previous state")
			return
		}
	}
	if st.Exhausted != "" {
		delete(st.Attempts, st.Exhausted)
		st.Exhausted = ""
	}
	dest := r.rev.states[target]
	if dest.limit > 0 && st.Attempts[target] >= dest.limit {
		reason := fmt.Sprintf("attempts of %s exhausted (%d/%d)", target, dest.limit, dest.limit)
		st.Exhausted = target
		if dest.exhausted == "" || dest.exhausted == AtDeadlineEscalate {
			r.escalate(reason)
			return
		}
		st.Escalation = &v1.ProcedureRunEscalation{From: st.State, Reason: reason}
		target = dest.exhausted
	}
	r.beginExit(target, "", "")
}

func (r *runner) beginExit(to, outcome, reason string) {
	st := &r.run.Status
	st.CancelReason = reason
	// A frozen start may have begun a task whose handle the run has yet to
	// learn: replay it before leaving, so the task can be cancelled.
	if len(st.Tasks) > 0 || st.PendingCall != nil || reason != "" && (len(r.rev.onCancel) > 0 || len(st.Children) > 0) {
		st.Leaving = &v1.ProcedureExit{To: to, Outcome: outcome}
		r.record(v1.ProcedureRunHistoryEntry{Kind: "leaving", State: st.State, Outcome: outcome})
		return
	}
	if to != "" {
		r.enter(to)
	} else {
		r.end(outcome)
	}
}

func (r *runner) leave(values map[string]any) (Action, error) {
	st := &r.run.Status
	if a, ok := r.replayOnExit(values); ok {
		return a, nil
	}
	for _, id := range slices.Sorted(maps.Keys(st.Tasks)) {
		task := st.Tasks[id]
		if task.Cancel != "" {
			a := r.newAction(&step{name: "cancel:" + id, call: task.Cancel}, values, map[string]any{"handle": task.Handle}, "cancel:"+id)
			a.task = id
			return r.unlessRefused(a), nil
		}
		delete(st.Tasks, id)
	}
	if st.CancelReason != "" {
		if len(st.Children) > 0 {
			return Action{Kind: CancelChildren}, nil
		}
		a, err := r.background(r.rev.onCancel, values)
		if a.Kind != None || err != nil {
			return a, err
		}
	}
	exit := st.Leaving
	st.Leaving = nil
	if exit.To != "" {
		r.enter(exit.To)
	} else {
		r.end(exit.Outcome)
	}
	return Action{}, nil
}

// Cancel starts a durable cancellation, including child and tool cleanup.
func Cancel(rev *Revision, run Run, reason string, now time.Time) v1.ProcedureRunStatus {
	r := runner{rev: rev, run: copyRun(run), now: now}
	if !run.Status.Ended && run.Status.CancelReason == "" {
		meta.RemoveStatusCondition(&r.run.Status.Conditions, "Bug")
		r.beginExit("", "cancelled", reason)
	}
	return r.run.Status
}

func (r *runner) stepAction(s *step, values map[string]any, background bool) (Action, error) {
	st := &r.run.Status
	ordered := s.each != nil && !background && s.def.Run == ""
	items, offset, err := r.items(s, values, ordered)
	if err != nil {
		return Action{}, err
	}
	for i, item := range items {
		i += offset
		local := values
		if s.each != nil {
			local = maps.Clone(values)
			local[s.def.As] = item
		}
		if s.guard != nil {
			ok, err := s.guard.Holds(local)
			if err != nil {
				return Action{}, err
			}
			if !ok {
				if !background && st.Wait != nil && st.Wait.On == s.name {
					st.Wait = nil
				}
				if ordered {
					r.finishElement(s, nil)
					r.record(v1.ProcedureRunHistoryEntry{Kind: "skipped", State: st.State, Step: s.name})
					return Action{}, nil
				}
				continue
			}
		}
		if s.def.Admit != "" || s.def.Release != "" {
			return r.admission(s, local), nil
		}
		slot := s.name
		if s.each != nil {
			slot += "/" + elementKey(item)
			if ordered {
				slot += fmt.Sprintf("/%d", i)
			}
		}
		if s.isWait() {
			return r.wait(s, local)
		}
		if s.def.Decide != "" {
			return Action{}, r.decide(s, local)
		}
		if s.def.Ask != "" && st.Wait != nil && st.Wait.Ref != "" {
			a := Action{Kind: Observe, State: st.State, Step: s.name, Attempt: st.Attempts[st.State], Tool: "klaus.decision", Args: map[string]any{"decision": st.Wait.Ref}, Deadline: st.Wait.Deadline.Time, operation: s, values: local}
			if readRefused(st, a) {
				return Action{}, nil
			}
			return a, nil
		}
		args, err := s.args.Render(local)
		if err != nil {
			return Action{}, err
		}
		a := r.newAction(s, local, args.(map[string]any), slot)
		if s.def.Run != "" {
			subject, err := s.subject.Render(local)
			if err != nil {
				return Action{}, err
			}
			str, ok := subject.(string)
			if !ok || str == "" {
				return Action{}, fmt.Errorf("%s.subject must evaluate to a nonempty string", s.name)
			}
			a.Kind = Child
			a.Tool = s.def.Run
			a.ChildName = "prun-" + digest([]string{r.run.UID, st.State, fmt.Sprint(len(st.Visited)), s.def.Run, slot, str})[:40]
			a.Args = map[string]any{"subject": str, "input": a.Args}
			if slices.Contains(st.Children[s.id], a.ChildName) {
				continue
			}
			return a, nil
		}
		if s.def.Ask != "" && st.Wait != nil {
			a.Args["to"] = st.Wait.Party
		}
		if s.key != nil {
			raw, err := s.key.Render(local)
			if err != nil {
				return Action{}, err
			}
			k, ok := raw.(string)
			if !ok || k == "" {
				return Action{}, fmt.Errorf("%s.key must evaluate to a nonempty string", s.name)
			}
			a.Key = "procedure/" + digest([]any{r.run.Namespace, r.rev.ProcedureUID, s.name, k, a.Args})
		} else if s.def.Ask != "" && st.Wait != nil {
			a.Key += "/" + digest(st.Wait.Party)
		}
		if background && st.Effects[slot].Digest == a.digest {
			continue
		}
		a.element = i
		a.background = background
		a = r.unlessRefused(r.replay(a))
		r.freeze(a)
		if a.Kind == None && st.Leaving != nil {
			return Action{}, expr.ErrUnknown
		}
		if a.Kind == None && background {
			continue
		}
		return a, nil
	}
	if !background {
		// Ordinary forEach calls have already checkpointed each element. Empty
		// lists and false guards also advance without contacting a tool.
		if ordered {
			r.keepResult(s.id, []any{})
			st.Iteration = nil
		}
		st.Step++
		if s.def.Run != "" && decodeResults(st.Results)[s.id] == nil {
			r.keepResult(s.id, []any{})
		}
		r.record(v1.ProcedureRunHistoryEntry{Kind: "advanced", State: st.State, Step: s.name})
	}
	return Action{}, nil
}

func (r *runner) wait(s *step, values map[string]any) (Action, error) {
	st := &r.run.Status
	if st.Wait == nil {
		duration := s.deadline
		if s.deadlineExpr != nil {
			v, err := s.deadlineExpr.Render(values)
			if err != nil {
				return Action{}, err
			}
			text, _ := v.(string)
			if duration, err = expr.ParseDuration(text); err != nil {
				return Action{}, fmt.Errorf("%s.deadline: %w", s.name, err)
			}
		}
		st.Wait = &v1.ProcedureRunWait{On: s.name, Since: r.at(), Deadline: metav1.NewTime(r.at().Add(duration)), AtDeadline: s.atDeadline}
		if s.deadlineExpr != nil && s.atDeadline == atDeadlineReobserve {
			st.Wait.Period = duration.String()
		}
		if s.observe == "" && r.observedAny() {
			// The wait begins on the readings the run holds now.
			at := st.Wait.Since
			st.Wait.ObservedAt = &at
		}
	}
	if s.sample != nil && !st.Wait.Sampled {
		// Fix the deadline from earlier runs before the first poll.
		return Action{Kind: SampleDeadline, State: st.State, Step: s.name, Attempt: st.Attempts[st.State], operation: s}, nil
	}
	if s.observe != "" {
		args, err := s.args.Render(values)
		if err != nil {
			return Action{}, err
		}
		return Action{Kind: Observe, State: st.State, Step: s.name, Attempt: st.Attempts[st.State], Tool: s.observe, Args: args.(map[string]any), Deadline: st.Wait.Deadline.Time, operation: s, values: values}, nil
	}
	holds, err := r.waitHolds(s, values)
	if err != nil {
		return Action{}, err
	}
	if holds {
		r.waitPassed(s)
		r.finishElement(s, true)
		st.Wait = nil
		r.record(v1.ProcedureRunHistoryEntry{Kind: string(history.KindObserved), State: st.State, Step: s.name, Outcome: "met"})
	}
	return Action{}, nil
}

func (r *runner) background(steps []*step, values map[string]any) (Action, error) {
	for _, s := range steps {
		a, err := r.stepAction(s, values, true)
		if errors.Is(err, expr.ErrUnknown) && r.run.Status.Leaving == nil {
			continue
		}
		if err != nil || a.Kind != None {
			return a, err
		}
	}
	return Action{}, nil
}

func (r *runner) bug(reason, message string) {
	st := &r.run.Status
	if meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: "Bug", Status: metav1.ConditionTrue, Reason: reason, Message: message, LastTransitionTime: r.at()}) {
		r.record(v1.ProcedureRunHistoryEntry{Kind: "bug", State: st.State, Outcome: reason})
	}
}
