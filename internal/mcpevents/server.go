package mcpevents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
)

// Service answers the events/* requests a server serves. Its methods run
// with the request's context (Options.ContextFunc) and answer an
// *api.MCPEventError for a refusal the client acts on (NotFound, Forbidden,
// InvalidParams, Unsupported); any other error is an internal error.
type Service interface {
	ListEvents(ctx context.Context, cursor string) (*api.MCPEventList, error)
	PollEvents(ctx context.Context, req api.MCPEventPollRequest) (*api.MCPEventPollResult, error)
	// StreamEvents serves one events/stream until it ends: nil closes the
	// stream gracefully, an error before the sink's Active is the request's
	// error answer, one after it ends the stream with
	// notifications/events/terminated. It returns when ctx ends.
	StreamEvents(ctx context.Context, req api.MCPEventStreamRequest, sink api.MCPEventStreamSink) error
}

// Describer is a Service that knows the input schema of an event type
// without asking anyone: the handler checks the request's Mcp-Param-*
// headers against it.
type Describer interface {
	DescribeEvent(ctx context.Context, name string) (*api.MCPEventType, bool)
}

// Options configure the handler.
type Options struct {
	// ContextFunc derives a request's context, as the Streamable HTTP
	// server's context func does for the requests it serves.
	ContextFunc func(context.Context, *http.Request) context.Context
	// MaxBodyBytes bounds the body read to recognise an events request;
	// a larger body goes to the next handler unread. Zero is 4 MiB.
	MaxBodyBytes int64
	// Clock runs stream heartbeats; nil is the process clock.
	Clock clock.Clock
	// Heartbeat bounds the heartbeat interval granted on a stream.
	Heartbeat HeartbeatBounds
}

// HeartbeatBounds is what a server grants for a stream's heartbeat: the
// client's suggestion within [Min, Max], Default without one.
type HeartbeatBounds struct {
	Min, Max, Default time.Duration
}

// DefaultHeartbeat are the bounds a zero HeartbeatBounds stands for: 30s as
// the extension recommends, at least 1s, at most 60s (below the idle
// timeouts common to load balancers and proxies).
var DefaultHeartbeat = HeartbeatBounds{Min: time.Second, Max: time.Minute, Default: 30 * time.Second}

// Grant is the interval granted for a suggestion in milliseconds (nil: none).
func (b HeartbeatBounds) Grant(suggested *int64) time.Duration {
	if b == (HeartbeatBounds{}) {
		b = DefaultHeartbeat
	}
	if suggested == nil || *suggested <= 0 {
		return b.Default
	}
	return min(max(time.Duration(*suggested)*time.Millisecond, b.Min), b.Max)
}

const defaultMaxBodyBytes = 4 << 20

// Handler serves the events/* requests of protocol revision 2026-07-28 and
// later in front of next, an MCP Streamable HTTP handler that does not know
// them: events/list and events/poll as JSON, events/stream as an SSE
// response, events/subscribe and events/unsubscribe answered Unsupported
// (webhook delivery). Everything else, including events/* of an earlier
// revision, goes to next unchanged.
func Handler(next http.Handler, svc Service, opts Options) http.Handler {
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = defaultMaxBodyBytes
	}
	if opts.Clock == nil {
		opts.Clock = clock.Process()
	}
	return &handler{next: next, svc: svc, opts: opts}
}

type handler struct {
	next http.Handler
	svc  Service
	opts Options
}

