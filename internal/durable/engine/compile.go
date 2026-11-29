package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	"github.com/giantswarm/muster/v5/internal/durable/call"
	"github.com/giantswarm/muster/v5/internal/durable/expr"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

type classRule struct {
	class  call.Class
	when   *expr.Condition
	reason *expr.Template
}

func objectValue(raw *ext.JSON) (map[string]any, error) {
	m := map[string]any{}
	if raw != nil {
		if err := json.Unmarshal(raw.Raw, &m); err != nil {
			return nil, err
		}
		if m == nil {
			return nil, errors.New("expected an object")
		}
	}
	return m, nil
}

func compileTemplate(env *expr.Env, raw *ext.JSON, path string) (*expr.Template, error) {
	m, err := objectValue(raw)
	if err == nil {
		var t *expr.Template
		t, err = env.Template(m)
		if err == nil {
			return t, nil
		}
	}
	var nested *expr.PathError
	if errors.As(err, &nested) && nested.Path != "" {
		path += "." + nested.Path
	}
	return nil, fmt.Errorf("%s: %w", path, err)
}

func (r *Revision) compileBindings(env *expr.Env, lets map[string]any) error {
	r.let = map[string]*expr.Template{}
	for _, k := range slices.Sorted(maps.Keys(lets)) {
		t, err := env.Template(lets[k])
		if err != nil {
			return fmt.Errorf("let.%s: %w", k, err)
		}
		r.let[k] = t
	}
	var err error
	r.letOrder, err = dependencyOrder(r.let)
	if err != nil {
		return err
	}
	r.sources = map[string]*step{}
	for _, k := range slices.Sorted(maps.Keys(r.Spec.Observe)) {
		d := r.Spec.Observe[k]
		if problem := toolRefProblem("observation "+k, d.Tool); problem != "" {
			return fmt.Errorf("observe.%s.tool: %s", k, problem)
		}
		args, err := compileTemplate(env, d.Args, "observe."+k+".args")
		if err != nil {
			return err
		}
		r.sources[k] = &step{id: k, name: k, observe: d.Tool, args: args}
	}
	if r.always, err = compileTransitions(env, r.Spec, r.Spec.Always, "always"); err != nil {
		return err
	}
	if r.ensure, err = compileSteps(env, r.Spec, r.Spec.Ensure, "ensure", true); err != nil {
		return err
	}
	r.onCancel, err = compileSteps(env, r.Spec, r.Spec.OnCancel, "onCancel", true)
	return err
}

func dependencyOrder(bindings map[string]*expr.Template) ([]string, error) {
	var order []string
	seen := map[string]bool{}
	var visit func(string) error
	visit = func(name string) error {
		if done, found := seen[name]; found {
			if !done {
				return fmt.Errorf("let.%s: circular binding", name)
			}
			return nil
		}
		seen[name] = false
		for _, dep := range bindings[name].Reads() {
			if bindings[dep] != nil {
				if err := visit(dep); err != nil {
					return err
				}
			}
		}
		seen[name] = true
		order = append(order, name)
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(bindings)) {
		if err := visit(name); err != nil {
			return nil, err
		}
	}
	return order, nil
}

func compileState(env *expr.Env, spec v1.ProcedureSpec, name string) (*state, error) {
	d := spec.States[name]
	s := &state{name: name}
	p := "states." + name
	var err error
	if d.Attempts != nil {
		var budget struct {
			Max         int    `json:"max"`
			OnExhausted string `json:"onExhausted"`
		}
		if err = json.Unmarshal(d.Attempts.Raw, &budget.Max); err != nil {
			decoder := json.NewDecoder(bytes.NewReader(d.Attempts.Raw))
			decoder.DisallowUnknownFields()
			if err = decoder.Decode(&budget); err != nil {
				return nil, fmt.Errorf("%s.attempts: %w", p, err)
			}
		}
		if budget.Max < 1 {
			return nil, fmt.Errorf("%s.attempts: max must be positive", p)
		}
		s.limit, s.exhausted = budget.Max, budget.OnExhausted
		if s.exhausted != "" && s.exhausted != AtDeadlineEscalate {
			if _, ok := spec.States[s.exhausted]; !ok {
				return nil, fmt.Errorf("%s.attempts.onExhausted: unknown state %s", p, s.exhausted)
			}
		}
	}
	if s.steps, err = compileSteps(env, spec, d.Steps, p+".steps", false); err != nil {
		return nil, err
	}
	if s.ensure, err = compileSteps(env, spec, d.Ensure, p+".ensure", true); err != nil {
		return nil, err
	}
	if s.always, err = compileTransitions(env, spec, d.Always, p+".always"); err != nil {
		return nil, err
	}
	s.transitions, err = compileTransitions(env, spec, d.Transitions, p+".transitions")
	return s, err
}

