package mock

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/mcpevents"
)

// EventConfig declares an MCP event type (SEP-3415) a mock server serves
// over events/poll and events/stream, with the occurrences it holds. The
// occurrence at position n (from 0) is followed by the cursor "c<n+1>"; "c0"
// is the start of the history. A poll with a null cursor starts from now: it
// returns the cursor after the last occurrence and no events.
type EventConfig struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description,omitempty"`
	// Delivery is the modes the type advertises; default poll and push.
	// webhook may be listed, and is never served.
	Delivery      []string               `yaml:"delivery,omitempty"`
	InputSchema   map[string]interface{} `yaml:"input_schema,omitempty"`
	PayloadSchema map[string]interface{} `yaml:"payload_schema,omitempty"`
	// Occurrences are the events that happened before the server started,
	// oldest first. test_emit_mock_events appends more while it runs.
	Occurrences []EventOccurrenceConfig `yaml:"occurrences,omitempty"`
	// RetainedFrom is the first position the server still holds: a cursor
	// before it resumes there, truncated, the gap of an upstream retention
	// window.
	RetainedFrom int `yaml:"retained_from,omitempty"`
	// NextPollMs is recommended in every poll result; default 1000.
	NextPollMs int64 `yaml:"next_poll_ms,omitempty"`
	// PageSize caps the events of a poll without maxEvents; default 100.
	PageSize int `yaml:"page_size,omitempty"`
}

// EventOccurrenceConfig is one scripted occurrence. A subscription's
// arguments filter: each must equal the data field of the same name.
type EventOccurrenceConfig struct {
	ID string `yaml:"id"`
	// Timestamp defaults to 2026-01-01T00:00:<position>Z.
	Timestamp string                 `yaml:"timestamp,omitempty"`
	Data      map[string]interface{} `yaml:"data"`
}

// mockEvents serves a mock server's event types: mcpevents.Service behind
// its Streamable HTTP handler.
type mockEvents struct {
	mu       sync.Mutex
	types    map[string]*EventConfig
	order    []string
	watchers map[string]map[chan struct{}]struct{}
}

func newMockEvents(configs []EventConfig) *mockEvents {
	m := &mockEvents{types: map[string]*EventConfig{}, watchers: map[string]map[chan struct{}]struct{}{}}
	for i := range configs {
		c := configs[i]
		c.Occurrences = append([]EventOccurrenceConfig(nil), c.Occurrences...)
		m.types[c.Name] = &c
		m.order = append(m.order, c.Name)
	}
	return m
}

// Emit appends occurrences to an event type and wakes its streams.
func (m *mockEvents) Emit(name string, occurrences []EventOccurrenceConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.types[name]
	if !ok {
		return fmt.Errorf("no event type %q", name)
	}
	c.Occurrences = append(c.Occurrences, occurrences...)
	for ch := range m.watchers[name] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	return nil
}

// ListEvents lists every declared event type.
func (m *mockEvents) ListEvents(_ context.Context, _ string) (*api.MCPEventList, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	list := &api.MCPEventList{}
	for _, name := range m.order {
		c := m.types[name]
		et := api.MCPEventType{Name: c.Name, Description: c.Description, Delivery: c.Delivery}
		if len(et.Delivery) == 0 {
			et.Delivery = []string{api.MCPEventDeliveryPoll, api.MCPEventDeliveryPush}
		}
		et.InputSchema = rawSchema(c.InputSchema)
		et.PayloadSchema = rawSchema(c.PayloadSchema)
		list.Events = append(list.Events, et)
	}
	return list, nil
}

func rawSchema(schema map[string]interface{}) json.RawMessage {
	if schema == nil {
		schema = map[string]interface{}{"type": "object"}
	}
	raw, _ := json.Marshal(schema)
	return raw
}

// PollEvents answers from the scripted history.
func (m *mockEvents) PollEvents(_ context.Context, req api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, err := m.serving(req.Name, api.MCPEventDeliveryPoll)
	if err != nil {
		return nil, err
	}
	return c.poll(req)
}

// StreamEvents pushes the scripted history from the cursor, then what
// test_emit_mock_events adds.
func (m *mockEvents) StreamEvents(ctx context.Context, req api.MCPEventStreamRequest, sink api.MCPEventStreamSink) error {
	m.mu.Lock()
	c, err := m.serving(req.Name, api.MCPEventDeliveryPush)
	var interval time.Duration
	if err == nil {
		interval = time.Duration(c.nextPollMs()) * time.Millisecond
	}
	m.mu.Unlock()
	if err != nil {
		return err
	}
	wake := m.watch(ctx, req.Name)
	return mcpevents.PollStream(ctx, req, m.PollEvents, wake, sink, mcpevents.PollStreamOptions{PollInterval: interval})
}

