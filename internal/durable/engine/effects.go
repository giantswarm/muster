package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/muster/v5/internal/durable/call"
	"github.com/giantswarm/muster/v5/internal/durable/history"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func digest(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func elementKey(v any) string {
	if m, ok := v.(map[string]any); ok && m["id"] != nil {
		return digest(m["id"])
	}
	return digest(v)
}

func (s *step) elements(values map[string]any) ([]any, error) {
	if s.each == nil {
		return []any{nil}, nil
	}
	v, err := s.each.Render(values)
	if err != nil {
		return nil, err
	}
	items, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("%s.forEach must evaluate to a list", s.name)
	}
	return items, nil
}

func (r *runner) newAction(s *step, values, args map[string]any, slot string) Action {
	st := &r.run.Status
	attempt := st.Attempts[st.State]
	key := call.Key(r.run.UID, st.State, attempt, slot)
	visits := 0
	for _, visited := range st.Visited {
		if visited == st.State {
			visits++
		}
	}
	if visits != attempt {
		key += fmt.Sprintf("/visit-%d", visits)
	}
	hash := digest(args)
	version := st.Effects[slot].Version + 1
	if len(r.rev.sources) > 0 || s.each != nil || version > 1 || s.background {
		key += fmt.Sprintf("/%d/%s", version, hash)
	}
	return Action{Kind: Call, State: st.State, Attempt: attempt, Step: s.name, Tool: s.call, Args: args, Key: key, Timeout: s.timeout, operation: s, values: values, slot: slot, digest: hash, version: version}
}

func (r *runner) unlessRefused(a Action) Action {
	for _, refusal := range r.run.Status.Refusals {
		if refusal.Slot == a.slot && refusal.Digest == a.digest {
			return Action{}
		}
	}
	return a
}

func (r *runner) refuse(a Action, reason string) {
	st := &r.run.Status
	st.Refusals = slices.DeleteFunc(st.Refusals, func(f v1.ProcedureRefusal) bool { return f.Slot == a.slot })
	st.Refusals = append(st.Refusals, v1.ProcedureRefusal{Step: a.Step, Slot: a.slot, Digest: a.digest, Reason: reason, Since: r.at()})
	if st.Effects == nil {
		st.Effects = map[string]v1.ProcedureEffect{}
	}
	// Clear the previous successful digest. A refused ensure still needs to
	// run on its next changed value, even when it returns to an earlier one.
	st.Effects[a.slot] = v1.ProcedureEffect{Version: a.version}
}

func (r *runner) succeeded(a Action, answer map[string]any) {
	st := &r.run.Status
	s := a.operation
	st.Refusals = slices.DeleteFunc(st.Refusals, func(f v1.ProcedureRefusal) bool { return f.Slot == a.slot })
	switch {
	case a.task != "":
		delete(st.Tasks, a.task)
		return
	case a.background:
		if st.Effects == nil {
			st.Effects = map[string]v1.ProcedureEffect{}
		}
		st.Effects[a.slot] = v1.ProcedureEffect{Digest: a.digest, Version: a.version}
		return
	case s.def.Ask != "":
		ref, _ := answer["decision"].(string)
		if ref == "" {
			r.bug("CallBug", "ask returned no decision reference")
			return
		}
		party, _ := a.Args["to"].(string)
		st.Wait = &v1.ProcedureRunWait{On: s.name, Ref: ref, Party: party, Since: r.at(), Deadline: metav1.NewTime(r.at().Add(s.deadline)), AtDeadline: s.atDeadline}
		return
	case s.def.Start != "":
		handle, _ := answer["handle"].(string)
		if handle == "" {
			r.bug("CallBug", "start returned no handle")
			return
		}
		if st.Tasks == nil {
			st.Tasks = map[string]v1.ProcedureTask{}
		}
		task := v1.ProcedureTask{ResultID: s.id, Handle: handle, Follow: s.def.Follow, Cancel: s.def.Cancel}
		if st.Iteration != nil {
			task.Element = new(a.element)
		}
		st.Tasks[a.slot] = task
	}
	r.finishElement(s, answer)
}

// Classify applies the definition's checked rules to one transport outcome.
func (a Action) Classify(class call.Class, answer map[string]any, message string) (call.Class, string) {
	if a.operation == nil || len(a.operation.classes) == 0 {
		return class, message
	}
	vals := maps.Clone(a.values)
	vals["result"] = answer
	vals["error"] = map[string]any{"class": string(class), "message": message}
	for _, rule := range a.operation.classes {
		// A transport failure has no result for result-only rules to classify.
		if answer == nil && slices.Contains(rule.when.Reads(), "result") && !slices.Contains(rule.when.Reads(), "error") {
			continue
		}
		ok, err := rule.when.Holds(vals)
		if err != nil {
			return call.Bug, err.Error()
		}
		if !ok {
			continue
		}
		if rule.reason != nil {
			v, err := rule.reason.Render(vals)
			if err != nil {
				return call.Bug, err.Error()
			}
			message = fmt.Sprint(v)
		}
		return rule.class, message
	}
	return class, message
}

