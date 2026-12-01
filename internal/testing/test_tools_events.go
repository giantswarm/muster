package testing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/mcpevents"
	"github.com/giantswarm/muster/v5/internal/testing/mock"
)

const (
	// TestToolEvents sends one request of the MCP events extension
	// (SEP-3415) to muster as the current user: method events/list,
	// events/poll, events/subscribe, events/unsubscribe with params as
	// given, answered with the result (a refusal fails the step with its
	// message and code); or events/stream, held open until it delivered
	// `events` occurrences and `heartbeats` heartbeats (default: one event)
	// or the server ended it, at most `wait` (default 20s), answered with
	// what it delivered: active (each notifications/events/active), events,
	// heartbeats (their count), cursor (the last one) and terminated (the
	// error of notifications/events/terminated). `emit` ({server, event,
	// occurrences}) makes a mock server's events happen once the stream is
	// confirmed; `then` ([{tool, args}]) calls tools in order once it is
	// confirmed, muster's as the current user and test tools as a step
	// would, and fails the step when a call cannot be made (a tool's error
	// result does not).
	TestToolEvents = "test_events"
	// TestToolEmitMockEvents appends occurrences to an event type of a mock
	// MCP server while it runs: {server, event, occurrences: [{id, data,
	// timestamp}]}.
	TestToolEmitMockEvents = "test_emit_mock_events"
)

// eventsCaller is a test client that sends events requests itself.
type eventsCaller interface {
	eventsConn() (mcpevents.Conn, *mcpevents.Router, error)
}

// eventsConn returns the connection events requests go out on, routing the
// stream notifications of its client to the router.
func (c *mcpTestClient) eventsConn() (mcpevents.Conn, *mcpevents.Router, error) {
	mc, ok := c.client.(*client.Client)
	if !ok || c.initResult == nil {
		return mcpevents.Conn{}, nil, errors.New("the test client is not connected")
	}
	c.eventsMu.Lock()
	if c.eventsWiredFor != mc {
		c.eventsWiredFor = mc
		router := &c.eventStreams
		mc.OnNotification(func(n mcp.JSONRPCNotification) { router.Route(n) })
	}
	c.eventsMu.Unlock()
	return mcpevents.Conn{
		Transport:       mc.GetTransport(),
		ProtocolVersion: c.initResult.ProtocolVersion,
		ClientInfo:      mcp.Implementation{Name: "muster-test-client", Version: "1.0.0"},
		StreamableHTTP:  true,
	}, &c.eventStreams, nil
}

// handleEvents runs test_events.
func (h *TestToolsHandler) handleEvents(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	caller, ok := h.GetCurrentClient().(eventsCaller)
	if !ok {
		return nil, errors.New("the current client cannot send events requests")
	}
	conn, router, err := caller.eventsConn()
	if err != nil {
		return nil, err
	}
	method, _ := args["method"].(string)
	params, _ := args["params"].(map[string]interface{})
	if params == nil {
		params = map[string]interface{}{}
	}
	switch method {
	case mcpevents.MethodList:
		cursor, _ := params["cursor"].(string)
		return answerOf(mcpevents.List(ctx, conn, cursor))
	case mcpevents.MethodPoll:
		var req api.MCPEventPollRequest
		if err := remarshal(params, &req); err != nil {
			return nil, err
		}
		return answerOf(mcpevents.Poll(ctx, conn, req, nil))
	case mcpevents.MethodStream:
		return h.streamEvents(ctx, conn, router, params, args)
	case mcpevents.MethodSubscribe, mcpevents.MethodUnsubscribe:
		return answerOf(mcpevents.Send(ctx, conn, method, params))
	default:
		return nil, fmt.Errorf("method must be one of events/list, events/poll, events/stream, events/subscribe, events/unsubscribe; got %q", method)
	}
}

// answerOf is a request's result as the step sees it, or its refusal with
// code and data.
func answerOf(result any, err error) (interface{}, error) {
	if err != nil {
		if e, ok := api.AsMCPEventError(err); ok {
			data, _ := json.Marshal(e.Data)
			return nil, fmt.Errorf("%s (code %d, data %s)", e.Message, e.Code, data)
		}
		return nil, err
	}
	var out map[string]interface{}
	return out, remarshal(result, &out)
}

