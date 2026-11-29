package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"

	"github.com/giantswarm/muster/v5/internal/durable/expr"
)

// AtDeadlineEscalate moves a run whose deadline passed to its escalate state.
const AtDeadlineEscalate = "escalate"

// Reserved variable names expressions read besides the step ids.
const (
	varSubject = "subject"
	varRun     = "run"
)

// Revision is one compiled revision of a Procedure: what a run pinned to it
// follows.
type Revision struct {
	Name         string
	ProcedureUID string
	Generation   int64
	Spec         musterv1alpha1.ProcedureSpec

	states  map[string]*state
	stepIDs []string
}

type state struct {
	name        string
	steps       []*step
	transitions []*transition
}

type step struct {
	index int
	// name is the id, or "#<n>" for a step without one; it names the step
	// in the history and in its call's key.
	name       string
	id         string
	call       string
	observe    string
	args       *expr.Template
	rawArgs    string
	until      *expr.Condition
	deadline   time.Duration
	atDeadline string
}

func (s *step) isWait() bool { return s.until != nil }

type transition struct {
	when *expr.Condition
	to   string
	end  string
}

// ErrRefused is wrapped by Compile's error for a definition that can't run.
var ErrRefused = errors.New("definition refused")

// Compile checks a Procedure's spec and compiles its expressions. Its error
// names where the problem sits, for example
// "states.WAITING.steps[0].waitUntil: …".
func Compile(name, uid string, generation int64, spec musterv1alpha1.ProcedureSpec) (*Revision, error) {
	r := &Revision{Name: name, ProcedureUID: uid, Generation: generation, Spec: spec, states: map[string]*state{}}
	refuse := func(where, format string, args ...any) error {
		return fmt.Errorf("%w: %s: %s", ErrRefused, where, fmt.Sprintf(format, args...))
	}
	if _, ok := spec.States[spec.Start]; !ok {
		return nil, refuse("start", "%q is not a state", spec.Start)
	}
	if spec.Escalate != "" {
		if _, ok := spec.States[spec.Escalate]; !ok {
			return nil, refuse("escalate", "%q is not a state", spec.Escalate)
		}
	}
	names := sortedStates(spec)
	seen := map[string]string{}
	for _, sn := range names {
		for i, st := range spec.States[sn].Steps {
			if st.ID == "" {
				continue
			}
			where := fmt.Sprintf("states.%s.steps[%d].id", sn, i)
			if st.ID == varSubject || st.ID == varRun {
				return nil, refuse(where, "%q is a reserved name", st.ID)
			}
			if other, dup := seen[st.ID]; dup {
				return nil, refuse(where, "%q is also the id of %s", st.ID, other)
			}
			seen[st.ID] = where
			r.stepIDs = append(r.stepIDs, st.ID)
		}
	}
	env, err := expr.NewEnv(append(expr.Vars{varSubject, varRun}, r.stepIDs...))
	if err != nil {
		return nil, refuse("states", "%v", err)
	}
	for _, sn := range names {
		s, err := compileState(env, spec, sn, refuse)
		if err != nil {
			return nil, err
		}
		r.states[sn] = s
	}
	for i, m := range spec.Migrate {
		for from, to := range m.States {
			if _, ok := spec.States[to]; !ok {
				return nil, refuse(fmt.Sprintf("migrate[%d].states.%s", i, from), "%q is not a state", to)
			}
		}
	}
	return r, nil
}

