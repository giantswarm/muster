package workflow

import (
	"maps"

	"github.com/giantswarm/muster/v5/internal/api"
)

// The JSON schemas core_workflow_create, _update and _validate declare for
// the steps that make a run wait, loop, start a child or end, and for
// cancelWhen and onCancel.

// withLongStepSchemas adds wait, repeat, workflow, subject and end to the
// schema of a workflow step.
func withLongStepSchemas(step map[string]interface{}) map[string]interface{} {
	properties := step[api.SchemaKeyProperties].(map[string]interface{})
	properties["tool"] = stringSchema("Name of the tool to execute for this step (exclusive with the other kinds of step)")
	maps.Copy(properties, longStepProperties())
	body := getWorkflowStepSchema()
	bodyProperties := body[api.SchemaKeyProperties].(map[string]interface{})
	for _, kind := range []string{"forEach", "parallel"} {
		delete(bodyProperties, kind)
	}
	maps.Copy(bodyProperties, longStepProperties())
	delete(bodyProperties, "repeat")
	body[api.SchemaKeyDescription] = "A step of a repeat body: a tool call, a wait, a child workflow or an end"
	properties["repeat"] = objectSchema("Run the body, then until, round after round until it holds, at most max rounds; .repeat.round is the round. Result: {rounds, satisfied}",
		map[string]interface{}{
			api.FieldSteps: map[string]interface{}{
				api.SchemaKeyType:        string(api.ArgTypeArray),
				api.SchemaKeyDescription: "The body: tool, wait, workflow and end steps",
				api.SchemaKeyItems:       body,
				"minItems":               1,
			},
			fieldUntil: stringSchema("Go template that renders true when the repeat is over"),
			"max":      map[string]interface{}{api.SchemaKeyType: "integer", api.SchemaKeyDescription: "Most rounds, 1-1000; the step fails when until does not hold after the last", "minimum": 1, "maximum": api.MaxRepeatRounds},
		}, api.FieldSteps, fieldUntil, "max")
	return step
}

// longStepProperties are the step properties of wait, workflow, subject and
// end.
func longStepProperties() map[string]interface{} {
	return map[string]interface{}{
		"wait": objectSchema("Wait, holding nothing, until until holds or signal arrives; checked at once, every interval, on a signal and at the deadline, then it times out",
			map[string]interface{}{
				api.FieldSteps: readStepsSchema("Read steps run on every check; their results are .results.<id>"),
				"every":        stringSchema("How often to check, a Go duration of at least 10s (default 1m with steps)"),
				"signal":       stringSchema("A signal name (core_workflow_run_signal): a check happens at once when it arrives; without until the wait is over once it arrives"),
				fieldUntil:     stringSchema("Go template that renders true when the wait is over; sees .input, .results, .vars, .signals and .repeat, and .event on an event"),
				"timeout":      stringSchema("Deadline of the wait, a Go duration such as 30m or 720h"),
				"event":        eventSchema("Wait for an MCP event, subscribed as the run's starter: over when an occurrence holds until (any without until). Excludes steps, every, signal"),
			}, "timeout"),
		fieldWorkflow: stringSchema("Start a child run of this workflow as the same starter, args as its input, and wait until it ends. Result: {runId, status, output, error}"),
		"subject":     stringSchema("What the child run of a workflow step is about (templated)"),
		"end": map[string]interface{}{
			api.SchemaKeyType:        string(api.ArgTypeBoolean),
			api.SchemaKeyDescription: "End the run here as completed when the step's condition holds; the workflow's output renders",
		},
	}
}

