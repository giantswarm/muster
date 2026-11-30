package engine

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/giantswarm/muster/v5/internal/durable/expr"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// AtDeadlineEscalate moves a run whose deadline passed to its escalate state.
const AtDeadlineEscalate = "escalate"

// Reserved variable names expressions read besides the step ids.
const (
	varSubject = "subject"
	varSignals = "signals"
	varRun     = "run"
)

// Revision is one compiled revision of a Procedure: what a run pinned to it
// follows.
type Revision struct {
	Name         string
	ProcedureUID string
	Generation   int64
	Spec         musterv1alpha1.ProcedureSpec

	states         map[string]*state
	stepIDs        []string
	stepByID       map[string]*step
	let            map[string]*expr.Template
	letOrder       []string
	cleanupSources []string
	sources        map[string]*step
	always         []*transition
	ensure         []*step
	onCancel       []*step
}

type state struct {
	sources     []string
	limit       int
	exhausted   string
	always      []*transition
	ensure      []*step
	name        string
	steps       []*step
	transitions []*transition
}

type step struct {
	def                                              musterv1alpha1.ProcedureStep
	guard                                            *expr.Condition
	each, key, inputs, rule, shadow, subject, dryRun *expr.Template
	// class and fields render an admit step's request.
	class, fields *expr.Template
	classes       []classRule
	timeout       time.Duration
	background    bool
	// slotPrefix keeps a stable Effects key prefix for ensure/onCancel steps
	// while name carries the step's id in history rows.
	slotPrefix string
	// name is the id, or "#<n>" for a step without one; it names the step
	// in the history and in its call's key.
	name    string
	id      string
	call    string
	observe string
	args    *expr.Template
	wait
}

func (s *step) slotBase() string {
	if s.slotPrefix != "" {
		return s.slotPrefix
	}
	return s.name
}

// wait is what a waitUntil step, or an ask, waits for and does at its
// deadline.
type wait struct {
	until *expr.Condition
	// conditions are a waitUntil's named conditions, which must all hold.
	conditions   map[string]*expr.Condition
	party        *expr.Template
	deadlineExpr *expr.Template
	deadline     time.Duration
	// sample estimates the deadline from earlier runs; deadline is its floor.
	sample     *WaitSample
	atDeadline string
	// outcome is the end of atDeadline {end: …}; fallback the value of
	// atDeadline {default: …}.
	outcome  string
	fallback *expr.Template
	// silence bounds the age of a followed task's heartbeat.
	silence time.Duration
}

func (s *step) isWait() bool { return s.until != nil || s.conditions != nil }

type transition struct {
	in, notIn []string
	cancel    string
	when      *expr.Condition
	to        string
	end       string
}

// ErrRefused is wrapped by Compile's error for a definition that can't run.
var ErrRefused = errors.New("definition refused")

// Compile checks a Procedure's spec and compiles its expressions. Its error
// names where the problem sits, for example
// "states.WAITING.steps.0.waitUntil: …".
func Compile(name, uid string, generation int64, spec musterv1alpha1.ProcedureSpec) (*Revision, error) {
	r := &Revision{Name: name, ProcedureUID: uid, Generation: generation, Spec: spec, states: map[string]*state{}, stepByID: map[string]*step{}}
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
	lets, err := objectValue(spec.Let)
	if err != nil {
		return nil, refuse("let", "%v", err)
	}
	vars := append(expr.Vars{varSubject, varRun, varSignals, "input"}, r.stepIDs...)
	vars = append(vars, slices.Sorted(maps.Keys(lets))...)
	vars = append(vars, slices.Sorted(maps.Keys(spec.Observe))...)
	env, err := expr.NewEnv(vars)
	if err != nil {
		return nil, refuse("states", "%v", err)
	}
	if err := r.compileBindings(env, lets); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRefused, err)
	}
	r.cleanupSources = r.sourceNames(stepReads(r.onCancel))
	for _, sn := range names {
		s, err := compileState(env, spec, sn)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrRefused, err)
		}
		s.sources = r.stateSources(s)
		r.states[sn] = s
		for _, stp := range s.steps {
			if stp.id != "" {
				r.stepByID[stp.id] = stp
			}
		}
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

// toolRefProblem says what keeps ref, a tool of who (for example
// "step m"), from naming <MCPServer>.<tool>; "" when nothing does. A run
// calls the servers of its own namespace, so a server named with a
// namespace could never resolve.
func toolRefProblem(who, ref string) string {
	server, tool, ok := strings.Cut(ref, ".")
	switch {
	case !ok || server == "" || tool == "":
		return fmt.Sprintf("%q is not <MCPServer>.<tool>", ref)
	case strings.Contains(server, "/"):
		return fmt.Sprintf("%s names the server %q with a namespace; a run calls the servers of its own namespace, named without one",
			who, server)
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
