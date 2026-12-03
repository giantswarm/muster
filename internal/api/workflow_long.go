package api

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Bounds of the steps that make a run wait.
const (
	// MinWaitEvery is the shortest interval between the checks of a wait or
	// of cancelWhen.
	MinWaitEvery = 10 * time.Second
	// DefaultWaitEvery is the interval between checks when a wait or
	// cancelWhen has read steps and names no interval.
	DefaultWaitEvery = time.Minute
	// MaxRepeatRounds bounds repeat.max.
	MaxRepeatRounds = 1000
	// MaxChildDepth bounds how deep child runs nest: a run at this depth
	// starts no child, so a workflow that starts itself stops there.
	MaxChildDepth = 8
	// MaxWorkflowSteps, MaxRepeatSteps and MaxReadSteps bound a workflow's
	// steps, a repeat body and the read steps of a wait or cancelWhen and
	// onCancel, as the CRD does: its validation rules fit the API server's
	// cost budget only with bounded lists.
	MaxWorkflowSteps = 1000
	MaxRepeatSteps   = 50
	MaxReadSteps     = 20
)

// WorkflowWait makes a run wait until Until holds or Signal arrives. The run
// holds nothing while it waits: it is checked again at the next interval,
// when a signal arrives, and once more at its deadline.
type WorkflowWait struct {
	// Steps are read steps run on every check; their results are visible
	// as .results.<id> like other steps'.
	Steps []WorkflowSubStep `yaml:"steps,omitempty" json:"steps,omitempty"`

	// Every is how often to check (a Go duration, at least MinWaitEvery);
	// DefaultWaitEvery when Steps are set.
	Every string `yaml:"every,omitempty" json:"every,omitempty"`

	// Signal names a signal: a check happens at once when it arrives.
	Signal string `yaml:"signal,omitempty" json:"signal,omitempty"`

	// Until is a Go template that renders true when the wait is over.
	// Without it the wait is over once Signal arrives.
	Until string `yaml:"until,omitempty" json:"until,omitempty"`

	// Timeout bounds the wait (a Go duration): at its deadline the run
	// checks once more, and the step then fails as timed out.
	Timeout string `yaml:"timeout" json:"timeout"`

	// Event makes the wait subscribe to an MCP event type: it is over when
	// an occurrence arrives for which Until holds (any occurrence without
	// Until).
	Event *WorkflowEvent `yaml:"event,omitempty" json:"event,omitempty"`
}

// WorkflowRepeat runs Steps, then evaluates Until, until it holds, at most
// Max rounds. .repeat.round (from 1) is available in the body and in Until.
type WorkflowRepeat struct {
	// Steps is the body: tool, wait, workflow and end steps. Each round
	// clears the previous round's results.
	Steps []WorkflowStep `yaml:"steps" json:"steps"`

	// Until is a Go template that renders true when the repeat is over.
	Until string `yaml:"until" json:"until"`

	// Max bounds the rounds, 1 to MaxRepeatRounds; the step fails when
	// Until does not hold after the last.
	Max int `yaml:"max" json:"max"`
}

// WorkflowCancelWhen cancels a run when Until holds.
type WorkflowCancelWhen struct {
	// Steps are read steps run on every check.
	Steps []WorkflowSubStep `yaml:"steps,omitempty" json:"steps,omitempty"`

	// Every is how often a waiting run checks (a Go duration, at least
	// MinWaitEvery); DefaultWaitEvery when Steps are set. Between steps a
	// run checks when Every has passed since its last check.
	Every string `yaml:"every,omitempty" json:"every,omitempty"`

	// Until is a Go template that renders true when the run is to be
	// cancelled.
	Until string `yaml:"until" json:"until"`

	// Event makes cancelWhen subscribe to an MCP event type: Until is
	// checked for each occurrence.
	Event *WorkflowEvent `yaml:"event,omitempty" json:"event,omitempty"`
}