func (r *runner) decide(s *step, values map[string]any) error {
	inputs, err := s.inputs.Render(values)
	if err != nil {
		return err
	}
	scope := maps.Clone(values)
	scope["inputs"] = inputs
	answer, err := s.rule.Render(scope)
	if err != nil {
		return err
	}
	if !validAnswer(s.def, answer) {
		return fmt.Errorf("%s.rule returned %v, not a %s answer among its options", s.name, answer, s.def.Type)
	}
	data := map[string]any{
		"point": s.def.Decide, "type": s.def.Type, "mode": s.def.Mode, "options": toAnySlice(s.def.Options), "rule": s.def.Rule,
		"inputs": inputs, "seen": seen(s.rule, values), "revision": r.rev.Generation,
	}
	if s.shadow != nil {
		// The shadow answer is evidence beside the rule's, never the answer.
		shadow := map[string]any{"expression": s.def.Shadow, "seen": seen(s.shadow, values)}
		if other, err := s.shadow.Render(scope); err != nil {
			shadow["error"] = err.Error()
		} else {
			shadow["answer"] = other
		}
		data["shadow"] = shadow
	}
	record := encodeJSON(data)
	if record == nil || len(record.Raw) > history.MaxArgumentsBytes {
		return fmt.Errorf("%s: the decision's record (its inputs and the values its rule and shadow read) exceeds the history record limit of %d bytes or cannot be stored", s.name, history.MaxArgumentsBytes)
	}
	r.record(v1.ProcedureRunHistoryEntry{Kind: string(history.KindDecided), State: r.run.Status.State, Step: s.name, Outcome: fmt.Sprint(answer), Arguments: record})
	r.finishElement(s, map[string]any{"answer": answer})
	return nil
}

// seen is the values of the names, other than inputs, an expression reads.
func seen(t interface{ Reads() []string }, values map[string]any) map[string]any {
	out := map[string]any{}
	for _, name := range t.Reads() {
		if name != "inputs" {
			out[name] = values[name]
		}
	}
	return out
}

// validAnswer says whether a rule's answer fits the decision's type.
func validAnswer(d v1.ProcedureStep, answer any) bool {
	switch d.Type {
	case decisionYesNo:
		_, ok := answer.(bool)
		return ok
	case decisionScore:
		switch answer.(type) {
		case int64, uint64, float64:
			return true
		}
		return false
	default:
		choice, ok := answer.(string)
		return ok && slices.Contains(d.Options, choice)
	}
}

func (r *runner) answer(s *step, reading map[string]any) {
	st := &r.run.Status
	w := st.Wait
	outcome := "answered"
	result := map[string]any{"answer": reading["answer"], "by": reading["by"], "defaulted": false}
	if reading["state"] != "answered" {
		if r.now.Before(w.Deadline.Time) {
			return
		}
		if !s.hasDefault() {
			if s.def.EscalateTo != "" && w.Party != s.def.EscalateTo {
				w.Party = s.def.EscalateTo
				w.Ref = ""
				r.record(v1.ProcedureRunHistoryEntry{Kind: "readdressed", State: st.State, Step: s.name, Outcome: w.Party})
			}
			return
		}
		choice, err := r.askDefault(s, activation(r.rev, r.run))
		if err != nil {
			r.bug("ExpressionError", err.Error())
			return
		}
		outcome = "default"
		result = map[string]any{"answer": choice, "defaulted": true}
	}
	choice, ok := result["answer"].(string)
	if !ok || !slices.Contains(s.def.Options, choice) {
		r.bug("CallBug", "decision returned an answer outside its options")
		return
	}
	r.record(v1.ProcedureRunHistoryEntry{Kind: string(history.KindAnswered), State: st.State, Step: s.name, Outcome: outcome, Arguments: encodeJSON(result)})
	if outcome == "default" {
		// A default takes effect at the deadline; the re-read that found the
		// decision still open, perhaps later after a restart, is its evidence.
		row := &st.PendingHistory[len(st.PendingHistory)-1]
		evidence := maps.Clone(result)
		evidence["observedAt"] = r.now.UTC().Format(time.RFC3339)
		row.At, row.Arguments = w.Deadline, encodeJSON(evidence)
	}
	st.Wait = nil
	r.finishElement(s, result)
}

// ExpressionBug parks the run on a source argument error.
func ExpressionBug(rev *Revision, run Run, err error, now time.Time) v1.ProcedureRunStatus {
	r := runner{rev: rev, run: copyRun(run), now: now}
	r.bug("ExpressionError", err.Error())
	return r.run.Status
}
