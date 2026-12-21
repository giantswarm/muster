package aggregator

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/approval"
)

// An argument whose input schema property says "writeOnly": true (JSON
// Schema), such as a password or a secret's values, is not shown on the
// approval page or in the decision API's view: a placeholder naming its
// size in canonical JSON stands in for it. Only what is shown changes: the
// canonical arguments, their hash and the binding hold the exact values, so
// a call with another value needs its own approval. A property counts as
// writeOnly when it, a local $ref it points to (#/$defs/..., or
// #/definitions/...) or any branch of its allOf, anyOf or oneOf says so,
// which hides too much rather than too little; a property nested in an
// object (properties) or an array (items) is hidden the same way.

// hiddenValue is the placeholder shown for a writeOnly value.
func hiddenValue(value any) string {
	return fmt.Sprintf("hidden (writeOnly), %d bytes", len(displayValue(value)))
}

// writeOnlySchema reads which parts of a tool's arguments are writeOnly.
type writeOnlySchema struct {
	properties map[string]any
	// defs and definitions are the schema's $defs and definitions, which
	// local refs point into.
	defs, definitions map[string]any
	// onHidden, when set, is called with each value hidden.
	onHidden func(value any)
}

func newWriteOnlySchema(schema mcp.ToolInputSchema) *writeOnlySchema {
	definitions, _ := schema.AdditionalFields["definitions"].(map[string]any)
	return &writeOnlySchema{properties: schema.Properties, defs: schema.Defs, definitions: definitions}
}

// resolve returns the schema a local ref points to, nil for any other ref.
func (s *writeOnlySchema) resolve(ref string) map[string]any {
	var node any
	switch {
	case strings.HasPrefix(ref, "#/$defs/"):
		node, ref = s.defs, strings.TrimPrefix(ref, "#/$defs/")
	case strings.HasPrefix(ref, "#/definitions/"):
		node, ref = s.definitions, strings.TrimPrefix(ref, "#/definitions/")
	default:
		return nil
	}
	for _, segment := range strings.Split(ref, "/") {
		object, _ := node.(map[string]any)
		node = object[strings.ReplaceAll(strings.ReplaceAll(segment, "~1", "/"), "~0", "~")]
	}
	resolved, _ := node.(map[string]any)
	return resolved
}

// expand returns the schemas that apply to one value: the given ones, the
// schemas their local refs point to and the branches of their allOf, anyOf
// and oneOf. A ref met twice is followed once, so a cycle ends.
func (s *writeOnlySchema) expand(schemas []map[string]any) []map[string]any {
	var all []map[string]any
	seen := map[string]bool{}
	var visit func(schema map[string]any)
	visit = func(schema map[string]any) {
		if schema == nil {
			return
		}
		all = append(all, schema)
		if ref, _ := schema["$ref"].(string); ref != "" && !seen[ref] {
			seen[ref] = true
			visit(s.resolve(ref))
		}
		for _, keyword := range []string{"allOf", "anyOf", "oneOf"} {
			branches, _ := schema[keyword].([]any)
			for _, branch := range branches {
				branch, _ := branch.(map[string]any)
				visit(branch)
			}
		}
	}
	for _, schema := range schemas {
		visit(schema)
	}
	return all
}

// writeOnly reports whether any of the schemas marks its value writeOnly.
func writeOnly(schemas []map[string]any) bool {
	for _, schema := range schemas {
		if hidden, _ := schema["writeOnly"].(bool); hidden {
			return true
		}
	}
	return false
}

// children returns the schemas of a child of the value: keyword is
// "properties" (with key) or "items".
func children(schemas []map[string]any, keyword, key string) []map[string]any {
	var found []map[string]any
	for _, schema := range schemas {
		child := schema[keyword]
		if keyword == "properties" {
			properties, _ := child.(map[string]any)
			child = properties[key]
		}
		if child, ok := child.(map[string]any); ok {
			found = append(found, child)
		}
	}
	return found
}

// mask returns value with every part its schemas mark writeOnly replaced by
// the placeholder, and whether it replaced any. The value is copied where it
// changes, never modified.
func (s *writeOnlySchema) mask(schemas []map[string]any, value any) (any, bool) {
	schemas = s.expand(schemas)
	if len(schemas) == 0 {
		return value, false
	}
	if writeOnly(schemas) {
		if s.onHidden != nil {
			s.onHidden(value)
		}
		return hiddenValue(value), true
	}
	switch v := value.(type) {
	case map[string]any:
		var masked map[string]any
		for _, key := range sortedKeys(v) {
			shown, hidden := s.mask(children(schemas, "properties", key), v[key])
			if !hidden {
				continue
			}
			if masked == nil {
				masked = maps.Clone(v)
			}
			masked[key] = shown
		}
		if masked == nil {
			return value, false
		}
		return masked, true
	case []any:
		items := children(schemas, "items", "")
		var masked []any
		for i, item := range v {
			shown, hidden := s.mask(items, item)
			if hidden && masked == nil {
				masked = append([]any(nil), v...)
			}
			if masked != nil {
				masked[i] = shown
			}
		}
		if masked == nil {
			return value, false
		}
		return masked, true
	default:
		return value, false
	}
}

// property returns the schema of a top-level argument, nil when it has none.
func (s *writeOnlySchema) property(key string) map[string]any {
	property, _ := s.properties[key].(map[string]any)
	return property
}

