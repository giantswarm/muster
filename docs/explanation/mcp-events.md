# MCP events

muster supports the MCP events extension
([SEP-3415](https://modelcontextprotocol.io/seps/3415-events-extension),
`io.modelcontextprotocol/events`) in both directions. As a client, it lists,
polls and streams the event types of the servers behind it. As a server, it
offers those event types to its own clients, named and filtered per caller the
way their tools are, and relays each request to the server as the caller. A
client subscribes to every server's events through one endpoint and one
sign-in, as it does for tools.

## How it works

### Delivery modes

The extension has three delivery modes, and muster offers two of them:

- **Poll.** The client sends `events/poll` with a cursor.
- **Push.** The client holds an `events/stream` request open.
- **Webhook** (`events/subscribe`) is not offered in either direction. muster
  takes no inbound calls, and the cluster it runs in may have no inbound route.
  muster answers `events/subscribe` and `events/unsubscribe` with
  `Unsupported`, and it never subscribes to a webhook of a server behind it.

### Names and visibility

A server's event type is exposed under the name a tool of the same name on that
server would get: `{musterPrefix}_{serverPrefix}_{event}`. The server prefix is
its `toolPrefix`, or else its name. For example, `email.received` of the server
`mail` becomes `x_mail_email.received`. Family grouping does not apply to
events, because an event type belongs to one server.

A caller sees a server's events exactly when it sees the server, by the rules
its tools follow:

- the caller's view of the servers (Kubernetes RBAC, when muster serves the
  MCPServers of every namespace);
- the toolsets that bound the request (`X-Muster-Toolset`);
- for a server muster reaches as the person, the session's sign-in.

An organization principal sees the events of a server in its namespace that it
holds a `server:<name>` grant for. It sees none of a server that needs a person.

An event of a server the caller cannot see does not exist for it: listing leaves
it out, and polling or streaming it is answered `NotFound`. A server the caller
sees but may not subscribe to, such as a server it has not signed in to, is
answered `Forbidden`.

### Relaying as the caller

muster sends each `events/poll` and `events/stream` to the server as the
caller. It uses the server's shared connection, or, for a server reached as the
person, the session's own connection, the same one its tool calls use. The
subscription's arguments, cursor, `maxAgeMs`, `maxEvents` and `heartbeatMs` go
to the server unchanged. The answer comes back with the events renamed to the
exposed name. The cursor, `truncated`, `hasMore` and `nextPollMs` are the
server's own.

Event payloads (`data`) pass through unchanged, with one limit: mcp-go decodes
the notifications of a server's stream into Go values, so an integer beyond
2^53 in a pushed event reaches the client rounded. A polled event's `data` is
passed on byte for byte. The outbound guard and the
approval gate govern tool calls, not reads of events. An event is not authority
to act: the tool calls an agent makes in response to one go through the usual
checks.

A relayed stream works as follows:

- muster confirms the subscription with the server's
  `notifications/events/active`, under the client's request ID.
- When the client's stream ends, muster ends the server's stream.
- When the server's stream breaks off (a dropped connection, a server that went
  quiet for three heartbeat intervals, or a server that closed it), muster opens
  it again from the last cursor it relayed. It waits 1s before the first
  attempt and doubles the wait up to 30s, plus a random jitter, and starts
  over at 1s after a stream that was confirmed. The client's stream stays open
  and receives heartbeats in the meantime.
- A gap the reopened stream reports reaches the client as a fresh
  `notifications/events/active` with `truncated: true`.
- The server's refusal of the subscription (`NotFound`, `Forbidden`,
  `Unsupported`, `InvalidParams`) ends the client's stream with
  `notifications/events/terminated`. So does the end of the caller's access to
  the server: a sign-out or a lost credential at once, a server the caller no
  longer sees (a RoleBinding gone) within 5 minutes.

### Event types muster keeps

muster lists a shared server's event types together with its tools, whenever
it lists them: at registration, after a reconnect, on the server's tools list
changes, and on every capability poll. It keeps them in the registry. A server
reached as the person is listed through the session's connection on each
`events/list`.

muster does not yet opt in to `notifications/events/list_changed`. That
notification arrives only on a `subscriptions/listen` stream opted in with
`eventsListChanged`, which mcp-go cannot request.

### muster's own events

