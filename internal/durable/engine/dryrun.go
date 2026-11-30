package engine

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	"github.com/giantswarm/muster/v5/internal/durable/expr"
	"github.com/giantswarm/muster/v5/internal/durable/history"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// Why a dry run stopped before reaching an end transition.
const (
	DryRunWhyUnknownResult     = "unknown-result"
	DryRunWhyStartWouldFollow  = "start-would-follow"
	DryRunWhyAskWithoutDefault = "ask-without-default"
)

// Outcomes recorded on held history entries explaining why the call was not
// executed during a dry run.
const (
	HeldNotReadOnly    = "not-read-only"
	HeldHintNotTrusted = "hint-not-trusted"
	HeldNotListed      = "not-listed"
)

// HeldCall describes why a dry run held a tool call and what the catalogue
// declared about the tool.
type HeldCall struct {
	Server      string
	Listed      bool
	Destructive bool
	Idempotent  bool
	Reason      string
	// Principal is the subject a live run would have made the call as:
	// "client:<id>" in a namespace with an organization principal, "" for
	// muster itself.
	Principal string
}

// IsAsk reports whether action is the decision creation call of an ask step.
func (a Action) IsAsk() bool {
	return a.operation != nil && a.operation.def.Ask != ""
}

// IsStart reports whether action is the task start call of a start step.
func (a Action) IsStart() bool {
	return a.operation != nil && a.operation.def.Start != ""
}

// ApplyHeld folds a call a dry run held into the run: the call is recorded as
// held with its server, catalogue status, MCP hints and observation versions.
// An ensure remembers its evaluated arguments and continues. A call with a
// dryRun expression continues with its assumed result; one without leaves its
// result unknown until something reads it. An ask with a default takes its
// default immediately; an ask without a default or a start the run would
// follow ends the run dryRun at that step.
func ApplyHeld(rev *Revision, run Run, action Action, held HeldCall, now time.Time) v1.ProcedureRunStatus {
	r := &runner{rev: rev, run: copyRun(run), now: now}
	st := &r.run.Status
	st.HeldWrites++
	server := held.Server
	if server == "" {
		server, _, _ = strings.Cut(action.Tool, ".")
	}
	reason := held.Reason
	if reason == "" {
		reason = HeldNotReadOnly
	}
	listed, destructive, idempotent := held.Listed, held.Destructive, held.Idempotent
	r.record(v1.ProcedureRunHistoryEntry{
		Kind:                string(history.KindHeld),
		State:               action.State,
		Step:                action.Step,
		Attempt:             action.Attempt,
		Tool:                action.Tool,
		Server:              server,
		Listed:              &listed,
		Destructive:         &destructive,
		Idempotent:          &idempotent,
		IdempotencyKey:      action.Key,
		Principal:           held.Principal,
		Outcome:             reason,
		Arguments:           encodeJSON(action.Args),
		ObservationVersions: r.observationVersions(action.operation),
	})
	st.PendingCall = nil
	if st.Leaving != nil {
		if action.task != "" || action.background {
			r.succeeded(action, nil)
		}
		r.settle()
		return *st
	}
	if action.background {
		r.succeeded(action, nil)
		r.settle()
		return *st
	}
	s := action.operation
	switch {
	case s == nil:
		r.endDryRun(action.State, action.Step, DryRunWhyUnknownResult, nil)
	case s.def.Start != "":
		r.endDryRun(action.State, action.Step, DryRunWhyStartWouldFollow, nil)
	case s.def.Ask != "":
		r.applyHeldAsk(s, action)
	case s.dryRun != nil:
		r.applyAssumedCall(s, action)
	default:
		r.finishHeldUnknown(s, action.State, action.Step)
		r.settle()
	}
	return *st
}

func (r *runner) applyHeldAsk(s *step, action Action) {
	st := &r.run.Status
	if !s.hasDefault() {
		r.endDryRun(action.State, action.Step, DryRunWhyAskWithoutDefault, nil)
		return
	}
	values := action.values
	if values == nil {
		values = activation(r.rev, r.run)
	}
	choice, err := r.askDefault(s, values)
	if err != nil {
		if errors.Is(err, expr.ErrUnknown) {
			r.unknownAssumption(s, action, err)
			return
		}
		r.bug("ExpressionError", err.Error())
		return
	}
	if !slices.Contains(s.def.Options, choice) {
		r.bug("CallBug", "ask default is outside its options")
		return
	}
	result := map[string]any{"answer": choice, "defaulted": true}
	r.record(v1.ProcedureRunHistoryEntry{
		Kind:      string(history.KindAnswered),
		State:     st.State,
		Step:      s.name,
		Attempt:   st.Attempts[st.State],
		Outcome:   "default",
		Arguments: encodeJSON(result),
	})
	r.finishElement(s, result)
	r.settle()
}

