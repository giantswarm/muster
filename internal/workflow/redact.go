package workflow

import (
	"maps"

	"github.com/giantswarm/muster/v5/internal/api"
)

// recordedInput returns the workflow inputs a run keeps, and whether it
// redacted any: an input passed into a sensitive argument of a step's tool
// (api.SensitiveToolArgs), such as core_mcpserver_create's
// clientCredentials, is replaced by api.RedactedValue. The workflow runs
// with the inputs as given; only what is kept is redacted.
func recordedInput(workflow *api.Workflow, args map[string]interface{}) (map[string]interface{}, bool) {
	sensitive := map[string]struct{}{}
	visit := func(tool string, stepArgs map[string]interface{}) {
		for _, name := range api.SensitiveToolArgs(tool) {
			if value, ok := stepArgs[name]; ok {
				api.CollectInputReferences(value, sensitive)
			}
		}
	}
	var visitSubs func(subs []api.WorkflowSubStep)
	visitSubs = func(subs []api.WorkflowSubStep) {
		for _, sub := range subs {
			visit(sub.Tool, sub.Args)
			if sub.ForEach != nil {
				visitSubs(sub.ForEach.Steps)
			}
		}
	}
	for _, step := range workflow.Steps {
		visit(step.Tool, step.Args)
		if step.ForEach != nil {
			visitSubs(step.ForEach.Steps)
		}
		visitSubs(step.Parallel)
	}
	visitSubs(workflow.OnFailure)

	redacted := false
	recorded := args
	for name := range sensitive {
		if _, ok := args[name]; ok {
			if !redacted {
				recorded, redacted = maps.Clone(args), true
			}
			recorded[name] = api.RedactedValue
		}
	}
	return recorded, redacted
}