// CheckInterval is how often checks with steps, at every, happen: every
// when set, DefaultWaitEvery with steps, else zero (no periodic check). It
// assumes a validated every.
func CheckInterval(every string, hasSteps bool) time.Duration {
	if d, err := time.ParseDuration(every); err == nil && every != "" {
		return d
	}
	if hasSteps {
		return DefaultWaitEvery
	}
	return 0
}

// stepKinds are the kinds of a step, in the order messages name them.
var stepKinds = []string{"tool", "forEach", "parallel", "wait", "repeat", "workflow", "end"}

// StepKindsText lists the kinds of a step for messages.
var StepKindsText = strings.Join(stepKinds[:len(stepKinds)-1], ", ") + " or " + stepKinds[len(stepKinds)-1]

// Kinds returns the kinds the step sets, in the order of StepKindsText.
func (s WorkflowStep) Kinds() []string {
	set := []bool{s.Tool != "", s.ForEach != nil, len(s.Parallel) > 0, s.Wait != nil, s.Repeat != nil, s.Workflow != "", s.End}
	var kinds []string
	for i, on := range set {
		if on {
			kinds = append(kinds, stepKinds[i])
		}
	}
	return kinds
}

// ValidateStepKind checks that a step is exactly one kind.
func ValidateStepKind(label string, s WorkflowStep) error {
	switch kinds := s.Kinds(); len(kinds) {
	case 0:
		return fmt.Errorf("%s: one of %s is required", label, StepKindsText)
	case 1:
		if s.Subject != "" && s.Workflow == "" {
			return fmt.Errorf("%s: subject applies to a workflow step only", label)
		}
		return nil
	default:
		return fmt.Errorf("%s: %s are mutually exclusive: a step is exactly one of %s", label, strings.Join(kinds, " and "), StepKindsText)
	}
}

// signalName is the form of a signal's name: a template key.
var signalName = regexp.MustCompile(`^[a-zA-Z0-9_]+$`)

// ValidateSignalName checks a signal's name.
func ValidateSignalName(name string) error {
	if !signalName.MatchString(name) || len(name) > 63 {
		return fmt.Errorf("signal name %q must be 1 to 63 letters, digits or underscores", name)
	}
	return nil
}

// ValidateLongSteps checks the steps that make a run wait, loop, start a
// child or end -- wait, repeat, workflow and end steps, cancelWhen and
// onCancel -- wherever they are. It is shared by the structured
// create/validate path and the CRD reconciler, like
// ValidateLoopsPagingAndJQ.
func ValidateLongSteps(wf *Workflow, checkJQ func(program string) error) error {
	if len(wf.Steps) > MaxWorkflowSteps {
		return fmt.Errorf("a workflow has at most %d steps, this one %d", MaxWorkflowSteps, len(wf.Steps))
	}
	ids := map[string]bool{}
	for _, step := range wf.Steps {
		ids[step.ID] = true
	}
	for _, step := range wf.Steps {
		if err := validateLongStep("step "+step.ID, step, ids, checkJQ); err != nil {
			return err
		}
	}
	if err := validateEvents(wf); err != nil {
		return err
	}
	if err := validateDryRunAnswers(wf); err != nil {
		return err
	}
	if c := wf.CancelWhen; c != nil {
		if c.Until == "" {
			return fmt.Errorf("cancelWhen: until is required")
		}
		if err := validateEvery("cancelWhen", c.Every); err != nil {
			return err
		}
		if err := validateReadSteps("cancelWhen", c.Steps, checkJQ); err != nil {
			return err
		}
	}
	return validateReadSteps("onCancel", wf.OnCancel, checkJQ)
}

// validateLongStep checks one step of the workflow or of a repeat body.
func validateLongStep(label string, step WorkflowStep, ids map[string]bool, checkJQ func(string) error) error {
	switch {
	case step.Wait != nil:
		return validateWait(label, step.Wait, checkJQ)
	case step.Workflow != "":
		if err := ValidateResourceName(step.Workflow); err != nil {
			return fmt.Errorf("%s: workflow: %w", label, err)
		}
	case step.Repeat != nil:
		return validateRepeat(label, step.Repeat, ids, checkJQ)
	}
	return nil
}

