package engine

import (
	"maps"
	"slices"

	"github.com/giantswarm/muster/v5/internal/durable/expr"
)

// sourceNames follows checked CEL reads through let bindings and through the
// evaluated arguments of each observation. Macros' local variables have
// already been excluded by the expression compiler.
func (r *Revision) expandedReads(names []string) map[string]bool {
	seen := map[string]bool{}
	var visit func(string)
	visit = func(name string) {
		if seen[name] {
			return
		}
		seen[name] = true
		var binding *expr.Template
		if src := r.sources[name]; src != nil {
			binding = src.args
		} else {
			binding = r.let[name]
		}
		if binding != nil {
			for _, dep := range binding.Reads() {
				visit(dep)
			}
		}
	}
	for _, name := range names {
		visit(name)
	}
	return seen
}

func (r *Revision) sourceNames(names []string) []string {
	deps := r.expandedReads(names)
	maps.DeleteFunc(deps, func(name string, _ bool) bool { return r.sources[name] == nil })
	return slices.Sorted(maps.Keys(deps))
}

func stepReads(steps []*step) []string {
	var names []string
	for _, s := range steps {
		conditions := slices.Collect(maps.Values(s.conditions))
		conditions = append(conditions, s.guard, s.until)
		templates := []*expr.Template{s.each, s.key, s.inputs, s.rule, s.shadow, s.subject, s.dryRun, s.class, s.fields, s.args, s.party, s.fallback, s.deadlineExpr}
		for _, rule := range s.classes {
			conditions = append(conditions, rule.when)
			templates = append(templates, rule.reason)
		}
		for _, c := range conditions {
			if c != nil {
				names = append(names, c.Reads()...)
			}
		}
		for _, t := range templates {
			if t != nil {
				names = append(names, t.Reads()...)
			}
		}
	}
	return names
}

func (r *Revision) stateSources(s *state) []string {
	names := stepReads(slices.Concat(r.ensure, s.ensure, s.steps))
	for _, t := range slices.Concat(r.always, s.always, s.transitions) {
		if t.when != nil && t.applies(s.name) {
			names = append(names, t.when.Reads()...)
		}
	}
	return r.sourceNames(names)
}

func (t *transition) applies(state string) bool {
	return (len(t.in) == 0 || slices.Contains(t.in, state)) && !slices.Contains(t.notIn, state)
}

// WaitDependencies maps each condition to its sources, including indirect
// reads through bindings. Task results are identified by their step ID.
func WaitDependencies(rev *Revision, run Run) (map[string][]string, []string) {
	st := run.Status
	state := rev.states[st.State]
	if st.Wait == nil || state == nil || st.Step < 0 || st.Step >= len(state.steps) {
		return nil, nil
	}
	s := state.steps[st.Step]
	out := map[string][]string{}
	add := func(name string, names []string) {
		expanded := rev.expandedReads(names)
		var deps []string
		for dep := range expanded {
			if rev.sources[dep] != nil {
				deps = append(deps, dep)
			}
		}
		for slot, task := range st.Tasks {
			if expanded[task.ResultID] {
				deps = append(deps, slot)
			}
		}
		slices.Sort(deps)
		out[name] = deps
	}
	if s.until != nil {
		add(s.name, s.until.Reads())
	}
	for name, c := range s.conditions {
		add(name, c.Reads())
	}
	var other []string
	for _, t := range []*expr.Template{s.args, s.fallback} {
		if t != nil {
			other = append(other, t.Reads()...)
		}
	}
	return out, rev.sourceNames(other)
}

// ReadsInline reports whether a named condition uses this step's own
// observation, directly or through a let binding.
func (a Action) ReadsInline(rev *Revision, condition string) bool {
	s := a.operation
	if s == nil || s.id == "" || s.observe == "" {
		return false
	}
	c := s.conditions[condition]
	return c != nil && rev.expandedReads(c.Reads())[s.id]
}