// envelope is the part of a JSON-RPC message the handler routes on.
type envelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// requestParams is the part of an events request's params every method
// shares.
type requestParams struct {
	Name string `json:"name"`
	Meta struct {
		ProtocolVersion string `json:"io.modelcontextprotocol/protocolVersion"`
	} `json:"_meta"`
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.Body == nil {
		h.next.ServeHTTP(w, r)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, h.opts.MaxBodyBytes+1))
	r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), r.Body))
	if err != nil || int64(len(body)) > h.opts.MaxBodyBytes {
		h.next.ServeHTTP(w, r)
		return
	}
	msg, ok := eventsRequestOf(body)
	if !ok {
		h.next.ServeHTTP(w, r)
		return
	}
	var params requestParams
	if len(msg.Params) > 0 && json.Unmarshal(msg.Params, &params) != nil {
		writeError(w, msg.ID, api.NewMCPEventError(mcp.INVALID_PARAMS, "params must be an object", nil))
		return
	}
	version := params.Meta.ProtocolVersion
	if !mcp.IsModernProtocol(version) || !mcp.IsValidProtocolVersion(version) {
		// The extension is defined from 2026-07-28 on; the next handler
		// answers an earlier revision (Method not found) and an unknown one.
		h.next.ServeHTTP(w, r)
		return
	}
	if err := checkHeaders(r.Header, version, msg.Method, params.Name); err != nil {
		writeError(w, msg.ID, err)
		return
	}
	ctx := r.Context()
	if h.opts.ContextFunc != nil {
		ctx = h.opts.ContextFunc(ctx, r)
	}
	switch msg.Method {
	case MethodList:
		var p struct {
			Cursor string `json:"cursor"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		result, err := h.svc.ListEvents(ctx, p.Cursor)
		if result != nil && result.Events == nil {
			result.Events = []api.MCPEventType{}
		}
		writeAnswer(w, msg.ID, result, err)
	case MethodPoll:
		var req api.MCPEventPollRequest
		if err := h.decode(ctx, r, msg.Params, &req, params.Name); err != nil {
			writeError(w, msg.ID, err)
			return
		}
		result, err := h.svc.PollEvents(ctx, req)
		if result != nil {
			result = pollAnswer(*result)
		}
		writeAnswer(w, msg.ID, result, err)
	case MethodStream:
		var req api.MCPEventStreamRequest
		if err := h.decode(ctx, r, msg.Params, &req, params.Name); err != nil {
			writeError(w, msg.ID, err)
			return
		}
		h.serveStream(ctx, w, msg.ID, req)
	case MethodSubscribe, MethodUnsubscribe:
		writeError(w, msg.ID, api.NewMCPEventError(api.MCPEventsUnsupported,
			"webhook delivery is not supported: subscribe with events/poll or events/stream",
			map[string]any{"feature": "deliveryMode", "value": api.MCPEventDeliveryWebhook}))
	default:
		writeError(w, msg.ID, api.NewMCPEventError(mcp.METHOD_NOT_FOUND, "Method "+msg.Method+" not found", nil))
	}
}

// eventsRequestOf reads a body as an events request: a JSON-RPC request,
// not a notification, whose method is events/*.
func eventsRequestOf(body []byte) (envelope, bool) {
	var msg envelope
	// Most requests are not events requests: they are passed on without
	// being decoded twice.
	if !bytes.Contains(body, []byte(`"events/`)) || json.Unmarshal(body, &msg) != nil {
		return msg, false
	}
	isRequest := len(msg.ID) > 0 && string(msg.ID) != "null"
	return msg, isRequest && msg.JSONRPC == mcp.JSONRPC_VERSION && strings.HasPrefix(msg.Method, "events/")
}

// decode reads the params of a request naming an event type, and checks
// its Mcp-Param-* headers when the service knows the event type's schema.
func (h *handler) decode(ctx context.Context, r *http.Request, raw json.RawMessage, v any, name string) error {
	if err := json.Unmarshal(raw, v); err != nil {
		return api.NewMCPEventError(mcp.INVALID_PARAMS, "invalid params: "+err.Error(), nil)
	}
	if name == "" {
		return api.NewMCPEventError(mcp.INVALID_PARAMS, "params.name is required", nil)
	}
	describer, ok := h.svc.(Describer)
	if !ok {
		return nil
	}
	et, ok := describer.DescribeEvent(ctx, name)
	if !ok {
		return nil
	}
	lookup := func(header string) (string, bool) {
		values, present := r.Header[http.CanonicalHeaderKey(header)]
		if !present || len(values) == 0 {
			return "", false
		}
		return values[0], true
	}
	if err := mcp.ValidateParamHeadersLookup(lookup, schemaTool(*et), raw); err != nil {
		return api.NewMCPEventError(mcp.HEADER_MISMATCH, err.Error(), nil)
	}
	return nil
}