func compileState(env *expr.Env, spec musterv1alpha1.ProcedureSpec, sn string,
	refuse func(where, format string, args ...any) error,
) (*state, error) {
	def := spec.States[sn]
	s := &state{name: sn}
	for i, d := range def.Steps {
		where := fmt.Sprintf("states.%s.steps[%d]", sn, i)
		st := &step{index: i, id: d.ID, name: d.ID, call: d.Call, observe: d.Observe, atDeadline: d.AtDeadline}
		if st.name == "" {
			st.name = fmt.Sprintf("#%d", i+1)
		}
		if (d.Call == "") == (d.WaitUntil == "") {
			return nil, refuse(where, "a step is either a call or a waitUntil")
		}
		for field, ref := range map[string]string{"call": d.Call, "observe": d.Observe} {
			if problem := toolRefProblem(st.name, ref); ref != "" && problem != "" {
				return nil, refuse(where+"."+field, "%s", problem)
			}
		}
		var args any = map[string]any{}
		if d.Args != nil && len(d.Args.Raw) > 0 {
			if err := json.Unmarshal(d.Args.Raw, &args); err != nil {
				return nil, refuse(where+".args", "%v", err)
			}
			st.rawArgs = string(d.Args.Raw)
		}
		tmpl, err := env.Template(args)
		if err != nil {
			return nil, refuse(where+".args", "%v", err)
		}
		st.args = tmpl
		if d.WaitUntil != "" {
			if err := compileWait(env, spec, d, st, where, refuse); err != nil {
				return nil, err
			}
		}
		s.steps = append(s.steps, st)
	}
	for i, d := range def.Transitions {
		where := fmt.Sprintf("states.%s.transitions[%d]", sn, i)
		if (d.To == "") == (d.End == "") {
			return nil, refuse(where, "a transition has either to or end")
		}
		if _, ok := spec.States[d.To]; d.To != "" && !ok {
			return nil, refuse(where+".to", "%q is not a state", d.To)
		}
		t := &transition{to: d.To, end: d.End}
		if d.When != "" {
			c, err := env.Condition(d.When)
			if err != nil {
				return nil, refuse(where+".when", "%v", err)
			}
			t.when = c
		}
		s.transitions = append(s.transitions, t)
	}
	return s, nil
}

func compileWait(env *expr.Env, spec musterv1alpha1.ProcedureSpec, d musterv1alpha1.ProcedureStep, st *step, where string,
	refuse func(where, format string, args ...any) error,
) error {
	if d.ID == "" || d.Observe == "" || d.Deadline == "" || d.AtDeadline == "" {
		return refuse(where, "a waitUntil step needs an id, observe, deadline and atDeadline")
	}
	c, err := env.Condition(d.WaitUntil)
	if err != nil {
		return refuse(where+".waitUntil", "%v", err)
	}
	st.until = c
	if st.deadline, err = expr.ParseDuration(d.Deadline); err != nil {
		return refuse(where+".deadline", "%v", err)
	}
	switch _, isState := spec.States[d.AtDeadline]; {
	case d.AtDeadline == AtDeadlineEscalate && spec.Escalate == "":
		return refuse(where+".atDeadline", "escalate needs the procedure's escalate state")
	case d.AtDeadline != AtDeadlineEscalate && !isState:
		return refuse(where+".atDeadline", "%q is neither escalate nor a state", d.AtDeadline)
	}
	return nil
}

// toolRefProblem says what keeps ref, a tool of the step, from naming
// <MCPServer>.<tool>; "" when nothing does. A run calls the servers of its
// own namespace, so a server named with a namespace could never resolve.
func toolRefProblem(step, ref string) string {
	server, tool, ok := strings.Cut(ref, ".")
	switch {
	case !ok || server == "" || tool == "":
		return fmt.Sprintf("%q is not <MCPServer>.<tool>", ref)
	case strings.Contains(server, "/"):
		return fmt.Sprintf("step %s names the server %q with a namespace; a run calls the servers of its own namespace, named without one",
			step, server)
	}
	return ""
}

func sortedStates(spec musterv1alpha1.ProcedureSpec) []string {
	names := make([]string, 0, len(spec.States))
	for n := range spec.States {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// HasState reports whether the revision has the state.
func (r *Revision) HasState(name string) bool {
	_, ok := r.states[name]
	return ok
}

// Migration returns the mapping this revision gives runs of generation from,
// and whether it has one.
func (r *Revision) Migration(from int64) (map[string]string, bool) {
	for _, m := range r.Spec.Migrate {
		if m.FromGeneration == from {
			return m.States, true
		}
	}
	return nil, false
}
