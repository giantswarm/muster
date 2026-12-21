package aggregator

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/approval"
)

// An argument whose input schema property says "writeOnly": true (JSON
// Schema), such as a password or a secret's values, is never shown on the
// approval page or in the decision API's view: a placeholder naming its
// size in canonical JSON stands in for it. Only what is shown changes: the
// canonical arguments, their hash and the binding hold the exact values, so
// a call with another value needs its own approval. A property nested in an
// object (properties) or an array (items) is hidden the same way; schemas
// reached through $ref, combinators or additionalProperties are not
// followed.

// hiddenValue is the placeholder shown for a writeOnly value.
func hiddenValue(value any) string {
	size := len(displayValue(value))
	return fmt.Sprintf("hidden (writeOnly), %d bytes", size)
}

// writeOnly reports whether a property schema marks its value writeOnly.
func writeOnly(property map[string]any) bool {
	hidden, _ := property["writeOnly"].(bool)
	return hidden
}

// shownValue writes a value as the page shows it (displayValue) with its
// writeOnly parts hidden. A value its property marks writeOnly as a whole is
// the placeholder unquoted, which no shown string is.
func shownValue(property map[string]any, value any) string {
	if writeOnly(property) {
		return hiddenValue(value)
	}
	masked, _ := maskWriteOnly(property, value)
	return displayValue(masked)
}

// maskWriteOnly returns value with every part its schema marks writeOnly
// replaced by the placeholder, and whether it replaced any. The value is
// copied where it changes, never modified.
func maskWriteOnly(schema map[string]any, value any) (any, bool) {
	if schema == nil {
		return value, false
	}
	if writeOnly(schema) {
		return hiddenValue(value), true
	}
	switch v := value.(type) {
	case map[string]any:
		properties, _ := schema["properties"].(map[string]any)
		return maskProperties(properties, v)
	case []any:
		items, _ := schema["items"].(map[string]any)
		if items == nil {
			return value, false
		}
		var masked []any
		for i, item := range v {
			shown, hidden := maskWriteOnly(items, item)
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

// maskProperties masks an object's values by its properties' schemas.
func maskProperties(properties map[string]any, object map[string]any) (map[string]any, bool) {
	var masked map[string]any
	for key, value := range object {
		property, _ := properties[key].(map[string]any)
		shown, hidden := maskWriteOnly(property, value)
		if !hidden {
			continue
		}
		if masked == nil {
			masked = maps.Clone(object)
		}
		masked[key] = shown
	}
	if masked == nil {
		return object, false
	}
	return masked, true
}

// shownArguments returns the labelled arguments the page shows and its
// details: the canonical arguments with writeOnly values hidden, "" when
// nothing is hidden (the page then shows the canonical arguments).
func shownArguments(schema mcp.ToolInputSchema, args map[string]any) ([]api.ApprovalArgument, string) {
	shown := labelledArguments(schema, args)
	masked, hidden := maskProperties(schema.Properties, args)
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

// labelSteps labels each step's arguments by its tool's input schema, which
// hides what the schema marks writeOnly (a template too: the step's tool
// takes a secret there), and returns the steps.
func (plan *workflowPlan) labelSteps(schemas map[string]mcp.ToolInputSchema) []api.ApprovalStep {
	for i := range plan.steps {
		plan.steps[i].Arguments = labelledArguments(schemas[plan.steps[i].Tool], plan.stepArgs[i])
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