func compileTransitions(env *expr.Env, spec v1.ProcedureSpec, defs []v1.ProcedureTransition, path string) ([]*transition, error) {
	var result []*transition
	for i, d := range defs {
		p := fmt.Sprintf("%s.%d", path, i)
		if numSet(d.To, d.End, d.Cancel) != 1 {
			return nil, fmt.Errorf("%s: expected one of to, end or cancel", p)
		}
		if _, ok := spec.States[d.To]; d.To != "" && d.To != "previous" && !ok {
			return nil, fmt.Errorf("%s.to: %q is not a state", p, d.To)
		}
		for _, name := range slices.Concat(d.In, d.NotIn) {
			if _, ok := spec.States[name]; !ok {
				return nil, fmt.Errorf("%s: unknown state %q", p, name)
			}
		}
		t := &transition{to: d.To, end: d.End, cancel: d.Cancel, in: d.In, notIn: d.NotIn}
		if d.When != "" {
			c, err := env.Condition(d.When)
			if err != nil {
				return nil, fmt.Errorf("%s.when: %w", p, err)
			}
			t.when = c
		}
		result = append(result, t)
	}
	return result, nil
}

func numSet(fields ...string) int {
	n := 0
	for _, v := range fields {
		if v != "" {
			n++
		}
	}
	return n
}

func compileSteps(env *expr.Env, spec v1.ProcedureSpec, defs []v1.ProcedureStep, path string, callsOnly bool) ([]*step, error) {
	var result []*step
	for i, d := range defs {
		p := fmt.Sprintf("%s.%d", path, i)
		if callsOnly && d.Call == "" {
			return nil, fmt.Errorf("%s: expected a call", p)
		}
		s, err := compileStep(env, spec, d, p, i)
		if err != nil {
			return nil, err
		}
		if callsOnly {
			s.name = p
			s.background = true
		}
		result = append(result, s)
	}
	return result, nil
}

func compileStep(env *expr.Env, spec v1.ProcedureSpec, d v1.ProcedureStep, p string, index int) (*step, error) {
	if numSet(d.Call, d.WaitUntil, d.Decide, d.Ask, d.Run, d.Start) != 1 {
		return nil, fmt.Errorf("%s: a step requires exactly one operation", p)
	}
	s := &step{def: d, id: d.ID, name: d.ID, call: d.Call, observe: d.Observe, atDeadline: d.AtDeadline}
	if s.name == "" {
		s.name = fmt.Sprintf("#%d", index+1)
	}
	for _, ref := range []string{d.Call, d.Observe, d.Start, d.Follow, d.Cancel} {
		if problem := toolRefProblem("step "+s.name, ref); ref != "" && problem != "" {
			return nil, fmt.Errorf("%s: %s", p, problem)
		}
	}
	var err error
	if d.ForEach != "" {
		if d.As == "" {
			return nil, fmt.Errorf("%s.as: forEach needs an element name", p)
		}
		if s.each, err = env.Value(d.ForEach); err != nil {
			return nil, fmt.Errorf("%s.forEach: %w", p, err)
		}
		if env, err = env.With(d.As); err != nil {
			return nil, fmt.Errorf("%s.as: %w", p, err)
		}
	} else if d.As != "" {
		return nil, fmt.Errorf("%s.as: as requires forEach", p)
	}
	if d.If != "" {
		if s.guard, err = env.Condition(d.If); err != nil {
			return nil, fmt.Errorf("%s.if: %w", p, err)
		}
	}
	if d.Key != "" {
		if s.key, err = env.Template(d.Key); err != nil {
			return nil, fmt.Errorf("%s.key: %w", p, err)
		}
	}
	if s.args, err = compileTemplate(env, d.Args, p+".args"); err != nil {
		return nil, err
	}
	if d.Timeout != "" {
		if s.timeout, err = expr.ParseDuration(d.Timeout); err != nil {
			return nil, fmt.Errorf("%s.timeout: %w", p, err)
		}
	}
	if d.Start != "" {
		if d.ID == "" || d.Follow == "" {
			return nil, fmt.Errorf("%s: start requires id and follow", p)
		}
		s.call = d.Start
	}
	if d.Run != "" {
		if d.ID == "" || d.Subject == "" {
			return nil, fmt.Errorf("%s: run requires id and subject", p)
		}
		s.subject, err = env.Template(d.Subject)
		if err != nil {
			return nil, fmt.Errorf("%s.subject: %w", p, err)
		}
	}
	if err := compileControls(env, spec, s, p); err != nil {
		return nil, err
	}
	if len(d.Classify) > 0 {
		scope, err := env.With("result", "error")
		if err != nil {
			return nil, err
		}
		for _, k := range slices.Sorted(maps.Keys(d.Classify)) {
			class := call.Class(k)
			if class != call.Bug && class != call.Refusal && class != call.Transient {
				return nil, fmt.Errorf("%s.classify: unknown class %q", p, k)
			}
			rule := d.Classify[k]
			c, err := scope.Condition(rule.When)
			if err != nil {
				return nil, fmt.Errorf("%s.classify.%s.when: %w", p, k, err)
			}
			entry := classRule{class: class, when: c}
			if rule.Reason != "" {
				entry.reason, err = scope.Value(rule.Reason)
				if err != nil {
					return nil, fmt.Errorf("%s.classify.%s.reason: %w", p, k, err)
				}
			}
			s.classes = append(s.classes, entry)
		}
	}
	return s, nil
}

