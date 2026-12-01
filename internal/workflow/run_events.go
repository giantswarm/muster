package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/mcpevents"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

// RunEventName is the MCP event type of Workflow runs muster serves itself:
// each event a run goes through, as the run store keeps it, for the runs
// the caller sees.
const RunEventName = "core_workflow_run"

// runEventPollInterval is the poll interval a run event poll recommends.
// A stream on this replica is woken as soon as a run here appends an event
// (runEventHub); a run another replica drives reaches it at the next poll.
const runEventPollInterval = time.Second

// runEventTypes are the run event types a subscription may select.
var runEventTypes = []runstore.EventType{
	runstore.EventStarted, runstore.EventWaiting, runstore.EventResumed,
	runstore.EventCompleted, runstore.EventFailed, runstore.EventCancelled,
	runstore.EventHeld,
}

// runEventStatus is the status a run is in after each event.
var runEventStatus = map[runstore.EventType]runstore.Status{
	runstore.EventStarted:   runstore.StatusRunning,
	runstore.EventWaiting:   runstore.StatusWaiting,
	runstore.EventResumed:   runstore.StatusRunning,
	runstore.EventCompleted: runstore.StatusCompleted,
	runstore.EventFailed:    runstore.StatusFailed,
	runstore.EventCancelled: runstore.StatusCancelled,
	runstore.EventHeld:      runstore.StatusQueued,
}

// runEventSource serves core_workflow_run (api.MCPEventSource): the run
// events of the adapter's run store, as the caller of ctx sees the runs.
type runEventSource struct {
	a *Adapter
}

var _ api.MCPEventSource = runEventSource{}

// runEventArgs are a core_workflow_run subscription's arguments.
type runEventArgs struct {
	Workflow  string   `json:"workflow"`
	Namespace string   `json:"namespace"`
	Subject   string   `json:"subject"`
	Types     []string `json:"types"`
}

