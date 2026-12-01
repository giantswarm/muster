package mcpevents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// The methods and notifications of the extension.
const (
	MethodList        = "events/list"
	MethodPoll        = "events/poll"
	MethodStream      = "events/stream"
	MethodSubscribe   = "events/subscribe"
	MethodUnsubscribe = "events/unsubscribe"

	NotificationActive      = "notifications/events/active"
	NotificationEvent       = "notifications/events/event"
	NotificationHeartbeat   = "notifications/events/heartbeat"
	NotificationError       = "notifications/events/error"
	NotificationTerminated  = "notifications/events/terminated"
	NotificationListChanged = "notifications/events/list_changed"
)

// maxListPages bounds the pages ListAll follows.
const maxListPages = 100

// Conn is the negotiated connection an events request goes out on.
type Conn struct {
	// Transport carries the request: the mcp-go client's transport.
	Transport transport.Interface
	// ProtocolVersion is the negotiated revision. From 2026-07-28 a request
	// carries the standard headers and its protocol _meta.
	ProtocolVersion string
	// ClientInfo names the client in the request's _meta.
	ClientInfo mcp.Implementation
	// StreamableHTTP marks a Streamable HTTP transport: its requests carry
	// the Mcp-Param-* headers of the event type's x-mcp-header annotations,
	// and an events/stream ends by aborting the request rather than with
	// notifications/cancelled.
	StreamableHTTP bool
}

// Supports reports whether server capabilities declare the extension, and
// whether the server sends notifications/events/list_changed.
func Supports(capabilities mcp.ServerCapabilities) (supported, listChanged bool) {
	settings, ok := capabilities.Extensions[api.MCPEventsExtension]
	if !ok {
		return false, false
	}
	object, _ := settings.(map[string]any)
	changed, _ := object["listChanged"].(bool)
	return true, changed
}

// request builds an events request. eventType, when known, supplies the
// x-mcp-header annotations mirrored into Mcp-Param-* headers.
func (c Conn) request(method string, params map[string]any, eventType *api.MCPEventType) (transport.JSONRPCRequest, error) {
	headers := http.Header{}
	if mcp.RequiresStandardHeaders(c.ProtocolVersion) {
		headers.Set(mcp.HeaderMethod, method)
		if name, ok := params["name"].(string); ok {
			encoded, ok := mcp.EncodeHeaderValue(name)
			if !ok {
				return transport.JSONRPCRequest{}, fmt.Errorf("event name %q cannot be carried in %s", name, mcp.HeaderName)
			}
			headers.Set(mcp.HeaderName, encoded)
		}
		params["_meta"] = map[string]any{
			mcp.MetaKeyProtocolVersion:    c.ProtocolVersion,
			mcp.MetaKeyClientInfo:         c.ClientInfo,
			mcp.MetaKeyClientCapabilities: mcp.ClientCapabilities{Extensions: map[string]any{api.MCPEventsExtension: map[string]any{}}},
		}
		if c.StreamableHTTP && eventType != nil {
			raw, err := json.Marshal(params)
			if err != nil {
				return transport.JSONRPCRequest{}, fmt.Errorf("encode %s params: %w", method, err)
			}
			for name, value := range mcp.GenerateParamHeaders(schemaTool(*eventType), raw) {
				headers.Set(name, value)
			}
		}
	}
	return transport.JSONRPCRequest{
		JSONRPC: mcp.JSONRPC_VERSION,
		// String IDs are disjoint from the numeric IDs mcp-go assigns.
		ID:     mcp.NewRequestId(uuid.NewString()),
		Method: method,
		Params: params,
		Header: headers,
	}, nil
}

// call sends one request and returns its result.
func (c Conn) call(ctx context.Context, method string, params map[string]any, eventType *api.MCPEventType) (json.RawMessage, error) {
	req, err := c.request(method, params, eventType)
	if err != nil {
		return nil, err
	}
	res, err := c.Transport.SendRequest(ctx, req)
	if err != nil {
		return nil, err
	}
	if res.Error != nil {
		return nil, remoteError(res.Error)
	}
	return res.Result, nil
}

// remoteError is the server's JSON-RPC error answer, code, message and data
// kept for relaying.
func remoteError(details *mcp.JSONRPCErrorDetails) error {
	return api.NewMCPEventError(details.Code, details.Message, details.Data)
}

