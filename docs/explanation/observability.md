# Observability — tracing, metrics, structured logs, profiles

muster emits OpenTelemetry traces and metrics for every MCP tool call,
plus one structured log line per call carrying the same fields. All
three signals correlate by tool name and span/trace ID so dashboards
can pivot between them.

## What muster contributes to a trace

For every MCP tool call that reaches a backend over streamable HTTP or SSE,
muster emits these spans:

```
  span: POST /mcp               (Server, otelhttp: the HTTP request)
    └── span: mcp.tools/call    (Server, mcp-go: the JSON-RPC request)
          └── span: tool.<tool> (Internal, mcp-go: call_tool, x_kubernetes_list_pods, …)
                ├── span: GET, HSET, …     (Client, valkey-go: each Valkey command, with Valkey tracing on)
                ├── span: POST             (Client, otelhttp: token exchange, discovery, …)
                └── span: mcp.tools/call   (Client, mcp-go: the request to the backend)
                      └── span: POST       (Client, otelhttp: its HTTP request)
```

The attributes that name the call are:

| Attribute | Spans | Value |
|---|---|---|
| `mcp.tool.name` | server, internal | The tool the client invoked, for example `call_tool` |
| `muster.downstream.tool.name` | server, internal | The aggregator-exposed name of the tool that muster dispatched, for example `x_kubernetes_list_pods` |
| `mcpserver.name` | server, internal, client | The MCPServer that the call reached |
| `gen_ai.tool.name` | client | The tool name that the backend knows, for example `list_pods` |
| `http.route` | HTTP server | The route that served the request, for example `/mcp` |
| `server.address` | HTTP client | The host muster called, for example a Dex token endpoint |

`gen_ai.tool.name` is the key of the OpenTelemetry GenAI semantic conventions for MCP. The conventions have no key for an MCP server name, so muster uses `mcpserver.name`, the same key as its metrics. `mcpserver.name` is also on the client spans of the handshake that a call opens.

