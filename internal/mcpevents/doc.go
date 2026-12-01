// Package mcpevents implements the MCP events extension (SEP-3415,
// io.modelcontextprotocol/events) on top of mcp-go, which does not know it:
// the client side, which sends events/list, events/poll and events/stream on
// an mcp-go transport and demultiplexes the stream notifications, and the
// server side, an HTTP handler in front of mcp-go's Streamable HTTP server
// that answers events/* itself.
//
// The wire types live in internal/api (api.MCPEventType and its siblings),
// so the service locator can name them. The package holds protocol mechanics
// only: who may see which event, and where an event comes from, is the
// caller's (the aggregator relays the events of the servers behind it, the
// scenario harness's mock servers serve scripted ones).
//
// Only protocol revision 2026-07-28 and later carry the extension. Webhook
// delivery (events/subscribe) is not implemented in either direction: the
// server answers it Unsupported.
package mcpevents