// IsHeaderMismatch reports whether the server refused the request's headers
// (HeaderMismatch, -32020): the client lists the event types again and
// retries with the headers the current inputSchema calls for.
func IsHeaderMismatch(err error) bool {
	e, ok := api.AsMCPEventError(err)
	return (ok && e.Code == mcp.HEADER_MISMATCH) || mcp.IsHeaderMismatch(err)
}

// Send sends any events request with params as given, and returns its
// result: what Poll, List and Stream do not cover (events/subscribe).
func Send(ctx context.Context, c Conn, method string, params map[string]any) (json.RawMessage, error) {
	copied := make(map[string]any, len(params)+1)
	for k, v := range params {
		copied[k] = v
	}
	return c.call(ctx, method, copied, nil)
}

// List sends one events/list; cursor "" asks for the first page.
func List(ctx context.Context, c Conn, cursor string) (*api.MCPEventList, error) {
	params := map[string]any{}
	if cursor != "" {
		params["cursor"] = cursor
	}
	raw, err := c.call(ctx, MethodList, params, nil)
	if err != nil {
		return nil, err
	}
	var page api.MCPEventList
	if err := json.Unmarshal(raw, &page); err != nil {
		return nil, fmt.Errorf("decode %s result: %w", MethodList, err)
	}
	return &page, nil
}

// ListAll follows every events/list page. An event type whose x-mcp-header
// annotations break the transport's rules is left out, as the extension
// requires of a client, with a warning.
func ListAll(ctx context.Context, c Conn) ([]api.MCPEventType, error) {
	var all []api.MCPEventType
	seen := map[string]bool{}
	cursor := ""
	for range maxListPages {
		page, err := List(ctx, c, cursor)
		if err != nil {
			return nil, err
		}
		for _, et := range page.Events {
			if err := ValidateEventType(et); err != nil {
				logging.Warn("MCPEvents", "Event type %q left out: %v", et.Name, err)
				continue
			}
			all = append(all, et)
		}
		if page.NextCursor == "" {
			return all, nil
		}
		if seen[page.NextCursor] {
			return nil, errors.New("events/list repeated a pagination cursor")
		}
		seen[page.NextCursor] = true
		cursor = page.NextCursor
	}
	return nil, fmt.Errorf("events/list returned more than %d pages", maxListPages)
}

// ValidateEventType checks what a client must check of a listed event type:
// a name and its x-mcp-header annotations.
func ValidateEventType(et api.MCPEventType) error {
	if et.Name == "" {
		return errors.New("the event type has no name")
	}
	if len(et.Delivery) == 0 {
		return errors.New("the event type lists no delivery mode")
	}
	return mcp.ValidateParamHeaderAnnotations(schemaTool(et))
}

// schemaTool carries an event type's inputSchema where mcp-go's x-mcp-header
// helpers read a tool's.
func schemaTool(et api.MCPEventType) *mcp.Tool {
	return &mcp.Tool{Name: et.Name, RawInputSchema: et.InputSchema}
}

// Poll sends one events/poll. eventType supplies the Mcp-Param-* headers.
func Poll(ctx context.Context, c Conn, req api.MCPEventPollRequest, eventType *api.MCPEventType) (*api.MCPEventPollResult, error) {
	params := map[string]any{"name": req.Name, "arguments": arguments(req.Arguments), "cursor": cursorParam(req.Cursor)}
	if req.MaxAgeMs != nil {
		params["maxAgeMs"] = *req.MaxAgeMs
	}
	if req.MaxEvents != nil {
		params["maxEvents"] = *req.MaxEvents
	}
	raw, err := c.call(ctx, MethodPoll, params, eventType)
	if err != nil {
		return nil, err
	}
	var result api.MCPEventPollResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("decode %s result: %w", MethodPoll, err)
	}
	return &result, nil
}

// cursorParam is a request's cursor: the string, or null to start from now.
func cursorParam(cursor *string) any {
	if cursor == nil {
		return nil
	}
	return *cursor
}

// arguments sends absent arguments as an empty object.
func arguments(args map[string]any) map[string]any {
	if args == nil {
		return map[string]any{}
	}
	return args
}
