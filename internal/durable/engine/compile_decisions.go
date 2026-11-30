package engine

import (
	"fmt"
	"slices"

	"github.com/giantswarm/muster/v5/internal/durable/expr"
)

// The types of a decide step's answer.
const (
	decisionChoice = "choice"
	decisionYesNo  = "yesno"
	decisionScore  = "score"
)

// compileAsk compiles an ask: a question with options to a person or team,
// created with klaus.create_decision, with a default or an escalation at
// its deadline. Both {default: "x", atDeadline: "default"} and
// {atDeadline: {default: "'x'"}} are accepted.
func compileAsk(env *expr.Env, s *step, p string) error {
	d := s.def
	switch {
	case d.Default != "" && d.Reversible != nil && !*d.Reversible:
		return fmt.Errorf("%s.default: an irreversible ask cannot have a default", p)
	case d.Default != "" && !slices.Contains(d.Options, d.Default):
		return fmt.Errorf("%s.default: expected one of the options", p)
	case d.ID == "" || d.Question == "" || len(d.Options) == 0 || d.Deadline == nil:
		return fmt.Errorf("%s: ask requires id, question, options and deadline", p)
	}
	var defaultArg any
	if at, ok := jsonText(d.AtDeadline); ok {
		if at != atDeadlineDefault && at != AtDeadlineEscalate {
			return fmt.Errorf("%s.atDeadline: expected default or escalate", p)
		}
		if at == atDeadlineDefault && d.Default == "" {
			return fmt.Errorf("%s.default: atDeadline: default needs a default", p)
		}
		if at == AtDeadlineEscalate && d.Default != "" {
			return fmt.Errorf("%s.default: a default requires atDeadline: default", p)
		}
		s.atDeadline = at
		if d.Default != "" {
			defaultArg = d.Default
		}
	} else {
		var forms map[string]string
		if err := decodeStrict(d.AtDeadline, &forms); err != nil || len(forms) != 1 || forms[atDeadlineDefault] == "" {
			return fmt.Errorf("%s.atDeadline: expected default, escalate or {default: …}", p)
		}
		if d.Default != "" {
			return fmt.Errorf("%s.default: set default either on the step or under atDeadline, not both", p)
		}
		if d.Reversible != nil && !*d.Reversible {
			return fmt.Errorf("%s.atDeadline.default: an irreversible ask cannot have a default", p)
		}
		fallbackExpr := forms[atDeadlineDefault]
		fallback, err := env.Value(fallbackExpr)
		if err != nil {
			return fmt.Errorf("%s.atDeadline.default: %w", p, err)
		}
		if len(fallback.Reads()) == 0 {
			v, err := fallback.Render(map[string]any{})
			if err != nil {
				return fmt.Errorf("%s.atDeadline.default: %w", p, err)
			}
			choice, ok := v.(string)
			if !ok || !slices.Contains(d.Options, choice) {
				return fmt.Errorf("%s.atDeadline.default: expected one of the options", p)
			}
		}
		s.atDeadline, s.fallback = atDeadlineDefault, fallback
		defaultArg = "${ " + fallbackExpr + " }"
	}
	if err := compileDeadline(s, p, false); err != nil {
		return err
	}
	deadline, _ := jsonText(d.Deadline)
	args := map[string]any{"to": d.Ask, "question": d.Question, "options": toAnySlice(d.Options), "deadline": deadline}
	if defaultArg != nil {
		args["default"] = defaultArg
	}
	s.call = "klaus.create_decision"
	var err error
	if s.args, err = env.Template(args); err != nil {
		return fmt.Errorf("%s.ask: %w", p, err)
	}
	return nil
}

// compileDecide compiles a decide step: a rule over inputs that selects an
// answer of its type, and in shadow mode a comparison recorded beside it.
func compileDecide(env *expr.Env, s *step, p string) error {
	d := s.def
	switch {
	case d.ID == "":
		return fmt.Errorf("%s: decide requires an id", p)
	case d.Mode != "rule" && d.Mode != "shadow":
		return fmt.Errorf("%s.mode: expected rule or shadow", p)
	case (d.Mode == "shadow") != (d.Shadow != ""):
		return fmt.Errorf("%s.shadow: shadow mode needs a comparison expression, and only shadow mode has one", p)
	}
	switch d.Type {
	case "", decisionChoice:
		if len(d.Options) == 0 {
			return fmt.Errorf("%s.options: a choice needs options", p)
		}
	case decisionYesNo, decisionScore:
	default:
		return fmt.Errorf("%s.type: expected choice, yesno or score", p)
	}
	var err error
	if s.inputs, err = compileTemplate(env, d.Inputs, p+".inputs"); err != nil {
		return err
	}
	scope, err := env.With("inputs")
	if err != nil {
		return err
	}
	if s.rule, err = scope.Value(d.Rule); err != nil {
		return fmt.Errorf("%s.rule: %w", p, err)
	}
	if d.Shadow != "" {
		if s.shadow, err = scope.Value(d.Shadow); err != nil {
			return fmt.Errorf("%s.shadow: %w", p, err)
		}
	}
	return nil
}