// getWorkflowCancelWhenSchema returns the schema of cancelWhen.
func getWorkflowCancelWhenSchema() map[string]interface{} {
	return objectSchema("Cancel a run when until renders true: checked between steps and whenever a waiting or queued run wakes; onCancel runs before the run ends as cancelled",
		map[string]interface{}{
			api.FieldSteps: readStepsSchema("Read steps run on every check"),
			"every":        stringSchema("How often to check, a Go duration of at least 10s (default 1m with steps); also bounds how long a waiting run sleeps"),
			fieldUntil:     stringSchema("Go template that renders true when the run is to be cancelled"),
			"event":        eventSchema("Check until for each occurrence of an MCP event, subscribed as the run's starter, seen as .event. Excludes steps and every"),
		}, fieldUntil)
}

// eventSchema is the schema of the event of a wait or cancelWhen.
func eventSchema(description string) map[string]interface{} {
	return objectSchema(description, map[string]interface{}{
		"name": stringSchema("The event type, as events/list names it"),
		"arguments": map[string]interface{}{
			api.SchemaKeyType:        string(api.ArgTypeObject),
			api.SchemaKeyDescription: "The subscription's arguments (templated, rendered when the wait starts)",
		},
	}, "name")
}

// getWorkflowConcurrencySchema returns the schema of concurrency.
func getWorkflowConcurrencySchema() map[string]interface{} {
	return map[string]interface{}{
		api.SchemaKeyType:        string(api.ArgTypeArray),
		api.SchemaKeyDescription: "Concurrency limits: at most max runs whose key renders alike run at once; a run a limit holds waits as queued and is admitted oldest first",
		"maxItems":               api.MaxConcurrencyLimits,
		api.SchemaKeyItems: objectSchema("A concurrency limit", map[string]interface{}{
			"key": stringSchema("Go template over .input, rendered when a run is created; an empty key does not limit"),
			"max": map[string]interface{}{api.SchemaKeyType: "integer", api.SchemaKeyDescription: "Runs admitted at once per key", "minimum": 1, "maximum": api.MaxConcurrency},
		}, "key", "max"),
	}
}

// getWorkflowOnCancelSchema returns the schema of onCancel.
func getWorkflowOnCancelSchema() map[string]interface{} {
	return readStepsSchema("Best-effort cleanup tool steps run when a run is cancelled (by cancelWhen or core_workflow_run_cancel), before it ends as cancelled")
}

// longWorkflowArgs are the arguments of core_workflow_create, _update and
// _validate for cancelWhen, onCancel, concurrency and dryRun.
func longWorkflowArgs() []api.ArgMetadata {
	return []api.ArgMetadata{
		{Name: "cancelWhen", Type: api.ArgTypeObject, Description: "Optional condition that cancels a run", Schema: getWorkflowCancelWhenSchema()},
		{Name: "onCancel", Type: api.ArgTypeArray, Description: "Optional cleanup steps run when a run is cancelled", Schema: getWorkflowOnCancelSchema()},
		{Name: "concurrency", Type: api.ArgTypeArray, Description: "Optional concurrency limits of the workflow's runs", Schema: getWorkflowConcurrencySchema()},
		{Name: fieldDryRun, Type: api.ArgTypeBoolean, Description: "Make every run of the workflow dry: reads run for real, every write (a tool whose readOnlyHint is not true) is held and recorded instead of made"},
	}
}

// readStepsSchema is the schema of a list of tool steps.
func readStepsSchema(description string) map[string]interface{} {
	return map[string]interface{}{
		api.SchemaKeyType:        string(api.ArgTypeArray),
		api.SchemaKeyDescription: description,
		api.SchemaKeyItems:       getWorkflowSubStepSchema(false),
	}
}

func stringSchema(description string) map[string]interface{} {
	return map[string]interface{}{api.SchemaKeyType: string(api.ArgTypeString), api.SchemaKeyDescription: description}
}

func objectSchema(description string, properties map[string]interface{}, required ...string) map[string]interface{} {
	return map[string]interface{}{
		api.SchemaKeyType:                 string(api.ArgTypeObject),
		api.SchemaKeyDescription:          description,
		api.SchemaKeyAdditionalProperties: false,
		api.SchemaKeyProperties:           properties,
		api.SchemaKeyRequired:             required,
	}
}