Valkey command spans are off by default, since one discovery call sends dozens of commands; `muster.oauth.server.storage.valkey.tracing: true` (config `tracing` under the Valkey storage) turns them on. The command metrics are recorded either way. A Valkey span carries the command name, never its arguments: the stores write tokens. A command that does not reach Valkey is a failed span; the commands refused at once after it (the client's fail-fast window) are not sent and have none. Dials are `valkey.dial` spans.

Every outbound HTTP request is a client span, including requests to backends, authorization servers and Dex. An outbound SSE span ends when the response body reaches EOF or is closed. HTTP client request duration measures time to response headers. Inbound requests for event streams, `/healthz`, `/readyz` and `/metrics` are excluded from HTTP spans.

Muster records active outbound SSE responses, stream duration from headers to termination, and resume requests sent with `Last-Event-ID`. Durations report EOF, read error, cancellation or close as the end reason. The metrics omit event IDs, URLs and response contents.

The PostgreSQL durable history store records operation spans and metrics for runtime and migration connections. Startup schema checks and migrations run under a `postgres.migrate` span. Query spans require a recording parent. Failed operations retain error status and PostgreSQL SQLSTATE where available. Spans omit SQL text, arguments, connection details and raw error messages. Operation metrics also cover calls without a recording parent.

A workflow step opens a `workflow.step` span, and the step dispatch labels that span. The server span of a workflow call does not get the downstream attributes, because the steps reach more than one backend.

W3C TraceContext and Baggage propagators are always installed, also when muster has no OTLP endpoint. The HTTP server span takes the caller's `traceparent`, so a caller's trace continues through muster to the backends.

## Configuration

All telemetry is off by default. Set the OTLP endpoint via Helm to
turn it on:

```yaml
muster:
  observability:
    otel:
      endpoint: tempo-distributor.tempo.svc:4317
      protocol: grpc                              # or http/protobuf
      headers: "X-Scope-OrgID=giantswarm"         # multi-tenant Tempo/Mimir
      resourceAttributes: "deployment.environment=glean"
```

Underlying env vars (rendered onto the muster container):

| Env var                              | Source                                                                 |
|--------------------------------------|------------------------------------------------------------------------|
| `OTEL_EXPORTER_OTLP_ENDPOINT`        | `muster.observability.otel.endpoint`                                   |
| `OTEL_EXPORTER_OTLP_PROTOCOL`        | `muster.observability.otel.protocol` (default `grpc`)                  |
| `OTEL_EXPORTER_OTLP_HEADERS`         | `muster.observability.otel.headers`                                    |
| `OTEL_RESOURCE_ATTRIBUTES`           | `k8s.namespace.name`/`k8s.pod.name`/`k8s.node.name` from downward API, plus `muster.observability.otel.resourceAttributes` appended |

Setting only `OTEL_EXPORTER_OTLP_ENDPOINT` enables both traces and
metrics. To override per signal use `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`
/ `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`.

### Prometheus pull mode

The metric signal supports a self-hosted `/metrics` endpoint as an
alternative (or addition) to OTLP push. Operators running Mimir or a
Prometheus scraper opt in via:

```yaml
muster:
  observability:
    metrics:
      prometheus:
        port: 9464
        serviceMonitor:
          enabled: true              # ServiceMonitor for Prometheus Operator clusters
          interval: 30s
          labels: {}
```

`serviceMonitor.enabled: true` is sufficient on its own: it implicitly
appends `prometheus` to `metrics.exporter`, so the single toggle serves
`/metrics` and renders the `ServiceMonitor`. Setting
`metrics.exporter: prometheus` explicitly (or `"otlp,prometheus"` for
dual-export) also works — e.g. to scrape the endpoint without a
Prometheus Operator.

When `prometheus` is in the effective exporter list, the muster
container exposes port 9464 with the OTel SDK's self-hosted `/metrics`
handler. The Service forwards the port; a `ServiceMonitor` is rendered
when `serviceMonitor.enabled` is true. Histogram exemplars are emitted in
the Prometheus exposition format (Prometheus 2.26+ / Mimir 2.6+
ingest natively).

## Metrics

Every muster instrument is emitted under the single OTel scope
`github.com/giantswarm/muster` (`observability.TracerName`), shared with
the tracer so spans and metrics correlate. There is no per-package
suffix; the Prometheus exporter surfaces it as the `otel_scope_name`
label.

The aggregator emits two instruments:

| OTel name                    | Type                  | Attributes        | Prometheus export name              |
|------------------------------|-----------------------|-------------------|-------------------------------------|
| `muster.tool_calls`          | `Int64Counter`        | `tool`, `outcome` | `muster_tool_calls_total`           |
| `muster.tool_call.duration`  | `Float64Histogram`/s  | `tool`, `outcome` | `muster_tool_call_duration_seconds` |

`outcome` is one of `ok`, `error` (handler returned a Go error), or
`error_result` (handler returned a `CallToolResult` with `IsError=true`).

Both instruments are recorded by the meta-tool layer middleware — they
attribute to the meta-tool name (`call_tool`, `list_tools`, …), not
the underlying workload tool.

### Downstream dispatch metrics

The dispatch layer (`CallToolInternal` → `dispatchResolvedTool` and the
session-capability path) records a second pair of instruments once the
`(server, tool)` pair is resolved — this is where meta-tool wrapping is
unwrapped, so a `call_tool` invocation is attributed to the real tool
and the backend server it went to:

| OTel name                              | Type                  | Attributes                          | Prometheus export name                          |
|----------------------------------------|-----------------------|-------------------------------------|--------------------------------------------------|
| `muster.downstream_tool_calls`         | `Int64Counter`        | `mcpserver.name`, `tool`, `outcome` | `muster_downstream_tool_calls_total`             |
| `muster.downstream_tool_call.duration` | `Float64Histogram`/s  | `mcpserver.name`, `tool`, `outcome` | `muster_downstream_tool_call_duration_seconds`   |

`tool` carries the aggregator-exposed name (`x_<server>_<tool>` or the
family name) so the label matches what `list_tools` shows. The server
attribute is `mcpserver.name` — the same key the reconciler's
`muster_mcpserver_state` uses, so fleet state and usage join on
`mcpserver_name`. Core tools (`core_*`, `workflow_*`) are handled
internally, never dispatched, and therefore only appear in the
boundary metrics above.

### Recorded usage series

With `muster.observability.metrics.prometheus.prometheusRule.enabled`, the
rule group `muster-usage` records the dispatch metrics without the scrape
labels (`pod`, `instance`, ...) every 5 minutes:

| Recorded series | Labels | Value |
|---|---|---|
| `muster:downstream_tool_calls:increase5m` | platform labels, `namespace`, `mcpserver_name`, `tool`, `outcome` | calls in the 5 minutes before |
| `muster:downstream_tool_call_duration_seconds_bucket:increase5m` | the same and `le` | bucket increase in the 5 minutes before |

`sum_over_time(<series>[w])` is the window's increase, across muster
restarts. Each release records only its own namespace's series, so several
musters loading their rules into one ruler tenant never write one series twice. The Dev Portal's Usage views read these where they exist and the raw
series before that, so a long window costs what the live series cost rather
than every pod muster ever ran.

### Progress relay metrics

| OTel name                                  | Type           | Attributes | Prometheus export name                              |
|--------------------------------------------|----------------|------------|-----------------------------------------------------|
| `muster.downstream_progress_notifications` | `Int64Counter` | `outcome`  | `muster_downstream_progress_notifications_total`    |

It counts the `notifications/progress` downstream servers sent, by
`outcome`: `relayed` to the caller, `unknown_token` (no call in flight
carries the token), `not_increasing` (not above the progress the caller
last got) and `send_failed` (the caller's session could not take it).

### Approval metrics

[Tool approval](../how-to/mcp-server-management.md#tool-approval) emits these
instruments where it writes its `[AUDIT]` events. No label carries a person,
session, approval id, tool name or argument.

| OTel name | Type | Attributes | Prometheus name |
|---|---|---|---|
| `muster.approval.requests` | counter | `mcpserver.name`, `caller_kind`, `source` | `muster_approval_requests_total` |
| `muster.approval.decisions` | counter | `outcome`, `path` | `muster_approval_decisions_total` |
| `muster.approval.refusals` | counter | `reason`, `caller_kind`, `path` (decisions) | `muster_approval_refusals_total` |
| `muster.approval.cap_hits` | counter | `scope`, `caller_kind` | `muster_approval_cap_hits_total` |
| `muster.approval.time_to_decision` | histogram (s) | `outcome`, `path` | `muster_approval_time_to_decision_seconds` |
| `muster.approval.handoffs` | counter | `outcome`, `page`, `reason` | `muster_approval_handoffs_total` |
| `muster.approval.completions` | counter | `outcome` | `muster_approval_completions_total` |
| `muster.approval.pending` | gauge | | `muster_approval_pending` |
| `muster.approval.store_up` | gauge | | `muster_approval_store_up` |
| `muster.approval.last_observed_fallbacks` | counter | `mcpserver.name`, `reason` | `muster_approval_last_observed_fallbacks_total` |
| `muster.approval.settings_refusals` | counter | `mcpserver.name`, `reason` | `muster_approval_settings_refusals_total` |

- **Requests**: calls answered with an approval request. `mcpserver.name` is the
  server, or `core` or `workflow`. `caller_kind` is `person`, `actor` (agent) or
  `delegated`. `source` is what made the call ask: `connector`, `agent`,
  `governance`, `builtin`, `tool`, `unreviewed`, `unavailable`, `agent-exception`
  or `other`.
- **Decisions**: `approved`, `declined`, `used` (an approved call ran) and
  `expired`; `path` is `page` or `api` (a trusted client deciding inline).
- **Refusals**: `blocked`, `settings_unavailable` (see `settings_refusals`),
  `unavailable` (no Valkey store, sign-in, public URL or identified person),
  `store_unavailable`, `cap_reached`, `foreign`, `page_check`; for a trusted
  client's decision also `untrusted_client`, `untrusted_workload`, `acting_party`,
  `changed`, `not_found`, `expired`, `bad_request`, `not_pending`. Every refusal
  fails closed.
- **Cap hits**: `scope` is `person` (10 pending) or `session` (3 per client).
- **Handoffs**: tickets `issued`, `redeemed` or `refused`; `page` is `approval`,
  `sign_in` or `other`; `reason` is `none`, `client`, `workload`, `acting_party`,
  `target`, `foreign`, `invalid` or `unavailable`. A refused redemption falls
  back to muster's own sign-in.
- **Pending** and **expired** are per replica (reconciled with the store every 15
  seconds): sum over replicas.
- **Store up**: 1 when the last Valkey `PING` (cached 10 seconds) succeeded; absent
  while muster's shared store is not Valkey.
- **Fallbacks** rise only during an API server outage (`api_server_unreachable`).
  `settings_refusals` counts reads without a usable fallback: `last_observed_too_old`
  (older than `approval.lastObservedMaxAge`), `never_observed`, `throttled`.

#### Approval alerts

With `muster.observability.metrics.prometheus.prometheusRule.enabled: true`, the
PrometheusRule carries a second group, `muster-approval`:

| Alert | Fires when | For |
|---|---|---|
| `MusterApprovalUnavailable` | refusals `unavailable`, `store_unavailable` or `settings_unavailable` keep coming | 10m |
| `MusterApprovalStoreDown` | a replica's `muster_approval_store_up` is 0 | 5m |
| `MusterApprovalHighDeclineOrExpiryRatio` | over half of the last hour's decided or expired requests were declined or expired (at least 10) | 30m |
| `MusterApprovalOutageFallbackInUse` | calls keep being decided by a last observed definition (API server unreachable) | 10m |

Alerts carry `severity: warning` and `topic: muster`, no team, routing or runbook
labels: route them in your Alertmanager. Promtool tests:
`helm/muster/tests/promtool/run.sh`.

The chart ships two dashboards in one ConfigMap: `muster` (MCP server fleet state,
per-server/per-tool usage and latency, aggregator boundary traffic, workflow
executions) and `muster-approval` ("Muster / Tool approval": asks, decisions, time
to decision, refusals, cap hits, pending, approval store, outage fallback). Enable
with `muster.observability.grafanaDashboard.enabled: true` (off by default), set the
label your Grafana sidecar selects on in `grafanaDashboard.labels` (upstream:
`grafana_dashboard: "1"`) and optionally `grafanaDashboard.folder`. On Giant Swarm
clusters additionally set `grafanaDashboard.giantswarm.enabled: true` to have the
observability platform pick it up.

### Outbound proxy self-test

| OTel name | Type | Attributes | Prometheus name |
|---|---|---|---|
| `muster.outbound.proxy_check` | gauge | `result` | `muster_outbound_proxy_check` |

The verdict of the start-up test of the outbound proxy: 1 for `blocks`,
`permissive` or `unverified`, 0 for the other two. Absent without a proxy. See
[Outbound calls](../operations/outbound.md#proxy-self-test).

### Workflow execution metrics

The workflow execution tracker emits three instruments, recorded once
per finished workflow run:

| OTel name                              | Type                  | Attributes          | Prometheus export name                       |
|----------------------------------------|-----------------------|---------------------|----------------------------------------------|
| `muster.workflow_executions`           | `Int64Counter`        | `workflow`, `status`| `muster_workflow_executions_total`           |
| `muster.workflow_execution.duration`   | `Float64Histogram`/s  | `workflow`, `status`| `muster_workflow_execution_duration_seconds` |
| `muster.workflow_execution.store_errors`| `Int64Counter`       | `workflow`          | `muster_workflow_execution_store_errors_total`|

`status` is the terminal execution state (`completed` or `failed`).
These are cheap workflow-level signals; per-step metrics are not wired.
`muster_workflow_execution_store_errors_total` counts records that
failed to persist — a non-zero rate means execution history is being
lost (and dashboards built on the `WorkflowExecution` CRD will be
incomplete).

### Durable run metrics

The [durable-run](components/durable-runs.md#metrics) controller and its leader elector emit
these instruments. None carries a label per run; one run's story is its history in Postgres.

| OTel name                                       | Type                       | Attributes                                | Prometheus export name                               |
|-------------------------------------------------|----------------------------|-------------------------------------------|------------------------------------------------------|
| `muster.procedure_runs`                         | `Int64ObservableGauge`     | `namespace`, `procedure`, `state`, `mode` | `muster_procedure_runs`                              |
| `muster.procedure_run_state_age`                | `Float64ObservableGauge`/s | `namespace`, `procedure`, `state`, `mode` | `muster_procedure_run_state_age_seconds`             |
| `muster.procedure_state_duration`               | `Float64Histogram`/s       | `procedure`, `state`, `mode`              | `muster_procedure_state_duration_seconds`            |
| `muster.procedure_held_writes`                  | `Int64Counter`             | `namespace`, `procedure`, `mode`          | `muster_procedure_held_writes_total`                 |
| `muster.procedure_bugs` | `Int64Counter` | `procedure` | `muster_procedure_bugs_total` |
| `muster.procedure_reconcile_errors`             | `Int64Counter`             | `kind`, `reason`                          | `muster_procedure_reconcile_errors_total`            |
| `muster.observation.polls` | `Int64Counter` | `namespace`, `server`, `tool`, `event` | `muster_observation_polls_total` |
| `muster.observation.freshness` | `Float64ObservableGauge`/s | `namespace`, `server`, `tool`, `event` | `muster_observation_freshness_seconds` |
| `muster.observation.unobserved` | `Int64ObservableGauge` | `namespace`, `server`, `tool`, `event` | `muster_observation_unobserved` |
| `muster.procedure_waits_past_deadline`          | `Int64ObservableGauge`     | `namespace`, `procedure`                  | `muster_procedure_waits_past_deadline`               |
| `muster.procedure_stalls`                       | `Int64ObservableGauge`     | `namespace`, `procedure`                  | `muster_procedure_stalls`                            |
| `muster.procedure_controller_leader`            | `Int64ObservableGauge`     | `lease`                                   | `muster_procedure_controller_leader`                 |
| `muster.procedure_controller_leader_decisions`  | `Int64Counter`             | `lease`, `decision`                       | `muster_procedure_controller_leader_decisions_total` |

Observation polls count actual shared read attempts. Freshness is the age of the oldest
successful answer among active keys for that source. Unobserved counts the keys whose most
recent attempt failed. Evaluated arguments stay out of the metric labels.

`muster_procedure_runs` counts open runs; `muster_procedure_run_state_age_seconds` is how long
the oldest of them has been in its state, on muster's clock, and
`muster_procedure_state_duration_seconds` records the time a run spent in a state as it leaves
it (buckets from a second to a week). `muster_procedure_held_writes_total` counts writes held
instead of executed by dry runs, labelled by `namespace`, `procedure` and `mode`. `muster_procedure_waits_past_deadline` reports every
Procedure muster knows, 0 included, so an alert on it can tell "nothing is late" from "nothing
reports"; so does `muster_procedure_stalls`, the open runs whose followed task went silent or
whose wait is past its deadline without a fresh observation. Only the replica that leads reports runs; every replica reports
`muster_procedure_controller_leader` (1 while it leads and its fence is open), so "no replica
leads" is visible. `kind` is `run` or `procedure`; `decision` is `acquired`, `lost`, `released`
or `fenced`.

### HTTP and Valkey metrics

The instrumentation of muster's HTTP server, HTTP clients and Valkey client
records the OpenTelemetry semantic-convention metrics:

| OTel name | Attributes | Prometheus export name |
|---|---|---|
| `http.server.request.duration` | `http.request.method`, `http.route`, `http.response.status_code` | `http_server_request_duration_seconds` |
| `http.client.request.duration` | `http.request.method`, `server.address`, `http.response.status_code` | `http_client_request_duration_seconds` |
| `valkey_command_duration_seconds` (valkey-go) | `operation` (the command names) | `valkey_command_duration_seconds` |
| `valkey_command_errors` (valkey-go) | `operation` | `valkey_command_errors_total` |

`server.address` names each host muster calls, Dex token endpoints included:
the slow destination of a slow listing shows here without a trace.

## Structured logs

The aggregator emits one info-level line per tool call from the
subsystem `MCP-Tool`:

```
msg=tool call subsystem=MCP-Tool tool=call_tool outcome=ok duration_s=0.042
```

On error:

```
msg=tool call subsystem=MCP-Tool tool=call_tool outcome=error duration_s=2.118 error="upstream timeout"
```

The line carries the final post-handler outcome the client sees.

A second line of the same subsystem is written once the call ran, by the
dispatch layer that resolved it (`CallToolInternal`, or the handler of a
core tool a client calls directly): who called which tool on which server.
For an agent session the boundary line's `tool` is always `call_tool`, so
this is the line an audit or a proof counts:

```
msg="tool dispatched" subsystem=MCP-Tool subject=CiQwOGE4... server=kubernetes tool=x_kubernetes_list_pods outcome=ok duration_s=0.041 transportSessionID=mcp-session-ffa8afa1-eb56-4692-98d2-...
```

`subject` is the caller's subject truncated to its first eight characters,
like every identity in the log. `server` is the MCPServer the call reached;
it is absent for muster's own core and workflow tools (`core_*`,
`workflow_*`), which reach no backend. `tool` is the aggregator-exposed
name, the one `list_tools` shows. A workflow's steps each write their own
line; `call_tool` itself writes none, the tool it runs does. Arguments and
results never appear on the line, nor does the error: the boundary line
carries it, and a backend's error can quote what the call carried.

It sits next to the connection line of the subsystem `Connection`, written
once when a session connects a server:

```
msg="User CiQwOGE4... connected to kubernetes with 42 tools, 3 resources, 0 prompts" subsystem=Connection
```

Together they say which subject connected which server and what it ran
there.

When an OTLP endpoint is set, the log records go to the OTLP exporter and are also written as JSON to stderr, with `trace_id` and `span_id`. Thus `kubectl logs` shows the log, and the log stays available when the collector is down. `muster serve --silent` stops the stderr copy.

## Profiles

muster serves the Go runtime profiles in the pprof format under
`/debug/pprof/` when `--pprof-bind-address` names an address. The
endpoints are those of `net/http/pprof`, on a listener of their own,
apart from the MCP endpoint and its OAuth protection. While they are
served, mutex profiling (one contention event in 10) and block profiling
(blocking events of one millisecond or more) are on. Empty or `0` leaves
profiling off; that is the default.

```yaml
muster:
  observability:
    profiling:
      bindAddress: "127.0.0.1:6060"
```

The handlers check no credentials: a goroutine dump shows the stack of
every goroutine, and `/debug/pprof/cmdline` returns the process
arguments. Keep the address on loopback and reach it with a port-forward.
The chart opens no container port, Service port or network policy rule
for it.

```sh
kubectl -n <namespace> port-forward deploy/muster 6060
curl -s 'http://127.0.0.1:6060/debug/pprof/goroutine?debug=2' > goroutines.txt
go tool pprof http://127.0.0.1:6060/debug/pprof/mutex
go tool pprof http://127.0.0.1:6060/debug/pprof/block
go tool pprof 'http://127.0.0.1:6060/debug/pprof/profile?seconds=30'
```

Take the goroutine dump while a slow call is in flight: the stack of the
goroutine serving it shows what it waits on, a lock, a channel or a
network read.

## Query catalog

### Tempo — find traces for a single backend tool

```
{ resource.service.name = "muster" && span.mcpserver.name = "kubernetes" && span.gen_ai.tool.name = "list_pods" }
```

This query also finds calls made through `call_tool`. To get the server spans of those calls, filter on `span.muster.downstream.tool.name = "x_kubernetes_list_pods"`.

### Mimir — tool-call rate by outcome

```
sum by (tool, outcome) (rate(muster_tool_calls_total[5m]))
```

### Mimir — usage per backend server and real tool

```
sum by (mcpserver_name) (rate(muster_downstream_tool_calls_total[5m]))
topk(10, sum by (tool) (increase(muster_downstream_tool_calls_total[24h])))
```

### Mimir — p95 of outbound HTTP per host

```
histogram_quantile(0.95,
  sum by (server_address, le) (rate(http_client_request_duration_seconds_bucket[5m]))
)
```

### Mimir — p95 tool latency

```
histogram_quantile(0.95,
  sum by (tool, le) (rate(muster_tool_call_duration_seconds_bucket[5m]))
)
```

Every duration histogram muster emits is recorded in seconds and shares
one explicit bucket set, applied by a `sdkmetric.View` matched on unit
`s`. The boundaries live in `pkg/observability/histogram.go`; they span
local meta-tool calls in the low milliseconds, remote backend calls
dispatched through `call_tool` in the seconds, and workflow executions
running for minutes. Quantiles are interpolated within a bucket, so
resolution past the last boundary is "greater than that boundary" only.
The OTel SDK defaults (`0` ... `10000`) are spaced for milliseconds and
would put every observation in the first bucket.

### Loki — tool error log lines

```
{namespace="muster", container="muster"} | json | subsystem="MCP-Tool" | outcome=~"error.*"
```

### Loki — one subject's calls on one server

```
{namespace="muster", container="muster"} | json | msg="tool dispatched" | subject="CiQwOGE4..." | server="kubernetes"
```

`count_over_time` of that stream is the number of calls the subject ran
on the server.

## Verification on a real cluster

After deploying with `muster.observability.otel.endpoint` set:

1. Trigger an MCP tool call from a Claude Code session (any
   `x_kubernetes_*` or `x_prom_*` tool).
2. Tempo: search by `service.name=muster`. Expect a `POST /mcp`
   server span, its `mcp.tools/call` server span, a `tool.<tool>` child
   and an `mcp.tools/call` client span with `gen_ai.tool.name` and
   `mcpserver.name`, with Valkey and HTTP client spans where the call
   reached them. Backend spans (if the backend emits any) join
   through `traceparent`.
3. Mimir:
   `sum(rate(muster_tool_calls_total{outcome="ok"}[1m])) by (tool)` —
   non-zero rate for the called meta-tool.
4. Loki: one row per call in the `MCP-Tool` subsystem with the
   expected `tool`, `outcome`, `duration_s` fields.
