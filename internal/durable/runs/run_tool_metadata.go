package runs

import "github.com/giantswarm/muster/v5/internal/api"

func (*RunTools) GetTools() []api.ToolMetadata {
	text := func(name, description string, required bool) api.ArgMetadata {
		return api.ArgMetadata{Name: name, Description: description, Type: api.ArgTypeString, Required: required}
	}
	ns := text("namespace", "Namespace of the runs. Defaults to the caller's organization or the muster namespace.", false)
	run := text("run", "Name of the ProcedureRun.", true)
	proc := text("procedure", "Name of the Procedure.", true)
	filter := proc
	filter.Required = false
	inputs := api.ArgMetadata{Name: "args", Type: api.ArgTypeObject, Description: "Immutable inputs available as input in CEL."}
	value := api.ArgMetadata{Name: "value", Required: true, Schema: map[string]any{
		"description": "JSON value of at most 4096 encoded bytes.",
	}}
	subjects := api.ArgMetadata{Name: "subjects", Description: "Subject names for a dependency observation, or an empty string for all.",
		Schema: map[string]any{"oneOf": []any{
			map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			map[string]any{"const": ""},
		}},
	}
	return []api.ToolMetadata{
		{
			Name: api.ProcedureRunStart, Annotations: api.WriteAnnotations(false, true),
			Description: "Start a run, returning the existing open run for the same Procedure and subject.",
			Args:        []api.ArgMetadata{ns, proc, text("subject", "Subject of the run.", true), inputs},
		},
		{
			Name: api.ProcedureRunCancel, Annotations: api.WriteAnnotations(true, true),
			Description: "Request cancellation of a run and cleanup of its owned work.",
			Args:        []api.ArgMetadata{ns, run, text("reason", "Reason for cancellation, available to onCancel.", true)},
		},
		{
			Name: api.ProcedureRunSignal, Annotations: api.WriteAnnotations(false, false),
			Description: "Deliver a named signal to an open run and wake it.",
			Args:        []api.ArgMetadata{ns, run, text("name", "Signal name, available as signals.<name>.", true), value},
		},
		{
			Name: api.ProcedureRunGet, Annotations: api.ReadOnlyAnnotations(),
			Description: "Explain a run's state, wait, hold, pending call and children.",
			Args:        []api.ArgMetadata{ns, run},
		},
		{
			Name: api.ProcedureRunList, Annotations: api.ReadOnlyAnnotations(),
			Description: "List and explain runs, oldest first. A workflow filter returns dependency items with visited states.",
			Args: []api.ArgMetadata{ns, filter, text("state", "Filter by current state.", false),
				text("subject", "Filter by exact subject.", false),
				text("workflow", "Procedure to observe for dependencies.", false), subjects},
		},
	}
}