func (r *runner) applyAssumedCall(s *step, action Action) {
	values := action.values
	if values == nil {
		values = activation(r.rev, r.run)
	}
	assumed, err := s.dryRun.Render(values)
	if err != nil {
		if errors.Is(err, expr.ErrUnknown) {
			r.unknownAssumption(s, action, err)
			return
		}
		r.bug("ExpressionError", fmt.Sprintf("%s.dryRun: %v", s.name, err))
		return
	}
	r.finishElement(s, assumed)
	r.settle()
}

// unknownAssumption settles a held step whose assumed result or default
// reads something unknown: the run stops when that is another held write's
// result, and otherwise the step's own result is unknown, as if it had no
// assumption. Either way the held call is not planned, and held, again.
func (r *runner) unknownAssumption(s *step, action Action, err error) {
	if r.stopIfHeldUnknown(err) {
		return
	}
	r.finishHeldUnknown(s, action.State, action.Step)
	r.settle()
}

func (r *runner) finishHeldUnknown(s *step, stateName, stepName string) {
	st := &r.run.Status
	r.finishElement(s, nil)
	if s.id == "" || st.Iteration != nil {
		return
	}
	results := decodeResults(st.Results)
	delete(results, s.id)
	st.Results = encodeJSON(results)
	if st.HeldUnknowns == nil {
		st.HeldUnknowns = map[string]v1.ProcedureDryRunOrigin{}
	}
	st.HeldUnknowns[s.id] = v1.ProcedureDryRunOrigin{State: stateName, Step: stepName}
}

func (r *runner) heldUnknownNames(err error) []string {
	if len(r.run.Status.HeldUnknowns) == 0 {
		return nil
	}
	var held []string
	for _, name := range expr.UnknownNames(err) {
		if _, ok := r.run.Status.HeldUnknowns[name]; ok {
			held = append(held, name)
		}
	}
	return held
}

func (r *runner) hasHeldUnknown(err error) bool {
	return len(r.heldUnknownNames(err)) > 0
}

// stopIfHeldUnknown ends the run dryRun when err's unknown result originates
// from a held write without an assumed answer. It reports whether it stopped
// the run.
func (r *runner) stopIfHeldUnknown(err error) bool {
	held := r.heldUnknownNames(err)
	if len(held) == 0 {
		return false
	}
	origin := r.run.Status.HeldUnknowns[held[0]]
	r.endDryRun(origin.State, origin.Step, DryRunWhyUnknownResult, held)
	return true
}

func (r *runner) endDryRun(stateName, stepName, why string, unknown []string) {
	r.run.Status.DryRun = &v1.ProcedureRunDryRun{
		StoppedAt: &v1.ProcedureRunDryRunStopped{
			State:   stateName,
			Step:    stepName,
			Why:     why,
			Unknown: unknown,
		},
	}
	r.endRaw(OutcomeDryRun)
}

// hasDryRunChild reports the first completed run step in the current state
// whose child ended with outcome dryRun.
func (r *runner) hasDryRunChild(s *state) (string, bool) {
	st := &r.run.Status
	if len(st.Children) == 0 {
		return "", false
	}
	results := decodeResults(st.Results)
	for _, stp := range s.steps[:st.Step] {
		if stp.def.Run == "" {
			continue
		}
		views, _ := results[stp.id].([]any)
		for _, item := range views {
			view, _ := item.(map[string]any)
			if view["ended"] == true && view["outcome"] == OutcomeDryRun {
				return stp.id, true
			}
		}
	}
	return "", false
}

// observationVersions digests the current reading of every named observation
// that s reads directly, through let bindings, or through earlier step results.
func (r *runner) observationVersions(s *step) *ext.JSON {
	if s == nil || len(r.rev.sources) == 0 {
		return nil
	}
	observed := decodeResults(r.run.Status.Observations)
	if len(observed) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var visit func([]string)
	visit = func(names []string) {
		for name := range r.rev.expandedReads(names) {
			if seen[name] {
				continue
			}
			seen[name] = true
			if dep := r.rev.stepByID[name]; dep != nil && dep != s {
				visit(stepReads([]*step{dep}))
			}
		}
	}
	visit(stepReads([]*step{s}))
	versions := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(r.rev.sources)) {
		if seen[name] {
			if val, ok := observed[name]; ok {
				versions[name] = digest(val)
			}
		}
	}
	if len(versions) == 0 {
		return nil
	}
	return encodeJSON(versions)
}

func (s *step) hasDefault() bool {
	return s.def.Default != "" || s.fallback != nil
}

func (r *runner) askDefault(s *step, values map[string]any) (string, error) {
	if s.def.Default != "" {
		return s.def.Default, nil
	}
	if s.fallback == nil {
		return "", nil
	}
	v, err := s.fallback.Render(values)
	if err != nil {
		return "", fmt.Errorf("%s.atDeadline.default: %w", s.name, err)
	}
	choice, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("%s.atDeadline.default: expected a string, got %T", s.name, v)
	}
	return choice, nil
}
