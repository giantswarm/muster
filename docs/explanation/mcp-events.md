# MCP events

muster supports the MCP events extension
([SEP-3415](https://modelcontextprotocol.io/seps/3415-events-extension),
`io.modelcontextprotocol/events`) in both directions. As a client, it lists,
polls and streams the event types of the servers behind it. As a server, it
offers those event types to its own clients, named and filtered per caller the
way their tools are, and relays each request to the server as the caller. A
client subscribes to every server's events through one endpoint and one
sign-in, as it does for tools. muster also serves event types of its own: the
events of Workflow runs, cron schedules, and a bridge that turns a read-only
tool's changing answer into events for servers that offer none. Workflows
subscribe to all of them: a Workflow's `subscriptions` start runs from
events, and a run can wait for one ([Workflow subscriptions](#workflow-subscriptions)).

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

muster serves three event types of its own next to the servers' (see
[the API seam](#api-seam-for-musters-own-events)). They are listed first,
under their own names, wherever muster's own tools are shown to the request:
always without a toolset, and with one when it selects a core tool. Each is
delivered by poll and push; push polls the type's source, at once when the
source signals something new and otherwise at the interval its last poll
recommended (`nextPollMs`). A poll answers at most `maxEvents` events (100
by default, 500 at most) and says `hasMore` when there are more. Arguments
the type does not define, or of the wrong type, are refused with
`InvalidParams`.

| Event type | Fires when | Visibility |
|---|---|---|
| `core_workflow_run` | A Workflow run started, waited, resumed, completed, failed, was cancelled or held | The runs `core_workflow_run_list` shows the caller |
| `core_schedule` | A cron expression comes due | Everyone: it reads nothing |
| `core_tool_changed` | A read-only tool's answer has an item that is new or changed | The tools the caller can call, as the caller |

#### `core_workflow_run`: Workflow runs

| Argument | Meaning |
|---|---|
| `workflow` | Only the runs of this Workflow |
| `namespace` | Only the runs in this namespace |
| `subject` | Only the runs about this subject (exact match) |
| `types` | Only these events, a subset of `started`, `waiting`, `resumed`, `completed`, `failed`, `cancelled`, `held`; every one when empty |

An event's `data` has `runId`, `workflow`, `namespace`, `subject` and
`parentId` (when the run has them), `type`, `status` (the run's status after
the event: `running` after `started` and `resumed`, else the event's own),
`at` (when it happened), for `failed`, `error`, and for `held` (a run a
concurrency limit holds, status `queued`), `reason`. Its `eventId` is the
event's sequence number in the run store. A run's signals and the
occurrences delivered to it are not followed.

- **Cursor.** The position after an event. A null cursor starts from now: the
  poll answers no events and the position after every event so far. With
  `maxAgeMs`, it instead replays the events since then; with a cursor,
  `maxAgeMs` leaves out what happened earlier. A poll that finds nothing still
  moves the cursor on, so the next one does not read the same events again.
- **No skipped events.** Postgres numbers run events as transactions append
  them, but commits them in whatever order the transactions end. A cursor that
  went on from the highest number it saw could pass an event committed later
  with a lower one. muster keeps each event's transaction and reads in
  transaction order, only up to the oldest transaction still open, so a cursor
  never passes an event still being committed. Such a cursor reads
  `<transaction>.<seq>`; with the memory store it is the sequence number alone.
- **Retention.** Ended runs and their events are deleted after
  `workflowRuns.retention`. A cursor behind the newest deleted event is
  answered `truncated: true` and goes on from there.
- **Push.** A stream on the replica whose run appended an event polls at once.
  A run another replica drives reaches it at the next poll: run event polls
  recommend `nextPollMs: 1000`.

#### `core_schedule`: cron

| Argument | Meaning |
|---|---|
| `cron` | Required. Five fields: minute, hour, day of month, month, day of week, such as `0 9 * * 1-5`. No descriptors (`@hourly`) and no time zone in the expression. |
| `timeZone` | The IANA time zone the expression is read in, such as `Europe/Berlin`; default `UTC` |

An event's `data` has `due` (the due time in the schedule's time zone,
RFC 3339), `cron` and `timeZone`. Its `eventId` is the due time in UTC.

- **Cursor.** The last due time delivered, or the time of the poll when it
  delivered all of them. A null cursor starts from now: the first event is the
  next due time. A poll answers every due time since the cursor, oldest first,
  paged by `maxEvents`. More than 1000 missed due times are `truncated` to
  the latest one. `maxAgeMs` replays the due times since then.
- **Polling.** `nextPollMs` is the wait until the next due time, at least 1s
  and at most 10 minutes. Times come from muster's clock, so scenarios move
  them with `test_advance_clock`. The time zone database is built into muster.

#### `core_tool_changed`: tools without events

A bridge for servers that offer no events yet: muster calls a tool at an
interval and fires once for each item of its answer that is new or changed.

| Argument | Meaning |
|---|---|
| `tool` | Required. The tool's name as the caller sees it, such as `x_pro_list_issues`. It must declare `readOnlyHint: true` as the caller sees it. |
| `arguments` | The tool's arguments |
| `items` | jq yielding the array of items in the tool's answer; default `.` |
| `key` | Required. jq yielding an item's key, a string (a number or boolean counts as its JSON) |
| `version` | jq yielding an item's version; default a hash of the item |
| `includeExisting` | Whether the first poll fires for every item there already is; default `true` |
| `interval` | How often to call the tool, a duration; default `60s`, at least `10s` |

An event's `data` has `key`, `version` and `item`, the item as the tool
answered it. Its `eventId` is a short hash of the key and the version.

- **What fires.** An item whose key the cursor has not seen, or whose version
  changed. An unchanged item fires nothing, and neither does an item that
  disappeared: the bridge reports what starts work, not what ends it. An item
  that comes back is new again.
- **The call.** muster calls the tool as the caller through the aggregator,
  so the caller's visibility, grants and toolset apply. The tool's answer is
  its structured content when it has one, else its text content parsed as JSON.
  A tool the caller cannot call, one outside the request's toolset, and one
  that does not declare `readOnlyHint: true` are refused with `InvalidParams`.
  A call that fails, or whose answer the expressions cannot read, fails the
  poll with an internal error, which the poller retries; it is never an empty
  answer that would look as if every item had gone. An organization
  principal's refused call is `Forbidden`.
- **Cursor.** The snapshot of what the subscription has delivered: each key's
  version, compressed. muster keeps no state. A snapshot keeps only the items
  of the last answer, and a cursor of more than 256 KiB is refused with
  `ResourceExhausted`. A cursor is bound to the subscription's `tool`,
  `arguments`, `items`, `key` and `version`: another subscription's is
  `InvalidParams`. With `hasMore`, the next poll calls the tool again and
  fires the rest. On a stream only the last event of each call carries a
  cursor: a client that resumes from an earlier one gets the call's events
  again.
- **Polling.** `nextPollMs` is the interval. Nothing tells muster when an
  answer changes, so a stream calls the tool at that interval too.

### Workflow subscriptions

muster is also a client of the event types it serves. A Workflow in an
organization's namespace subscribes with its `subscriptions` as the
organization's principal, and a run that waits on an event, or whose `cancelWhen` names one,
subscribes as whoever started it. muster polls these subscriptions itself,
through the path a client's `events/poll` takes -- the same names, the same
visibility -- so a subscription sees exactly what `events/list` shows its
principal:

- One subscription per namespace, principal, event type and arguments, kept
  in the run store and shared by every Workflow and run that names it.
- A replica polls a subscription while it holds its lease, at the
  `nextPollMs` the source recommends (within 1 s and 10 min, 30 s without
  one). No push, no webhooks.
- The cursor moves in the same transaction that records each occurrence
  (once per `eventId`) and the runs it starts or wakes, so a crash or a
  restart neither loses nor repeats one.
- `truncated` leaves the subscription with a gap; a failing poll leaves it
  unobserved, with the reason, and backs off.

See [Workflows started by events](components/workflow-events.md).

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
| `events/poll` | For a server's event type, the server's answer to the same poll made as the caller: `events` (renamed), `cursor`, `truncated`, `hasMore`, `nextPollMs`, and the application entries of its `_meta`. For one of muster's own, its source's answer. |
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
| `-32025` | `ResourceExhausted` | The server's own refusal, passed on, or a `core_tool_changed` cursor past 256 KiB. |
| `-32026` | `Unsupported` | Webhook delivery, or a mode the event type does not offer (`data.value` names it). |
| `-32602` | `InvalidParams` | Missing `params.name`, a `cursor` for `events/list`, arguments or a cursor one of muster's own types refuses, or the server's own refusal. |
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
Between waits, a stream's polling counts as work in flight on muster's clock,
so a scenario's `test_wait_idle` returns once the stream waits for its next
poll.

The workflow service registers `core_workflow_run`; `internal/musterevents`
registers `core_schedule` and `core_tool_changed`. `internal/mcpevents`
holds what the sources share: strict decoding of a subscription's arguments,
the `maxEvents` and `maxAgeMs` bounds and the `InvalidParams` refusal.

### Metrics

| Prometheus name | Labels | What it counts |
|---|---|---|
| `muster_mcp_events_polls_total` | `event`, `outcome` | Polls of muster's own event types, whether a client polled or a stream did. `outcome` is `ok`, `truncated`, the refusal (`invalid_params`, `not_found`, `forbidden`, `resource_exhausted`, `unsupported`) or `error`. |
| `muster_mcp_events_tool_changed_cursor_size_bytes` | `outcome` | Histogram of the size of `core_tool_changed` cursors; `outcome="exceeded"` for those refused for passing 256 KiB. |

The protocol mechanics are in `internal/mcpevents`. The `api.EventPoller`
used by organization principals keeps its map-shaped signature; `PollEventsTyped`
next to it returns the extension's types.

### Testing

Scenarios declare event types on a streamable-http mock server
(`mcp_servers[].config.events`). They use `test_events` to call
`events/list`, `events/poll`, `events/stream` and `events/subscribe` through
muster, and `test_emit_mock_events` to make events happen upstream. A stream
step's `then` calls tools once the stream is confirmed, such as a workflow or
`test_advance_clock`. See
[Scenarios](../contributing/testing/scenarios.md#mcp-events). The
`mcp-events-*` scenarios cover listing across two backends, poll cursor resume,
stream relay, a hidden server, webhook refusal and a legacy client;
`mcp-events-own-*` cover muster's own event types.

## Related documentation

- [MCP aggregation](mcp-aggregation.md): naming, visibility and relaying of tools
  and resource subscriptions.
- [Toolsets](../reference/toolsets.md): the `X-Muster-Toolset` header.
- [Workflows](components/workflows.md): runs, their store and their events.
- [Workflows started by events](components/workflow-events.md):
  `subscriptions`, waits on events and concurrency.
- [MCP 2026-07-28](mcp-2026-07-28/README.md): the protocol revision the extension
  builds on.