// checkHeaders applies the Streamable HTTP rules of 2026-07-28 to an events
// request: the protocol version in the header and in _meta agree, Mcp-Method
// is the method and Mcp-Name the event name (Base64 sentinel decoded).
func checkHeaders(header http.Header, version, method, name string) error {
	mismatch := func(reason string) error { return api.NewMCPEventError(mcp.HEADER_MISMATCH, reason, nil) }
	if header.Get(mcp.HeaderLastEventID) != "" {
		return mismatch("Last-Event-ID is not supported: streams are not resumable")
	}
	if got := header.Get(mcp.HeaderProtocolVersion); got != version {
		return mismatch(mcp.HeaderProtocolVersion + " header " + got + " does not match " + mcp.MetaKeyProtocolVersion + " " + version)
	}
	if got := header.Get(mcp.HeaderMethod); got != method {
		return mismatch(mcp.HeaderMethod + " header " + got + " does not match method " + method)
	}
	if method == MethodList {
		return nil
	}
	got, ok := mcp.DecodeHeaderValue(header.Get(mcp.HeaderName))
	if !ok || got != name {
		return mismatch(mcp.HeaderName + " header does not match params.name")
	}
	return nil
}

// pollAnswer leaves out of a poll result what only push carries: an
// occurrence's cursor.
func pollAnswer(result api.MCPEventPollResult) *api.MCPEventPollResult {
	events := make([]api.MCPEventOccurrence, len(result.Events))
	for i, o := range result.Events {
		o.Cursor = nil
		events[i] = o
	}
	result.Events = events
	return &result
}

// writeAnswer writes a request's result, or its error.
func writeAnswer(w http.ResponseWriter, id json.RawMessage, result any, err error) {
	if err != nil {
		writeError(w, id, err)
		return
	}
	raw, err := completeResult(result, nil)
	if err != nil {
		writeError(w, id, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": mcp.JSONRPC_VERSION, "id": id, "result": raw})
}

// completeResult adds resultType "complete", which every result of the
// extension carries, and the _meta entries to result.
func completeResult(result any, meta map[string]any) (json.RawMessage, error) {
	fields := map[string]json.RawMessage{}
	if result != nil {
		raw, err := json.Marshal(result)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
		if fields == nil {
			fields = map[string]json.RawMessage{}
		}
	}
	fields["resultType"] = json.RawMessage(`"complete"`)
	if meta != nil {
		raw, err := json.Marshal(meta)
		if err != nil {
			return nil, err
		}
		fields["_meta"] = raw
	}
	return json.Marshal(fields)
}

// writeError writes a JSON-RPC error answer with the HTTP status 2026-07-28
// maps its code to.
func writeError(w http.ResponseWriter, id json.RawMessage, err error) {
	e := errorOf(err)
	status := http.StatusOK
	switch e.Code {
	case mcp.METHOD_NOT_FOUND:
		status = http.StatusNotFound
	case mcp.HEADER_MISMATCH, mcp.INVALID_REQUEST, mcp.INVALID_PARAMS, mcp.PARSE_ERROR:
		status = http.StatusBadRequest
	}
	writeJSON(w, status, map[string]any{"jsonrpc": mcp.JSONRPC_VERSION, "id": id, "error": e})
}

// errorOf is the JSON-RPC error a service error answers: its own code, else
// an internal error.
func errorOf(err error) *api.MCPEventError {
	if e, ok := api.AsMCPEventError(err); ok {
		return e
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return api.NewMCPEventError(mcp.INTERNAL_ERROR, "the request timed out", nil)
	}
	return api.NewMCPEventError(mcp.INTERNAL_ERROR, err.Error(), nil)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