// shownValue writes an argument's value as the page shows it (displayValue)
// with its writeOnly parts hidden. An argument writeOnly as a whole is the
// placeholder unquoted, which no shown string is.
func (s *writeOnlySchema) shownValue(key string, value any) string {
	schemas := []map[string]any{s.property(key)}
	if writeOnly(s.expand(schemas)) {
		return hiddenValue(value)
	}
	masked, _ := s.mask(schemas, value)
	return displayValue(masked)
}

// maskArguments returns the arguments with their writeOnly parts hidden,
// and whether it hid any.
func (s *writeOnlySchema) maskArguments(args map[string]any) (map[string]any, bool) {
	masked, hidden := s.mask([]map[string]any{{"properties": s.properties}}, args)
	object, _ := masked.(map[string]any)
	return object, hidden
}

// shownArguments returns the labelled arguments the page shows and its
// details: the canonical arguments with writeOnly values hidden, "" when
// nothing is hidden (the page then shows the canonical arguments).
func shownArguments(schema mcp.ToolInputSchema, args map[string]any) ([]api.ApprovalArgument, string) {
	shown := labelledArguments(schema, args)
	masked, hidden := newWriteOnlySchema(schema).maskArguments(args)
	if !hidden {
		return shown, ""
	}
	details, _, err := approval.Canonical(masked)
	if err != nil {
		// Never "": the page would show the canonical arguments instead.
		return shown, "(not shown: the arguments hold writeOnly values)"
	}
	return shown, details
}

// writeOnlyInputs returns the workflow inputs a step's arguments pass into
// what the step's tool marks writeOnly ({{ .input.name }} in a template).
func writeOnlyInputs(schema mcp.ToolInputSchema, stepArgs map[string]any) map[string]struct{} {
	inputs := map[string]struct{}{}
	s := newWriteOnlySchema(schema)
	s.onHidden = func(value any) { api.CollectInputReferences(value, inputs) }
	s.maskArguments(stepArgs)
	return inputs
}

// withWriteOnly returns schema with the named properties marked writeOnly;
// schema itself is not modified.
func withWriteOnly(schema mcp.ToolInputSchema, names map[string]struct{}) mcp.ToolInputSchema {
	if len(names) == 0 {
		return schema
	}
	properties := maps.Clone(schema.Properties)
	if properties == nil {
		properties = map[string]any{}
	}
	for name := range names {
		property, _ := properties[name].(map[string]any)
		property = maps.Clone(property)
		if property == nil {
			property = map[string]any{}
		}
		property["writeOnly"] = true
		properties[name] = property
	}
	schema.Properties = properties
	return schema
}

// hiddenInputs returns, per workflow of the run (root for the one being
// run), the inputs its steps pass into a writeOnly argument. A step that
// calls a workflow passes into that workflow's hidden inputs too, so the
// sets grow until no step adds to them.
func (plan *workflowPlan) hiddenInputs(root string, schemas map[string]mcp.ToolInputSchema) map[string]map[string]struct{} {
	hidden := map[string]map[string]struct{}{}
	for changed := true; changed; {
		changed = false
		for i, step := range plan.steps {
			owner := step.Workflow
			if owner == "" {
				owner = root
			}
			for name := range writeOnlyInputs(stepSchema(step.Tool, schemas, hidden), plan.stepArgs[i]) {
				if _, ok := hidden[owner][name]; ok {
					continue
				}
				if hidden[owner] == nil {
					hidden[owner] = map[string]struct{}{}
				}
				hidden[owner][name], changed = struct{}{}, true
			}
		}
	}
	return hidden
}

// stepSchema is a step tool's input schema; a workflow's marks the inputs
// its steps pass into writeOnly arguments writeOnly.
func stepSchema(tool string, schemas map[string]mcp.ToolInputSchema, hidden map[string]map[string]struct{}) mcp.ToolInputSchema {
	if strings.HasPrefix(tool, "workflow_") {
		return withWriteOnly(schemas[tool], hidden[workflowName(tool)])
	}
	return schemas[tool]
}

// labelSteps labels each step's arguments by its tool's input schema, which
// hides what the schema marks writeOnly (a template too: the step's tool
// takes a secret there), and returns the steps.
func (plan *workflowPlan) labelSteps(schemas map[string]mcp.ToolInputSchema, hidden map[string]map[string]struct{}) []api.ApprovalStep {
	for i := range plan.steps {
		plan.steps[i].Arguments = labelledArguments(stepSchema(plan.steps[i].Tool, schemas, hidden), plan.stepArgs[i])
	}
	return plan.steps
}

// inputSchemas maps each tool of the caller's catalogue to its input schema.
func (a *AggregatorServer) inputSchemas(ctx context.Context) map[string]mcp.ToolInputSchema {
	tools := a.ListToolsForContext(ctx)
	schemas := make(map[string]mcp.ToolInputSchema, len(tools))
	for _, tool := range tools {
		schemas[tool.Name] = inputSchema(tool)
	}
	return schemas
}

// inputSchema is a tool's input schema, decoded when the tool carries it raw;
// an undecodable one is empty, and the page then hides nothing of it.
func inputSchema(tool mcp.Tool) mcp.ToolInputSchema {
	if len(tool.RawInputSchema) == 0 {
		return tool.InputSchema
	}
	var schema mcp.ToolInputSchema
	if json.Unmarshal(tool.RawInputSchema, &schema) != nil {
		return mcp.ToolInputSchema{}
	}
	return schema
}