func compileControls(env *expr.Env, spec v1.ProcedureSpec, s *step, p string) error {
	d := s.def
	var err error
	switch {
	case d.WaitUntil != "":
		if d.ID == "" || d.Deadline == "" || d.AtDeadline == "" {
			return fmt.Errorf("%s: waitUntil needs an id, deadline and atDeadline", p)
		}
		s.until, err = env.Condition(d.WaitUntil)
		if err != nil {
			return fmt.Errorf("%s.waitUntil: %w", p, err)
		}
		if d.AtDeadline == AtDeadlineEscalate && spec.Escalate == "" {
			return fmt.Errorf("%s.atDeadline: escalate needs the procedure's escalate state", p)
		}
		if _, ok := spec.States[d.AtDeadline]; !ok && d.AtDeadline != AtDeadlineEscalate && d.AtDeadline != "pass" {
			return fmt.Errorf("%s.atDeadline: %q is neither escalate nor a state", p, d.AtDeadline)
		}
	case d.Ask != "":
		if d.ID == "" || d.Question == "" || len(d.Options) == 0 || d.Deadline == "" {
			return fmt.Errorf("%s: ask requires id, question, options and deadline", p)
		}
		if d.AtDeadline != "default" && d.AtDeadline != AtDeadlineEscalate {
			return fmt.Errorf("%s.atDeadline: expected default or escalate", p)
		}
		if d.AtDeadline == AtDeadlineEscalate && d.Default != "" {
			return fmt.Errorf("%s.default: a default requires atDeadline: default", p)
		}
		if d.AtDeadline == "default" && !slices.Contains(d.Options, d.Default) {
			return fmt.Errorf("%s.default: expected one of the options", p)
		}
		args := map[string]any{"to": d.Ask, "question": d.Question, "options": toAnySlice(d.Options), "deadline": d.Deadline}
		if d.Default != "" {
			args["default"] = d.Default
		}
		s.call = "klaus.create_decision"
		s.args, err = env.Template(args)
		if err != nil {
			return fmt.Errorf("%s.ask: %w", p, err)
		}
	case d.Decide != "":
		if d.Mode != "rule" || d.ID == "" || len(d.Options) == 0 {
			return fmt.Errorf("%s: decide requires an id, options and rule mode", p)
		}
		s.inputs, err = compileTemplate(env, d.Inputs, p+".inputs")
		if err != nil {
			return err
		}
		scope, err := env.With("inputs")
		if err != nil {
			return err
		}
		s.rule, err = scope.Value(d.Rule)
		if err != nil {
			return fmt.Errorf("%s.rule: %w", p, err)
		}
	}
	if d.Deadline != "" {
		s.deadline, err = expr.ParseDuration(d.Deadline)
		if err != nil {
			return fmt.Errorf("%s.deadline: %w", p, err)
		}
	}
	return nil
}

// DefinitionReason is the condition reason for a refused revision.
func DefinitionReason(err error) string {
	switch {
	case strings.Contains(err.Error(), "undeclared reference"):
		return "UndeclaredReference"
	case strings.Contains(err.Error(), "no matching overload"), strings.Contains(err.Error(), "not bool"):
		return "TypeError"
	default:
		return "Invalid"
	}
}