// runEventData is a run event's payload.
type runEventData struct {
	RunID     string `json:"runId"`
	Workflow  string `json:"workflow"`
	Namespace string `json:"namespace"`
	Subject   string `json:"subject,omitempty"`
	ParentID  string `json:"parentId,omitempty"`
	Type      string `json:"type"`
	Status    string `json:"status"`
	At        string `json:"at"`
	Error     string `json:"error,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// ListEventTypes implements api.MCPEventSource: every caller may follow
// the runs it sees.
func (runEventSource) ListEventTypes(context.Context) ([]api.MCPEventType, error) {
	return []api.MCPEventType{runEventType()}, nil
}

// PollEvents implements api.MCPEventSource. The cursor is a run event's
// position (runstore.EventPosition): a null one starts at the head, after
// every event appended so far, or with maxAgeMs at the oldest event kept;
// one behind what retention deleted is truncated and goes on from there.
func (s runEventSource) PollEvents(ctx context.Context, req api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
	var args runEventArgs
	if err := mcpevents.DecodeArguments(req.Arguments, &args); err != nil {
		return nil, err
	}
	types, err := selectedRunEventTypes(args.Types)
	if err != nil {
		return nil, err
	}
	d := s.a.runs
	store := d.cfg.store
	bounds, err := store.EventBounds(ctx)
	if err != nil {
		return nil, err
	}
	maxEvents := mcpevents.MaxEvents(req)
	filter := runstore.EventFilter{
		Upto:       bounds.Head,
		Namespaces: d.visibleNamespaces(ctx),
		StartedBy:  starterOf(ctx).Subject,
		Namespace:  args.Namespace,
		Workflow:   args.Workflow,
		Subject:    args.Subject,
		Types:      types,
		Since:      mcpevents.ReplaySince(req, d.now()),
		Limit:      maxEvents + 1,
	}
	result := &api.MCPEventPollResult{Events: []api.MCPEventOccurrence{}, NextPollMs: mcpevents.Millis(runEventPollInterval)}
	switch {
	case req.Cursor == nil && filter.Since.IsZero():
		head := bounds.Head.String()
		result.Cursor = &head
		return result, nil
	case req.Cursor == nil:
		filter.After = bounds.Pruned
	default:
		after, err := runstore.ParseEventPosition(*req.Cursor)
		if err != nil {
			return nil, mcpevents.InvalidParams("invalid cursor %q: pass a cursor a poll of %s returned, or null to start from now", *req.Cursor, RunEventName)
		}
		if after.Before(bounds.Pruned) {
			result.Truncated, after = true, bounds.Pruned
		}
		filter.After = after
	}
	events, err := store.Events(ctx, filter)
	if err != nil {
		return nil, err
	}
	next := filter.After
	if result.HasMore = len(events) > maxEvents; result.HasMore {
		events = events[:maxEvents]
	} else if next.Before(bounds.Head) {
		// Every event up to the head was read.
		next = bounds.Head
	}
	for _, e := range events {
		o, err := runEventOccurrence(e)
		if err != nil {
			return nil, err
		}
		result.Events = append(result.Events, o)
		if result.HasMore {
			next = e.Position()
		}
	}
	cursor := next.String()
	result.Cursor = &cursor
	return result, nil
}

// WatchEvents implements api.MCPEventSource: it receives whenever a run on
// this replica appended an event of the workflow the arguments name.
func (s runEventSource) WatchEvents(ctx context.Context, _ string, args map[string]any) <-chan struct{} {
	var a runEventArgs
	_ = mcpevents.DecodeArguments(args, &a)
	return s.a.runEvents.watch(ctx, a.Workflow)
}

// selectedRunEventTypes reads the types argument: every type when empty.
// A run's signals and deliveries are its own business, never followed.
func selectedRunEventTypes(names []string) ([]runstore.EventType, error) {
	if len(names) == 0 {
		return slices.Clone(runEventTypes), nil
	}
	types := make([]runstore.EventType, 0, len(names))
	for _, name := range names {
		t := runstore.EventType(name)
		if !slices.Contains(runEventTypes, t) {
			return nil, mcpevents.InvalidParams("types: %q is not a run event type; use %s", name, runEventTypesText())
		}
		types = append(types, t)
	}
	return types, nil
}

// runEventOccurrence is a run event as an MCP event.
func runEventOccurrence(e runstore.Event) (api.MCPEventOccurrence, error) {
	at := e.At.UTC().Format(time.RFC3339Nano)
	var details struct {
		Error  string `json:"error"`
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(e.Data, &details)
	data, err := json.Marshal(runEventData{
		RunID: e.RunID, Workflow: e.Workflow, Namespace: e.Namespace, Subject: e.Subject, ParentID: e.ParentID,
		Type: string(e.Type), Status: string(runEventStatus[e.Type]), At: at, Error: details.Error, Reason: details.Reason,
	})
	if err != nil {
		return api.MCPEventOccurrence{}, fmt.Errorf("failed to encode run event %d: %w", e.Seq, err)
	}
	cursor := e.Position().String()
	return api.MCPEventOccurrence{
		EventID: fmt.Sprint(e.Seq), Name: RunEventName, Timestamp: at, Data: data, Cursor: &cursor,
	}, nil
}

func runEventTypesText() string {
	names := make([]string, len(runEventTypes))
	for i, t := range runEventTypes {
		names[i] = string(t)
	}
	return strings.Join(names, ", ")
}

// runEventType is the descriptor of core_workflow_run.
func runEventType() api.MCPEventType {
	return api.MCPEventType{
		Name: RunEventName,
		Description: "A Workflow run started, waited, resumed, completed, failed, was cancelled or was held by a concurrency limit. " +
			"Covers the runs core_workflow_run_list shows you; the cursor is the position after an event, null starts from now.",
		Delivery:      []string{api.MCPEventDeliveryPoll, api.MCPEventDeliveryPush},
		InputSchema:   json.RawMessage(runEventInputSchema),
		PayloadSchema: json.RawMessage(runEventPayloadSchema),
	}
}

// runEventInputSchema is the JSON Schema of the subscription arguments.
const runEventInputSchema = `{
	"type": "object",
	"additionalProperties": false,
	"properties": {
		"workflow": {"type": "string", "description": "Only the runs of this Workflow"},
		"namespace": {"type": "string", "description": "Only the runs in this namespace"},
		"subject": {"type": "string", "description": "Only the runs about this subject (exact match)"},
		"types": {
			"type": "array",
			"description": "Only these events; every one when empty",
			"items": {"type": "string", "enum": ["started", "waiting", "resumed", "completed", "failed", "cancelled", "held"]}
		}
	}
}`

const runEventPayloadSchema = `{
	"type": "object",
	"required": ["runId", "workflow", "namespace", "type", "status", "at"],
	"properties": {
		"runId": {"type": "string", "description": "The run's ID (core_workflow_run_get)"},
		"workflow": {"type": "string"},
		"namespace": {"type": "string"},
		"subject": {"type": "string", "description": "What the run is about, when it has a subject"},
		"parentId": {"type": "string", "description": "The run that started this one, when one did"},
		"type": {"type": "string", "enum": ["started", "waiting", "resumed", "completed", "failed", "cancelled", "held"]},
		"status": {"type": "string", "description": "The run's status after the event", "enum": ["queued", "running", "waiting", "completed", "failed", "cancelled"]},
		"at": {"type": "string", "format": "date-time"},
		"error": {"type": "string", "description": "Why the run failed, on a failed event"},
		"reason": {"type": "string", "description": "Which concurrency limit holds the run, on a held event"}
	}
}`