muster can serve event types of its own next to the servers' (see
[the API seam](#reference)). They are listed under their own names, polled from
their source, and pushed by polling the source whenever it signals new
occurrences. The current release registers no such source.

### Protocol and transport

The extension is defined from protocol revision 2026-07-28 on:

- muster declares it in its `server/discover` result, with `listChanged: false`.
- A client on an earlier revision is not told about it and is answered `-32601`
  (method not found).
- Outbound, muster sends `events/*` only to a server that declares the
  extension, with `Mcp-Method`, `Mcp-Name` and the `Mcp-Param-*` headers of the
  event type's `x-mcp-header` annotations.
- If a server refuses those headers (`HeaderMismatch`), muster lists the
  server's event types again and repeats the poll once.

muster serves the extension on its Streamable HTTP transport. The stdio and
legacy SSE transports do not declare it.

## Reference

### Methods muster serves

| Method | Answer |
|---|---|
| `events/list` | All event types the caller may subscribe to, in one page. muster's own types come first, then the servers' types by server name. `delivery` lists only `poll` and `push`. An event type offered only by webhook is left out. |
| `events/poll` | The server's answer to the same poll made as the caller: `events` (renamed), `cursor`, `truncated`, `hasMore`, `nextPollMs`, and the application entries of its `_meta`. |
| `events/stream` | An SSE response. It starts with `notifications/events/active`, followed by `notifications/events/event`, `notifications/events/heartbeat` and `notifications/events/error`, and ends with `notifications/events/terminated` or the final result. Every notification carries the request ID in `_meta["io.modelcontextprotocol/subscriptionId"]`. |
| `events/subscribe`, `events/unsubscribe` | `Unsupported` (`-32026`), `data: {"feature": "deliveryMode", "value": "webhook"}` |

The heartbeat interval muster grants on a stream is the server's grant, or the
client's suggestion for muster's own events, kept within 1s to 60s. The default
is 30s. muster sends a heartbeat with the last cursor whenever the granted
interval passes without a message.

### Errors

| Code | Name | When muster answers it |
|---|---|---|
| `-32023` | `NotFound` | An unknown event name, an event of a server the caller does not see, or a server that does not declare the extension. `data: {"kind": "event"}` |
| `-32024` | `Forbidden` | A server the caller sees but may not subscribe to, such as one it has not signed in to, or one an organization principal holds no `server:<name>` grant for. Also the server's own refusal. |
| `-32025` | `ResourceExhausted` | The server's own refusal, passed on. |
| `-32026` | `Unsupported` | Webhook delivery, or a mode the event type does not offer (`data.value` names it). |
| `-32602` | `InvalidParams` | Missing `params.name`, a `cursor` for `events/list`, or the server's own refusal. |
| `-32020` | `HeaderMismatch` | `Mcp-Method`, `Mcp-Name` or an `Mcp-Param-*` header that does not match the body (HTTP 400). |
| `-32603` | Internal error | Any other failure of the server or the connection to it, naming the server. |

### API seam for muster's own events

A package registers an `api.MCPEventSource` with
`api.RegisterMCPEventSource(name, source)`. A source has three methods:

- `ListEventTypes(ctx)` returns the event types the caller of `ctx` may
  subscribe to.
- `PollEvents(ctx, req)` answers a poll. Each occurrence carries the cursor
  after it, so that a stream can push it.
- `WatchEvents(ctx, name, args)` returns a channel that receives whenever a poll
  may find something new. A source that returns nil is polled at the interval
  its results recommend.

muster serves the source on `events/list`, `events/poll` and `events/stream`.
Its types are shown wherever muster's own services are shown to the request.

The protocol mechanics are in `internal/mcpevents`. The `api.EventPoller`
used by organization principals keeps its map-shaped signature; `PollEventsTyped`
next to it returns the extension's types.

### Testing

Scenarios declare event types on a streamable-http mock server
(`mcp_servers[].config.events`). They use `test_events` to call
`events/list`, `events/poll`, `events/stream` and `events/subscribe` through
muster, and `test_emit_mock_events` to make events happen upstream. See
[Scenarios](../contributing/testing/scenarios.md#mcp-events). The
`mcp-events-*` scenarios cover listing across two backends, poll cursor resume,
stream relay, a hidden server, webhook refusal and a legacy client.

## Related documentation

- [MCP aggregation](mcp-aggregation.md): naming, visibility and relaying of tools
  and resource subscriptions.
- [Toolsets](../reference/toolsets.md): the `X-Muster-Toolset` header.
- [MCP 2026-07-28](mcp-2026-07-28/README.md): the protocol revision the extension
  builds on.
