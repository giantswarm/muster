package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	"github.com/giantswarm/muster/v5/internal/durable/expr"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// The atDeadline actions besides escalate and a state's name.
const (
	atDeadlinePass      = "pass"
	atDeadlineReobserve = "re-observe"
	atDeadlineEnd       = "end"
	atDeadlineDefault   = "default"
)

// WaitSample estimates a wait's deadline from the successful waits of the
// same Procedure, namespace, state and step in other runs: Times the
// nearest-rank Quantile of their durations, and at least AtLeast.
type WaitSample struct {
	Quantile float64 `json:"quantile"`
	Times    float64 `json:"times"`
	AtLeast  string  `json:"atLeast"`
}

// jsonText returns raw as a string, and whether it is one.
func jsonText(raw *ext.JSON) (string, bool) {
	var s string
	if raw == nil || json.Unmarshal(raw.Raw, &s) != nil {
		return "", false
	}
	return s, true
}

// decodeStrict decodes raw into v, refusing fields v doesn't have.
func decodeStrict(raw *ext.JSON, v any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw.Raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(v)
}

// compileWait compiles a waitUntil step: one condition or named ones, the
// party it waits for, its deadline and what it does at the deadline.
func compileWait(env *expr.Env, spec v1.ProcedureSpec, s *step, p string) error {
	d := s.def
	if d.ID == "" || d.Deadline == nil || d.AtDeadline == nil {
		return fmt.Errorf("%s: waitUntil needs an id, deadline and atDeadline", p)
	}
	var err error
	if text, ok := jsonText(d.WaitUntil); ok {
		if s.until, err = env.Condition(text); err != nil {
			return fmt.Errorf("%s.waitUntil: %w", p, err)
		}
	} else {
		var named map[string]string
		if err := decodeStrict(d.WaitUntil, &named); err != nil || len(named) == 0 {
			return fmt.Errorf("%s.waitUntil: expected a condition or a map of named conditions", p)
		}
		s.conditions = map[string]*expr.Condition{}
		for _, name := range slices.Sorted(maps.Keys(named)) {
			if s.conditions[name], err = env.Condition(named[name]); err != nil {
				return fmt.Errorf("%s.waitUntil.%s: %w", p, name, err)
			}
		}
	}
	if err := oneNamedSource(spec, s, p); err != nil {
		return err
	}
	if d.Party != "" {
		if s.party, err = env.Template(d.Party); err != nil {
			return fmt.Errorf("%s.party: %w", p, err)
		}
	}
	if err := compileDeadline(s, p, true); err != nil {
		return err
	}
	return compileAtDeadline(env, spec, s, p)
}

// compileDeadline compiles a duration, or for a wait also an estimate
// from earlier runs whose atLeast is the duration.
func compileDeadline(s *step, p string, estimate bool) error {
	text, ok := jsonText(s.def.Deadline)
	if !ok {
		var sample WaitSample
		switch err := decodeStrict(s.def.Deadline, &sample); {
		case !estimate || err != nil:
			return fmt.Errorf("%s.deadline: expected a duration such as 1h or {quantile, times, atLeast}", p)
		case sample.Quantile <= 0 || sample.Quantile > 1 || sample.Times <= 0:
			return fmt.Errorf("%s.deadline: quantile must be above 0 and at most 1, and times above 0", p)
		}
		s.sample, text = &sample, sample.AtLeast
	}
	var err error
	if s.deadline, err = expr.ParseDuration(text); err != nil {
		return fmt.Errorf("%s.deadline: %w", p, err)
	}
	return nil
}

// compileAtDeadline compiles a wait's atDeadline: pass, re-observe,
// escalate or a state's name, or one of {to: <state>}, {end: <outcome>}
// and {default: <CEL>}.
func compileAtDeadline(env *expr.Env, spec v1.ProcedureSpec, s *step, p string) error {
	p += ".atDeadline"
	action, ok := jsonText(s.def.AtDeadline)
	if !ok {
		var forms map[string]string
		if err := decodeStrict(s.def.AtDeadline, &forms); err != nil || len(forms) != 1 {
			return fmt.Errorf("%s: expected a word or one of {to: …}, {end: …} and {default: …}", p)
		}
		key := slices.Collect(maps.Keys(forms))[0]
		switch value := forms[key]; key {
		case "to":
			if _, ok := spec.States[value]; !ok {
				return fmt.Errorf("%s.to: %q is not a state", p, value)
			}
			s.atDeadline = value
			return nil
		case atDeadlineEnd:
			if value == "" {
				return fmt.Errorf("%s.end: expected an outcome", p)
			}
			s.atDeadline, s.outcome = atDeadlineEnd, value
			return nil
		case atDeadlineDefault:
			fallback, err := env.Value(value)
			if err != nil {
				return fmt.Errorf("%s.default: %w", p, err)
			}
			s.atDeadline, s.fallback = atDeadlineDefault, fallback
			return nil
		default:
			return fmt.Errorf("%s: unknown action %q", p, key)
		}
	}
	s.atDeadline = action
	switch _, isState := spec.States[action]; {
	case action == atDeadlinePass || action == atDeadlineReobserve:
	case action == AtDeadlineEscalate:
		if spec.Escalate == "" {
			return fmt.Errorf("%s: escalate needs the procedure's escalate state", p)
		}
	case !isState:
		return fmt.Errorf("%s: %q is neither escalate nor a state", p, action)
	}
	return nil
}

// oneNamedSource refuses a wait without its own observe whose conditions
// read more than one named observation: their readings are polled apart,
// and only the shared wait engine can say when they were true together.
func oneNamedSource(spec v1.ProcedureSpec, s *step, p string) error {
	if s.observe != "" {
		return nil
	}
	conditions := slices.Collect(maps.Values(s.conditions))
	if s.until != nil {
		conditions = append(conditions, s.until)
	}
	read := map[string]bool{}
	for _, c := range conditions {
		for _, name := range c.Reads() {
			if _, ok := spec.Observe[name]; ok {
				read[name] = true
			}
		}
	}
	if len(read) > 1 {
		return fmt.Errorf("%s.waitUntil: multiple named observations require the shared wait engine", p)
	}
	return nil
}