// serving returns the event type of a request for a delivery mode, or the
// extension's refusal. Caller holds mu.
func (m *mockEvents) serving(name, mode string) (*EventConfig, error) {
	c, ok := m.types[name]
	if !ok {
		return nil, api.NewMCPEventError(api.MCPEventsNotFound, "unknown event "+name, map[string]any{"kind": "event"})
	}
	if len(c.Delivery) > 0 && !(api.MCPEventType{Delivery: c.Delivery}).Delivers(mode) {
		return nil, api.NewMCPEventError(api.MCPEventsUnsupported, name+" is not delivered by "+mode,
			map[string]any{"feature": "deliveryMode", "value": mode})
	}
	return c, nil
}

// watch registers a stream to be woken by Emit until ctx ends.
func (m *mockEvents) watch(ctx context.Context, name string) <-chan struct{} {
	ch := make(chan struct{}, 1)
	m.mu.Lock()
	if m.watchers[name] == nil {
		m.watchers[name] = map[chan struct{}]struct{}{}
	}
	m.watchers[name][ch] = struct{}{}
	m.mu.Unlock()
	go func() {
		<-ctx.Done()
		m.mu.Lock()
		delete(m.watchers[name], ch)
		m.mu.Unlock()
	}()
	return ch
}

func (c *EventConfig) nextPollMs() int64 {
	if c.NextPollMs > 0 {
		return c.NextPollMs
	}
	return 1000
}

// poll reads the history from the request's cursor.
func (c *EventConfig) poll(req api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
	head := len(c.Occurrences)
	next := c.nextPollMs()
	result := &api.MCPEventPollResult{Events: []api.MCPEventOccurrence{}, NextPollMs: &next}
	if req.Cursor == nil {
		result.Cursor = cursorAt(head)
		return result, nil
	}
	position, err := strconv.Atoi(strings.TrimPrefix(*req.Cursor, "c"))
	if err != nil || !strings.HasPrefix(*req.Cursor, "c") || position < 0 {
		return nil, api.NewMCPEventError(mcp.INVALID_PARAMS, "unknown cursor "+*req.Cursor, nil)
	}
	if position < c.RetainedFrom {
		position, result.Truncated = c.RetainedFrom, true
	}
	position = min(position, head)
	limit := c.PageSize
	if limit <= 0 {
		limit = 100
	}
	if req.MaxEvents != nil && *req.MaxEvents > 0 {
		limit = *req.MaxEvents
	}
	for ; position < head; position++ {
		o := c.Occurrences[position]
		if !matches(o.Data, req.Arguments) {
			continue
		}
		if len(result.Events) == limit {
			result.HasMore = true
			break
		}
		result.Events = append(result.Events, c.occurrence(position))
	}
	result.Cursor = cursorAt(position)
	if result.HasMore {
		result.Cursor = result.Events[len(result.Events)-1].Cursor
	}
	return result, nil
}

// occurrence is the event at a position, with the cursor after it.
func (c *EventConfig) occurrence(position int) api.MCPEventOccurrence {
	o := c.Occurrences[position]
	timestamp := o.Timestamp
	if timestamp == "" {
		timestamp = time.Date(2026, 1, 1, 0, 0, position, 0, time.UTC).Format(time.RFC3339)
	}
	data, _ := json.Marshal(o.Data)
	if o.Data == nil {
		data = json.RawMessage(`{}`)
	}
	return api.MCPEventOccurrence{EventID: o.ID, Name: c.Name, Timestamp: timestamp, Data: data, Cursor: cursorAt(position + 1)}
}

func cursorAt(position int) *string {
	cursor := "c" + strconv.Itoa(position)
	return &cursor
}

// matches reports whether an occurrence's data has every argument's value.
func matches(data map[string]interface{}, args map[string]any) bool {
	for key, want := range args {
		got, ok := data[key]
		if !ok || !reflect.DeepEqual(normalized(got), normalized(want)) {
			return false
		}
	}
	return true
}

// normalized makes YAML and JSON values comparable (int vs float64).
func normalized(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	_ = json.Unmarshal(raw, &out)
	return out
}