func remarshal(in, out any) error {
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

// streamEvents holds an events/stream open until it delivered what the step
// waits for.
func (h *TestToolsHandler) streamEvents(ctx context.Context, conn mcpevents.Conn, router *mcpevents.Router, params, args map[string]interface{}) (interface{}, error) {
	var req api.MCPEventStreamRequest
	if err := remarshal(params, &req); err != nil {
		return nil, err
	}
	wait := 20 * time.Second
	if s, ok := args["wait"].(string); ok && s != "" {
		d, err := time.ParseDuration(s)
		if err != nil {
			return nil, fmt.Errorf("wait: %w", err)
		}
		wait = d
	}
	sink := &collectingSink{wantEvents: 1, done: make(chan struct{})}
	if n, ok := intArg(args, "events"); ok {
		sink.wantEvents = n
	}
	if n, ok := intArg(args, "heartbeats"); ok {
		sink.wantHeartbeats = n
	}
	if emit, ok := args["emit"].(map[string]interface{}); ok {
		sink.onActive = func() error { return h.emitMockEvents(emit) }
	}
	streamCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var thenDone chan error
	if then, ok := args["then"].([]interface{}); ok && len(then) > 0 {
		if sink.onActive != nil {
			return nil, errors.New("emit and then cannot be combined: emit with test_emit_mock_events in then")
		}
		thenDone = make(chan error, 1)
		// The calls go out while the stream is read, so the stream's
		// notifications are not held up behind their answers, and outlive
		// a stream that has what it waits for before they are answered.
		sink.onActive = func() error {
			go func() { thenDone <- h.callThen(ctx, then) }()
			return nil
		}
	}
	go func() {
		select {
		case <-sink.done:
			cancel()
		case <-streamCtx.Done():
		}
	}()
	err := mcpevents.Stream(streamCtx, conn, router, req, nil, sink, mcpevents.StreamOptions{ActivationTimeout: wait})
	result := sink.result()
	if thenDone != nil && sink.wasActive() {
		if thenErr := <-thenDone; thenErr != nil {
			return nil, fmt.Errorf("then: %w (the stream delivered %d events)", thenErr, len(result["events"].([]api.MCPEventOccurrence)))
		}
	}
	var terminated *api.MCPEventError
	switch {
	case sink.met():
	case errors.As(err, &terminated) && len(sink.active) > 0:
		result["terminated"] = terminated
	case err != nil:
		return answerOf(nil, fmt.Errorf("the stream delivered %d events and %d heartbeats, then: %w", len(sink.events), sink.heartbeats, err))
	default:
		return nil, fmt.Errorf("the stream ended after %d events and %d heartbeats", len(sink.events), sink.heartbeats)
	}
	var out map[string]interface{}
	return out, remarshal(result, &out)
}

// collectingSink records what a stream delivers and tells when the step
// has what it waits for.
type collectingSink struct {
	mu                         sync.Mutex
	wantEvents, wantHeartbeats int
	onActive                   func() error
	active                     []api.MCPEventStreamActive
	events                     []api.MCPEventOccurrence
	heartbeats                 int
	cursor                     *string
	done                       chan struct{}
	closed                     bool
}

func (s *collectingSink) Active(a api.MCPEventStreamActive) error {
	s.mu.Lock()
	first := len(s.active) == 0
	s.active = append(s.active, a)
	s.cursor = a.Cursor
	s.check()
	s.mu.Unlock()
	if first && s.onActive != nil {
		return s.onActive()
	}
	return nil
}

func (s *collectingSink) Event(o api.MCPEventOccurrence) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, o)
	s.cursor = o.Cursor
	s.check()
	return nil
}

func (s *collectingSink) Heartbeat(cursor *string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heartbeats++
	s.cursor = cursor
	s.check()
	return nil
}

func (s *collectingSink) Error(api.MCPEventError) error { return nil }

// check closes done once the step has what it waits for. Caller holds mu.
func (s *collectingSink) check() {
	if !s.closed && len(s.events) >= s.wantEvents && s.heartbeats >= s.wantHeartbeats {
		s.closed = true
		close(s.done)
	}
}

func (s *collectingSink) wasActive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.active) > 0
}

func (s *collectingSink) met() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *collectingSink) result() map[string]interface{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return map[string]interface{}{
		"active":     s.active,
		"events":     s.events,
		"heartbeats": s.heartbeats,
		"cursor":     s.cursor,
	}
}

// callThen makes the calls of a stream step's then, in order: a test tool
// as a step would, any other tool through muster as the current user.
func (h *TestToolsHandler) callThen(ctx context.Context, calls []interface{}) error {
	for i, raw := range calls {
		call, ok := raw.(map[string]interface{})
		tool, _ := call["tool"].(string)
		if !ok || tool == "" {
			return fmt.Errorf("then[%d] needs a tool", i)
		}
		args, _ := call["args"].(map[string]interface{})
		if args == nil {
			args = map[string]interface{}{}
		}
		var err error
		if IsTestTool(tool) {
			_, err = h.HandleTestTool(ctx, tool, args)
		} else {
			_, err = h.GetCurrentClient().CallTool(ctx, tool, args)
		}
		if err != nil {
			return fmt.Errorf("then[%d] %s: %w", i, tool, err)
		}
	}
	return nil
}

// handleEmitMockEvents runs test_emit_mock_events.
func (h *TestToolsHandler) handleEmitMockEvents(_ context.Context, args map[string]interface{}) (interface{}, error) {
	if err := h.emitMockEvents(args); err != nil {
		return nil, err
	}
	return map[string]interface{}{api.FieldSuccess: true}, nil
}

// emitMockEvents makes events of a mock server's event type happen.
func (h *TestToolsHandler) emitMockEvents(args map[string]interface{}) error {
	serverName, _ := args["server"].(string)
	event, _ := args["event"].(string)
	if serverName == "" || event == "" {
		return errors.New("server and event are required")
	}
	var occurrences []mock.EventOccurrenceConfig
	if err := remarshal(args["occurrences"], &occurrences); err != nil {
		return fmt.Errorf("occurrences: %w", err)
	}
	srv, err := h.lookupMockServer(serverName)
	if err != nil {
		return err
	}
	emitter, ok := srv.(interface {
		EmitEvents(string, []mock.EventOccurrenceConfig) error
	})
	if !ok {
		return fmt.Errorf("mock server %s serves no events", serverName)
	}
	return emitter.EmitEvents(event, occurrences)
}
