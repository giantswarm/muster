package musterevents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
	"github.com/giantswarm/muster/v5/internal/jq"
	"github.com/giantswarm/muster/v5/internal/mcpevents"
)

// ToolChangedEventName is the MCP event type that turns a read-only tool
// into events, for servers that offer none: muster calls the tool as the
// caller at an interval and emits each item of its answer that is new or
// changed.
const ToolChangedEventName = "core_tool_changed"

// The interval of a core_tool_changed subscription.
const (
	defaultToolInterval = time.Minute
	minToolInterval     = 10 * time.Second
)

// toolChangedSource serves core_tool_changed. Everything it knows of a
// subscription is in the cursor; it keeps no state.
type toolChangedSource struct {
	clock   clock.Clock
	metrics *metrics
}

var _ api.MCPEventSource = toolChangedSource{}

// toolChangedArgs are a core_tool_changed subscription's arguments.
type toolChangedArgs struct {
	Tool            string         `json:"tool"`
	Arguments       map[string]any `json:"arguments"`
	Items           string         `json:"items"`
	Key             string         `json:"key"`
	Version         string         `json:"version"`
	IncludeExisting *bool          `json:"includeExisting"`
	Interval        string         `json:"interval"`
}

// toolChangedData is an item's payload.
type toolChangedData struct {
	Key     string `json:"key"`
	Version string `json:"version"`
	Item    any    `json:"item"`
}

// subscription is a parsed core_tool_changed subscription.
type subscription struct {
	args     toolChangedArgs
	selector selector
	interval time.Duration
	// fingerprint names what decides the items, keys and versions.
	fingerprint string
}

// ListEventTypes implements api.MCPEventSource.
func (toolChangedSource) ListEventTypes(context.Context) ([]api.MCPEventType, error) {
	return []api.MCPEventType{{
		Name: ToolChangedEventName,
		Description: "Calls a read-only tool as you at an interval and fires once for each item of its answer whose key is new " +
			"or whose version changed; items that disappear fire nothing. For servers that offer no events of their own.",
		Delivery:      []string{api.MCPEventDeliveryPoll, api.MCPEventDeliveryPush},
		InputSchema:   json.RawMessage(toolChangedInputSchema),
		PayloadSchema: json.RawMessage(toolChangedPayloadSchema),
	}}, nil
}

// PollEvents implements api.MCPEventSource: it calls the tool once and
// compares its items with the snapshot the cursor carries.
func (s toolChangedSource) PollEvents(ctx context.Context, req api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
	sub, err := parseSubscription(req.Arguments)
	if err != nil {
		return nil, err
	}
	var seen map[string]string
	if req.Cursor != nil {
		if seen, err = decodeCursor(*req.Cursor, sub.fingerprint); err != nil {
			return nil, err
		}
	}
	provider := api.GetMetaToolsDataProvider()
	if provider == nil {
		return nil, errors.New("muster cannot call tools yet")
	}
	if err := checkTool(ctx, provider, sub.args); err != nil {
		return nil, err
	}
	value, err := callTool(ctx, provider, sub.args)
	if err != nil {
		return nil, err
	}
	items, err := sub.selector.itemsOf(ctx, value)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", sub.args.Tool, err)
	}

	includeExisting := sub.args.IncludeExisting == nil || *sub.args.IncludeExisting
	maxEvents := mcpevents.MaxEvents(req)
	now := s.clock.Now().UTC().Format(time.RFC3339Nano)
	result := &api.MCPEventPollResult{Events: []api.MCPEventOccurrence{}, NextPollMs: mcpevents.Millis(sub.interval)}
	next := make(map[string]string, len(items))
	for _, it := range items {
		known, wasSeen := seen[it.key]
		switch {
		case wasSeen && known == it.version, req.Cursor == nil && !includeExisting:
			next[it.key] = it.version
			continue
		case len(result.Events) == maxEvents:
			// Left for the next poll: keep what was delivered of it.
			result.HasMore = true
			if wasSeen {
				next[it.key] = known
			}
			continue
		}
		o, err := toolChangedOccurrence(it, now)
		if err != nil {
			return nil, err
		}
		result.Events = append(result.Events, o)
		next[it.key] = it.version
	}
	cursor, err := encodeCursor(snapshot{Subscription: sub.fingerprint, Versions: next})
	s.metrics.recordCursor(ctx, len(cursor), err)
	if err != nil {
		return nil, err
	}
	result.Cursor = &cursor
	return result, nil
}

// WatchEvents implements api.MCPEventSource: nothing tells when a tool's
// answer changes; its streams poll at the subscription's interval.
func (toolChangedSource) WatchEvents(context.Context, string, map[string]any) <-chan struct{} {
	return nil
}

