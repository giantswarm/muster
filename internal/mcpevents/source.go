package mcpevents

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
)

// What muster's own event sources (api.MCPEventSource) share: how they read
// a poll's arguments and bounds, and refuse a subscription.

// Bounds of a poll's maxEvents for muster's own event types.
const (
	DefaultMaxEvents = 100
	MaxMaxEvents     = 500
)

// InvalidParams is the refusal of a subscription whose arguments or cursor
// are wrong: it ends a stream, and a poller fixes the subscription instead
// of retrying it.
func InvalidParams(format string, args ...any) error {
	return api.NewMCPEventError(mcp.INVALID_PARAMS, fmt.Sprintf(format, args...), nil)
}

// DecodeArguments decodes a subscription's arguments into v, a pointer to a
// struct whose JSON fields are the event type's arguments; an argument it
// does not name, or of the wrong type, is InvalidParams.
func DecodeArguments(args map[string]any, v any) error {
	raw, err := json.Marshal(args)
	if err != nil {
		return InvalidParams("invalid arguments: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return InvalidParams("invalid arguments: %v", err)
	}
	return nil
}

// MaxEvents is how many events a poll answers at most: the request's
// maxEvents within [1, MaxMaxEvents], DefaultMaxEvents without one.
func MaxEvents(req api.MCPEventPollRequest) int {
	if req.MaxEvents == nil || *req.MaxEvents <= 0 {
		return DefaultMaxEvents
	}
	return min(*req.MaxEvents, MaxMaxEvents)
}

// ReplaySince is the oldest instant a poll replays events from: now less
// the request's maxAgeMs, zero without one.
func ReplaySince(req api.MCPEventPollRequest, now time.Time) time.Time {
	if req.MaxAgeMs == nil || *req.MaxAgeMs <= 0 {
		return time.Time{}
	}
	return now.Add(-time.Duration(*req.MaxAgeMs) * time.Millisecond)
}

// Millis is d in whole milliseconds, as nextPollMs carries it.
func Millis(d time.Duration) *int64 {
	ms := d.Milliseconds()
	return &ms
}
