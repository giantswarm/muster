package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

const eventsExtension = "io.modelcontextprotocol/events"

// PollEvents performs the SEP-3415 method on the negotiated connection.
// String IDs are disjoint from the SDK's numeric request IDs.
func (b *baseMCPClient) PollEvents(ctx context.Context, name string, args map[string]any, cursor string) (map[string]any, error) {
	return withSessionRecovery(b, ctx, func(ctx context.Context) (map[string]any, error) {
		b.mu.RLock()
		defer b.mu.RUnlock()
		if err := b.checkConnected(); err != nil {
			return nil, err
		}
		if _, ok := b.serverCapabilities.Extensions[eventsExtension]; !ok {
			return nil, errors.New("server does not advertise the MCP events extension")
		}
		c, ok := b.client.(interface{ GetTransport() transport.Interface })
		if !ok {
			return nil, errors.New("MCP client does not expose its events transport")
		}
		var from any
		if cursor != "" {
			from = cursor
		}
		params := map[string]any{"name": name, "arguments": args, "cursor": from}
		method := "events/poll"
		headers := http.Header{}
		if mcp.RequiresStandardHeaders(b.negotiatedProtocolVersion) {
			headers.Set(mcp.HeaderMethod, method)
			params["_meta"] = map[string]any{
				mcp.MetaKeyProtocolVersion:    b.negotiatedProtocolVersion,
				mcp.MetaKeyClientInfo:         mcp.Implementation{Name: clientName, Version: clientVersion},
				mcp.MetaKeyClientCapabilities: mcp.ClientCapabilities{Extensions: map[string]any{eventsExtension: map[string]any{}}},
			}
		}
		res, err := c.GetTransport().SendRequest(ctx, transport.JSONRPCRequest{JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(uuid.NewString()), Method: method, Params: params, Header: headers})
		if err != nil {
			return nil, err
		}
		if res.Error != nil {
			return nil, res.Error.AsError()
		}
		var result map[string]any
		if err := json.Unmarshal(res.Result, &result); err != nil {
			return nil, err
		}
		return result, nil
	})
}