// parseSubscription reads and checks a subscription's arguments.
func parseSubscription(raw map[string]any) (subscription, error) {
	var sub subscription
	if err := mcpevents.DecodeArguments(raw, &sub.args); err != nil {
		return sub, err
	}
	a := &sub.args
	if a.Tool == "" {
		return sub, mcpevents.InvalidParams("tool is required: the name of a read-only tool as you see it, such as x_github_list_issues")
	}
	if a.Key == "" {
		return sub, mcpevents.InvalidParams("key is required: a jq expression that yields each item's key, such as .id")
	}
	if a.Items == "" {
		a.Items = "."
	}
	var err error
	compile := func(name, source string) *jq.Program {
		program, compileErr := jq.Compile(source)
		if compileErr != nil && err == nil {
			err = mcpevents.InvalidParams("%s: %q is no jq expression: %v", name, source, compileErr)
		}
		return program
	}
	sub.selector.items = compile("items", a.Items)
	sub.selector.key = compile("key", a.Key)
	if a.Version != "" {
		sub.selector.version = compile("version", a.Version)
	}
	if err != nil {
		return sub, err
	}
	sub.interval = defaultToolInterval
	if a.Interval != "" {
		d, err := time.ParseDuration(a.Interval)
		if err != nil {
			return sub, mcpevents.InvalidParams("interval %q is no duration, such as 5m", a.Interval)
		}
		if d < minToolInterval {
			return sub, mcpevents.InvalidParams("interval %s is shorter than the minimum, %s", d, minToolInterval)
		}
		sub.interval = d
	}
	arguments, err := json.Marshal(a.Arguments)
	if err != nil {
		return sub, mcpevents.InvalidParams("arguments: %v", err)
	}
	sub.fingerprint = shortHash(a.Tool, string(arguments), a.Items, a.Key, a.Version)
	return sub, nil
}

// checkTool refuses a tool the caller cannot call, or that does not
// declare readOnlyHint as the caller sees it: muster calls it unattended,
// again and again.
func checkTool(ctx context.Context, provider api.MetaToolsDataProvider, args toolChangedArgs) error {
	var tool *mcp.Tool
	for _, t := range provider.ListToolsForContext(ctx) {
		if t.Name == args.Tool {
			tool = &t
			break
		}
	}
	if tool == nil {
		return mcpevents.InvalidParams("tool %s is not one you can call", args.Tool)
	}
	if gate := api.GetToolsetGate(); gate != nil {
		if err := gate.RefuseOutsideToolset(ctx, args.Tool, args.Arguments); err != nil {
			return mcpevents.InvalidParams("tool %s: %v", args.Tool, err)
		}
	}
	if hint := tool.Annotations.ReadOnlyHint; hint == nil || !*hint {
		return mcpevents.InvalidParams("tool %s does not declare readOnlyHint: true, and muster polls only read-only tools", args.Tool)
	}
	return nil
}

// callTool calls the tool as the caller and returns its answer. A failure
// is the poll's error, which a poller retries: never an empty answer that
// would look as if every item had gone.
func callTool(ctx context.Context, provider api.MetaToolsDataProvider, args toolChangedArgs) (any, error) {
	arguments := args.Arguments
	if arguments == nil {
		arguments = map[string]any{}
	}
	result, err := provider.CallToolInternal(api.WithExactMCPServerKeys(ctx), args.Tool, arguments)
	if refusal, ok := errors.AsType[*api.OrganizationPrincipalCallRefusal](err); ok {
		return nil, api.NewMCPEventError(api.MCPEventsForbidden, refusal.Error(), nil)
	}
	if err != nil {
		return nil, fmt.Errorf("calling %s failed: %w", args.Tool, err)
	}
	if result == nil {
		return nil, fmt.Errorf("%s answered nothing", args.Tool)
	}
	if result.IsError {
		return nil, fmt.Errorf("%s answered an error: %s", args.Tool, errorText(result))
	}
	return resultValue(result)
}

// errorText is the text of an error result.
func errorText(result *mcp.CallToolResult) string {
	var parts []string
	for _, c := range result.Content {
		if text, ok := c.(mcp.TextContent); ok {
			parts = append(parts, text.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// toolChangedOccurrence is an item as an event, at now.
func toolChangedOccurrence(it item, now string) (api.MCPEventOccurrence, error) {
	data, err := json.Marshal(toolChangedData{Key: it.key, Version: it.version, Item: it.value})
	if err != nil {
		return api.MCPEventOccurrence{}, fmt.Errorf("failed to encode item %s: %w", it.key, err)
	}
	return api.MCPEventOccurrence{EventID: shortHash(it.key, it.version), Name: ToolChangedEventName, Timestamp: now, Data: data}, nil
}

const toolChangedInputSchema = `{
	"type": "object",
	"additionalProperties": false,
	"required": ["tool", "key"],
	"properties": {
		"tool": {"type": "string", "description": "A tool as you see it, which declares readOnlyHint: true"},
		"arguments": {"type": "object", "description": "The tool's arguments"},
		"items": {"type": "string", "description": "jq yielding the array of items in the tool's answer", "default": "."},
		"key": {"type": "string", "description": "jq yielding an item's key, a string"},
		"version": {"type": "string", "description": "jq yielding an item's version, a string; a hash of the item when empty"},
		"includeExisting": {"type": "boolean", "description": "Whether the first poll fires for every item there is already", "default": true},
		"interval": {"type": "string", "description": "How often to call the tool, a duration of at least 10s", "default": "60s"}
	}
}`

const toolChangedPayloadSchema = `{
	"type": "object",
	"required": ["key", "version", "item"],
	"properties": {
		"key": {"type": "string"},
		"version": {"type": "string"},
		"item": {"description": "The item as the tool answered it"}
	}
}`
