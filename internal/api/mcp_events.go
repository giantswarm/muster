package api

import (
	"encoding/json"
	"errors"
	"fmt"
)

// The MCP events extension (SEP-3415, io.modelcontextprotocol/events) on the
// wire: what muster sends and receives as a client of the servers behind it
// and serves to its own clients. These are MCP events, distinct from the
// Kubernetes-style events of EventManagerHandler.

// MCPEventsExtension is the extension identifier a server lists under
// capabilities.extensions when it serves events/*.
const MCPEventsExtension = "io.modelcontextprotocol/events"

// The delivery modes an event type advertises.
const (
	MCPEventDeliveryPoll    = "poll"
	MCPEventDeliveryPush    = "push"
	MCPEventDeliveryWebhook = "webhook"
)

// The JSON-RPC error codes the extension defines, next to the standard
// InvalidParams (-32602).
const (
	MCPEventsNotFound              = -32023
	MCPEventsForbidden             = -32024
	MCPEventsResourceExhausted     = -32025
	MCPEventsUnsupported           = -32026
	MCPEventsCallbackEndpointError = -32027
)

// MCPEventType is one entry of an events/list result: an event type a client
// may subscribe to with (name, arguments).
type MCPEventType struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Delivery is a non-empty subset of poll, push and webhook.
	Delivery []string `json:"delivery"`
	// InputSchema is the JSON Schema of the subscription arguments; a
	// property may carry an x-mcp-header annotation.
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
	// PayloadSchema is the JSON Schema of an occurrence's data.
	PayloadSchema json.RawMessage `json:"payloadSchema,omitempty"`
	Meta          map[string]any  `json:"_meta,omitempty"`
}

// Delivers reports whether the event type offers the delivery mode.
func (t MCPEventType) Delivers(mode string) bool {
	for _, m := range t.Delivery {
		if m == mode {
			return true
		}
	}
	return false
}

// MCPEventList is the result of one events/list page.
type MCPEventList struct {
	Events     []MCPEventType `json:"events"`
	NextCursor string         `json:"nextCursor,omitempty"`
}

// MCPEventOccurrence is one event: an entry of a poll result's events, the
// params of notifications/events/event.
type MCPEventOccurrence struct {
	EventID   string `json:"eventId"`
	Name      string `json:"name"`
	Timestamp string `json:"timestamp"`
	// Data is the payload, passed on unchanged.
	Data json.RawMessage `json:"data"`
	// Cursor is the subscription's position after the event: push only, nil
	// for an event type without replay.
	Cursor *string        `json:"cursor,omitempty"`
	Meta   map[string]any `json:"_meta,omitempty"`
}

// MCPEventPollRequest is the params of events/poll. A nil Cursor starts from
// now.
type MCPEventPollRequest struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments,omitempty"`
	Cursor    *string        `json:"cursor"`
	MaxAgeMs  *int64         `json:"maxAgeMs,omitempty"`
	MaxEvents *int           `json:"maxEvents,omitempty"`
}

// MCPEventPollResult is the result of events/poll.
type MCPEventPollResult struct {
	Events []MCPEventOccurrence `json:"events"`
	// Cursor is where the next poll continues, nil for an event type
	// without replay.
	Cursor    *string `json:"cursor"`
	Truncated bool    `json:"truncated"`
	HasMore   bool    `json:"hasMore"`
	// NextPollMs is the server's recommended wait before the next poll.
	NextPollMs *int64         `json:"nextPollMs,omitempty"`
	Meta       map[string]any `json:"_meta,omitempty"`
}

// MCPEventStreamRequest is the params of events/stream.
type MCPEventStreamRequest struct {
	Name        string         `json:"name"`
	Arguments   map[string]any `json:"arguments,omitempty"`
	Cursor      *string        `json:"cursor"`
	MaxAgeMs    *int64         `json:"maxAgeMs,omitempty"`
	HeartbeatMs *int64         `json:"heartbeatMs,omitempty"`
}

// MCPEventStreamActive is the params of notifications/events/active: the
// stream is open (first), or restarted after a gap (Truncated).
type MCPEventStreamActive struct {
	Cursor    *string `json:"cursor"`
	Truncated bool    `json:"truncated"`
	// HeartbeatMs is the granted heartbeat interval.
	HeartbeatMs int64 `json:"heartbeatMs"`
}

// MCPEventError is an error of the extension: a JSON-RPC error answer, the
// error of notifications/events/error and notifications/events/terminated.
type MCPEventError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// Error implements error.
func (e *MCPEventError) Error() string {
	return fmt.Sprintf("%s (%d)", e.Message, e.Code)
}

// NewMCPEventError returns an MCPEventError.
func NewMCPEventError(code int, message string, data any) *MCPEventError {
	return &MCPEventError{Code: code, Message: message, Data: data}
}

// AsMCPEventError returns the MCPEventError err wraps.
func AsMCPEventError(err error) (*MCPEventError, bool) {
	var e *MCPEventError
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}

// MCPEventStreamSink receives what an events/stream delivers, in order.
// Active comes first. A method that fails means the stream's reader is gone:
// the stream ends.
type MCPEventStreamSink interface {
	// Active confirms the subscription, or restarts it after a gap.
	Active(MCPEventStreamActive) error
	// Event delivers an occurrence.
	Event(MCPEventOccurrence) error
	// Heartbeat advances the cursor while nothing happens.
	Heartbeat(cursor *string) error
	// Error reports a recoverable failure; the stream stays open.
	Error(MCPEventError) error
}
