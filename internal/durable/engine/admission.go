package engine

import (
	"errors"
	"fmt"
	"time"

	"github.com/giantswarm/muster/v5/internal/durable/expr"
	"github.com/giantswarm/muster/v5/internal/durable/history"
	api "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// admissionStep is the name an implicit admission has in the history.
const admissionStep = "admission"

// compileAdmission compiles an admit step's class and fields. They are
// templates over the same values as any step's arguments.
func compileAdmission(env *expr.Env, s *step, p string) error {
	d := s.def
	if d.Admit == "" {
		if d.Class != "" || d.Fields != nil {
			return fmt.Errorf("%s: class and fields belong to an admit step", p)
		}
		return nil
	}
	if d.ForEach != "" {
		return fmt.Errorf("%s: an admit step takes no forEach", p)
	}
	var err error
	if s.class, err = env.Template(d.Class); err != nil {
		return fmt.Errorf("%s.class: %w", p, err)
	}
	s.fields, err = compileTemplate(env, d.Fields, p+".fields")
	return err
}

// awaitsQueue reports whether a triggered run still waits in its Queue: it
// takes no step before its implicit admission. A run that is leaving does
// not wait for a lease to clean up.
func (r *runner) awaitsQueue() bool {
	st := r.run.Status
	return r.run.Queue != "" && st.Leaving == nil && (st.Admission == nil || !st.Admission.Admitted)
}

// implicitAdmit is the admission a triggered run waits for before its first
// step: the Trigger's queue and fields, the class in fields.class.
func (r *runner) implicitAdmit() Action {
	fields := decodeResults(r.run.Fields)
	a := Action{Kind: Admit, Queue: r.run.Queue, Implicit: true, State: r.run.Status.State, Step: admissionStep}
	class, ok := fields["class"].(string)
	if _, set := fields["class"]; set && !ok {
		a.InputError = "admit class must be a string"
		return a
	}
	a.Args = map[string]any{"class": class, "fields": fields}
	return a
}

// admission is an admit or a release step's action. An admit renders its
// class and fields each time the run reaches it; a value not observed yet,
// or an expression that fails, leaves the request with an input error, so
// it waits in the queue and explains why.
func (r *runner) admission(s *step, values map[string]any) (Action, error) {
	st := &r.run.Status
	a := Action{Kind: Release, Queue: s.def.Release, State: st.State, Step: s.name, Attempt: st.Attempts[st.State], operation: s}
	if s.def.Admit == "" {
		return a, nil
	}
	a.Kind, a.Queue = Admit, s.def.Admit
	class, err := s.class.Render(values)
	var fields any
	if err == nil {
		fields, err = s.fields.Render(values)
	}
	str, ok := class.(string)
	switch {
	case errors.Is(err, expr.ErrUnknown):
		if r.hasHeldUnknown(err) {
			return Action{}, err
		}
		a.InputError = "waiting for admission field observations"
	case err != nil:
		a.InputError = err.Error()
	case !ok:
		a.InputError = "admit class must be a string"
	default:
		a.Args = map[string]any{"class": str, "fields": fields}
	}
	return a, nil
}

// AdmissionRequest returns the class and fields an Admit asks for, or why it
// has none yet.
func (a Action) AdmissionRequest() (class string, fields map[string]any, inputError string) {
	if a.InputError != "" {
		return "", nil, a.InputError
	}
	class, _ = a.Args["class"].(string)
	fields, _ = a.Args["fields"].(map[string]any)
	return class, fields, ""
}

// ApplyAdmission checkpoints a grant, or a release, with its history row and
// advances past the step. A repeated admit in continuing work keeps the
// original lease.
func ApplyAdmission(rev *Revision, run Run, action Action, grant api.QueueLease, now time.Time) api.ProcedureRunStatus {
	r := &runner{rev: rev, run: copyRun(run), now: now}
	st := &r.run.Status
	switch {
	case action.Kind == Release:
		if st.Admission != nil && st.Admission.Queue == action.Queue && !st.Admission.Released {
			st.Admission.Released = true
			r.record(api.ProcedureRunHistoryEntry{Kind: string(history.KindDecided), State: st.State, Step: admissionStep, Outcome: "released", Arguments: encodeJSON(map[string]any{"queue": action.Queue, "since": st.Admission.Since})})
		}
	case st.Admission == nil || !st.Admission.Admitted:
		st.Admission = &api.RunAdmission{Queue: action.Queue, QueueEntry: grant.QueueEntry, Inputs: grant.Inputs, Admitted: true}
		for _, reading := range grant.Readings {
			r.record(api.ProcedureRunHistoryEntry{Kind: string(history.KindObserved), State: st.State, Step: reading.Gate,
				Tool: reading.Tool, Principal: reading.Principal, Arguments: reading.Answer})
		}
		r.record(api.ProcedureRunHistoryEntry{Kind: string(history.KindDecided), State: st.State, Step: admissionStep, Outcome: "admitted", Arguments: encodeJSON(map[string]any{"queue": action.Queue, "since": st.Admission.Since})})
	}
	if !action.Implicit && action.operation != nil {
		r.finishElement(action.operation, nil)
	}
	r.settle()
	return *st
}