// validateWait checks a wait.
func validateWait(label string, w *WorkflowWait, checkJQ func(string) error) error {
	label += " wait"
	timeout, err := time.ParseDuration(w.Timeout)
	switch {
	case w.Timeout == "":
		return fmt.Errorf("%s: timeout is required", label)
	case err != nil || timeout <= 0:
		return fmt.Errorf("%s: timeout %q is not a positive Go duration (such as 30m or 720h)", label, w.Timeout)
	case w.Event != nil:
		return validateEventWait(label, w)
	case w.Until == "" && w.Signal == "":
		return fmt.Errorf("%s: until, signal or event is required", label)
	case w.Until == "" && len(w.Steps) > 0:
		return fmt.Errorf("%s: until is required with steps: it says what the steps' results must show", label)
	}
	if w.Signal != "" {
		if err := ValidateSignalName(w.Signal); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
	}
	if err := validateEvery(label, w.Every); err != nil {
		return err
	}
	return validateReadSteps(label, w.Steps, checkJQ)
}

// validateRepeat checks a repeat and its body.
func validateRepeat(label string, r *WorkflowRepeat, ids map[string]bool, checkJQ func(string) error) error {
	label += " repeat"
	switch {
	case len(r.Steps) == 0:
		return fmt.Errorf("%s: steps must contain at least one step", label)
	case r.Until == "":
		return fmt.Errorf("%s: until is required", label)
	case len(r.Steps) > MaxRepeatSteps:
		return fmt.Errorf("%s: steps holds at most %d steps", label, MaxRepeatSteps)
	case r.Max < 1 || r.Max > MaxRepeatRounds:
		return fmt.Errorf("%s: max must be between 1 and %d, got %d", label, MaxRepeatRounds, r.Max)
	}
	body := map[string]bool{}
	for _, step := range r.Steps {
		stepLabel := fmt.Sprintf("%s step %s", label, step.ID)
		switch {
		case step.ID == "":
			return fmt.Errorf("%s: a step's id cannot be empty", label)
		case body[step.ID] || ids[step.ID]:
			return fmt.Errorf("%s: step id %q is already used in the workflow", label, step.ID)
		}
		body[step.ID] = true
		if err := ValidateStepKind(stepLabel, step); err != nil {
			return err
		}
		if step.ForEach != nil || len(step.Parallel) > 0 || step.Repeat != nil {
			return fmt.Errorf("%s: a repeat body holds tool, wait, workflow and end steps only", stepLabel)
		}
		if err := validateToolOptions(stepLabel, step.Tool, step.Paginate, step.JQ, checkJQ); err != nil {
			return err
		}
		if err := validateLongStep(stepLabel, step, ids, checkJQ); err != nil {
			return err
		}
	}
	return nil
}

// validateEvery checks an interval between checks.
func validateEvery(label, every string) error {
	if every == "" {
		return nil
	}
	d, err := time.ParseDuration(every)
	if err != nil || d < MinWaitEvery {
		return fmt.Errorf("%s: every %q must be a Go duration of at least %s", label, every, MinWaitEvery)
	}
	return nil
}

// validateReadSteps checks the read steps of a wait or cancelWhen, or the
// onCancel steps: tool calls with unique ids.
func validateReadSteps(label string, subs []WorkflowSubStep, checkJQ func(string) error) error {
	if len(subs) > MaxReadSteps {
		return fmt.Errorf("%s: at most %d steps", label, MaxReadSteps)
	}
	seen := map[string]bool{}
	for _, sub := range subs {
		switch {
		case sub.ID == "":
			return fmt.Errorf("%s: a step's id cannot be empty", label)
		case seen[sub.ID]:
			return fmt.Errorf("%s: duplicate step id %q", label, sub.ID)
		case sub.Tool == "":
			return fmt.Errorf("%s step %s: tool is required", label, sub.ID)
		}
		seen[sub.ID] = true
	}
	return validateFlatSubSteps(label, subs, checkJQ)
}
