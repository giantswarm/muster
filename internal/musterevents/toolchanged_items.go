package musterevents

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/jq"
)

// item is one element of a tool result, as a subscription keys it.
type item struct {
	key, version string
	value        any
}

// selector reads the items of a tool result: items (jq yielding an array),
// a key per item and a version per item (a hash of the item without one).
type selector struct {
	items, key, version *jq.Program
}

// itemsOf returns the items of value, in its order. An item whose key an
// earlier one has is left out: the first one counts.
func (s selector) itemsOf(ctx context.Context, value any) ([]item, error) {
	out, err := s.items.Run(ctx, value, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("items: %w", err)
	}
	list, ok := out.([]any)
	if !ok {
		return nil, fmt.Errorf("items yielded %s, not an array: the tool answered something else than expected", describe(out))
	}
	items := make([]item, 0, len(list))
	seen := make(map[string]bool, len(list))
	for i, v := range list {
		key, err := s.scalar(ctx, s.key, v, "key", i)
		if err != nil {
			return nil, err
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		version := ""
		if s.version != nil {
			if version, err = s.scalar(ctx, s.version, v, "version", i); err != nil {
				return nil, err
			}
		} else if version, err = hashOf(v); err != nil {
			return nil, fmt.Errorf("item %d: %w", i, err)
		}
		items = append(items, item{key: key, version: version, value: v})
	}
	return items, nil
}

// scalar runs program on the i-th item and reads its one value as a
// string: a string as it is, a number or boolean as JSON writes it.
func (s selector) scalar(ctx context.Context, program *jq.Program, v any, what string, i int) (string, error) {
	out, err := program.Run(ctx, v, nil, nil)
	if err != nil {
		return "", fmt.Errorf("%s of item %d: %w", what, i, err)
	}
	switch x := out.(type) {
	case string:
		return x, nil
	case nil, map[string]any, []any:
		return "", fmt.Errorf("%s of item %d yielded %s, not a string", what, i, describe(out))
	default:
		// A number or a boolean.
		raw, err := json.Marshal(x)
		if err != nil {
			return "", fmt.Errorf("%s of item %d: %w", what, i, err)
		}
		return string(raw), nil
	}
}

// hashOf is the default version of an item: a hash of its JSON, whose
// object keys encoding/json sorts.
func hashOf(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("failed to hash the item: %w", err)
	}
	return shortHash(string(raw)), nil
}

// describe names the JSON type of a jq value for an error.
func describe(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case map[string]any:
		return "an object"
	case []any:
		return "an array"
	case string:
		return "a string"
	case bool:
		return "a boolean"
	default:
		return "a number"
	}
}

// resultValue is what a tool answered, as jq reads it: its structured
// content when it has one, else each text content parsed as JSON (the text
// itself when it is not), one value for one content.
func resultValue(result *mcp.CallToolResult) (any, error) {
	if result.StructuredContent != nil {
		return normalized(result.StructuredContent)
	}
	values := make([]any, 0, len(result.Content))
	for _, content := range result.Content {
		text, ok := content.(mcp.TextContent)
		if !ok {
			v, err := normalized(content)
			if err != nil {
				return nil, err
			}
			values = append(values, v)
			continue
		}
		var parsed any
		if err := json.Unmarshal([]byte(text.Text), &parsed); err != nil {
			parsed = text.Text
		}
		values = append(values, parsed)
	}
	if len(values) == 1 {
		return values[0], nil
	}
	return values, nil
}

// normalized turns a Go value into the JSON values gojq reads, by a round
// trip through JSON.
func normalized(v any) (any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("failed to read the tool's answer: %w", err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("failed to read the tool's answer: %w", err)
	}
	return out, nil
}
