# Workflow Orchestration Component

## Purpose
Executes multi-step workflows with advanced templating, state tracking, and dynamic tool generation. The workflow engine transforms complex, multi-step platform operations into simple, single-command executions.

## Key Responsibilities
- **Workflow Definition Management**: Parse and validate YAML workflow definitions
- **Dynamic Tool Generation**: Generate `workflow_<name>` execution tools for each defined workflow
- **Step Execution**: Execute workflow steps with dependency management and error handling
- **Template Processing**: Advanced argument templating with variable substitution
- **Runs**: Every run of a workflow is kept in the run store, driven the same way whoever starts it
- **Cross-Tool Integration**: Orchestrate core tools, external MCP tools, and services

## Component Architecture

### Key Files
- `executor.go`: The step machine: runs a workflow's top-level steps from a run's state
- `driver.go`, `driver_worker.go`: Start runs inline, commit each step, resume due runs on any replica
- `runstore/`: The run store: Postgres for several replicas, memory for one
- `api_adapter.go`, `api_adapter_runs.go`: API integration and the run tools

### Tool Generation Pattern
Each workflow definition automatically generates a corresponding execution tool:

```
.muster/workflows/connect-monitoring.yaml → workflow_connect-monitoring
.muster/workflows/check-cilium-health.yaml → workflow_check-cilium-health
.muster/workflows/login-management-cluster.yaml → workflow_login-management-cluster
```

## Advanced Features

### **Template Processing**
- **Input Variables**: `{{ .input.argName }}` for workflow arguments
- **Step Results**: `{{ .results.stepId.fieldName }}` for step result chaining —
  every step's result is referenceable by later steps regardless of any flag
- **One Expression Language**: step args, condition templates, and condition
  `jsonPath` expectations all use the same Go-template/sprig engine and the same
  path navigator (dotted paths with array indexing, e.g. `items[0].name`)
- **Default Values**: Built-in support for argument defaults
- **Type Validation**: Schema validation for all arguments

### **Result Shaping**
- **`output` flag**: marks the steps whose results are included in the returned
  document (the deprecated `store` flag is a backwards-compatible alias)
- **`output` template**: a workflow-level templated object rendered against
  `.input` / `.results` / `.vars` after all steps complete, returned in place of
  the default response to produce a small, structured result (JSON types are
  preserved)

### **Runs**
- **One engine**: a `workflow_<name>` call creates a run in the run store, holds
  its lease and drives it inline, so a workflow without waits ends inside the
  call and returns its result, with the run's ID under `run_id`. See
  [Workflow runs](#workflow-runs).
- **History**: every run, its steps and its events are kept;
  `core_workflow_run_list` and `core_workflow_run_get` read them
- **Cancel and retry**: `core_workflow_run_cancel` stops a run before its next
  step; `core_workflow_run_retry` queues a failed run again from the step that
  failed

### **Tool Integration Patterns**
Workflows seamlessly orchestrate across tool types:

```yaml
steps:
  # External MCP tool usage
  - id: "kubernetes-action"
    tool: "x_kubernetes_port_forward"

  # Conditional execution
  - id: "health-check"
    tool: "core_service_status"
    args:
      name: "monitoring-service"
```

## Integration with muster Ecosystem

### **Service Management Integration**
Workflows orchestrate services:
- Monitor health with `core_service_status`
- Manage lifecycle with start/stop/restart operations

### **MCP Server Coordination**
Workflows can coordinate multiple external MCP servers:
- Infrastructure management (Kubernetes)
- Monitoring setup (Prometheus, Grafana)
- GitOps operations (Flux)

### **Configuration Persistence**
All workflow definitions persist in `.muster/workflows/` enabling:
- Version control of operational procedures
- Team sharing of standardized workflows
- Consistent execution across environments

This architecture transforms complex, error-prone manual procedures into reliable, repeatable, single-command operations that AI agents can execute consistently.

## Workflow runs

Every run of a workflow is a row in muster's run store, whatever started it.
Workflows without waits behave as they always did: the run ends inside the
`workflow_<name>` call. What changes is that the run is kept, and that a run
can go on without the process that started it.

### The run store

- **Postgres** when `postgres.dsn` (chart: `muster.postgres.existingSecret`) is
  configured. Runs survive a restart and move between replicas. The schema is
  applied on start by versioned migrations, as the schema owner when a migrate
  DSN is configured (the runtime role then creates nothing). Steps and run
  events are partitioned by the month their run was created in.
- **Memory** otherwise: one replica only (as for Valkey-less OAuth state),
  local mode and tests. Runs are lost when the process ends, and they do not
  move between replicas; the chart does not refuse several replicas without a
  database, but each runs its own.
- A configured database is never replaced by memory: muster waits for it at
  start, and fails its start when it does not answer.
- When the store cannot keep a run (a database outage), the call fails with
  `the workflow run store failed`, and
  `muster_workflow_run_store_errors_total` counts it.

A run keeps the Workflow spec it started with (later edits apply to new runs
only), its input (with every value passed to a sensitive tool argument
redacted), its result or error, who started it, its lease and the state it
needs to go on: the position of its next top-level step and what the steps
before it produced. Every payload is capped at 256 KiB; a larger one is
replaced by a marker and the run is flagged `truncated`. A completed run drops
its state; a failed run keeps it for a retry.

Statuses: `queued`, `running`, `waiting` (open) and `completed`, `failed`,
`cancelled` (ended). A step that returns an error result without
`allowFailure` fails its run (the call still returns that error result).

### Driving runs

- The replica that receives a `workflow_<name>` call creates the run with a
  lease and runs it inline, as the caller. After every top-level step it
  commits the step's rows and the run's state, with the next step marked in
  flight, before that step starts.
- A worker on every replica claims the runs that are due: queued runs, waiting
  runs whose wake time passed, and running runs whose lease expired because
  their replica stopped. Postgres hands them out with `FOR UPDATE SKIP
  LOCKED`; there is no leader. A replica renews the lease of a run it drives
  every 10 s (the lease lasts 30 s) and polls for due runs about every second.
- A resumed run acts as whoever started it: an organization principal from
  its own credentials, a person from their muster session (with their login's
  ID token when muster signs people in). When muster cannot act as them any
  more -- the person's sign-in is gone -- the run fails with that reason; it
  never acts as anyone else. A run whose tools are missing on resume (a server
  still connecting after a restart) is put back for 10 s at a time, for up to
  5 minutes.

### Crashes and idempotency

A step a crash interrupted (the run's state marks it in flight) is repeated
only when every tool it calls -- its own, its condition's and its sub-steps' --
declares `readOnlyHint` or `idempotentHint`. Otherwise the run fails as
interrupted, naming the step and the tools, after its `onFailure` steps ran.
A forEach or parallel step counts as one step.

Every tool call a run makes carries `_meta["giantswarm.io/idempotency-key"] =
"<run>/<step>/<attempt>"`. `<step>` is the step's ID with `_<index>` per
forEach iteration (as in its result key), `.condition` for a condition's
tool, `.page<n>` for later pages of a paginated step and an `onFailure.`
prefix for cleanup steps. A repeat after a crash sends the same key, so a
tool that honours keys makes its effect once. A retry is a new attempt and
sends a new key.

A run whose input held a value for a sensitive tool argument keeps no such
value, so it cannot resume after a crash or be retried.

### Run tools

| Tool | Does |
| --- | --- |
| `core_workflow_run_list` | Runs, newest first, filtered by `workflow_name`, `status` and `subject`; pages of `limit` (default 50, at most 1000) follow each other by `cursor` (the previous page's `next_cursor`) |
| `core_workflow_run_get` | A run with its steps (`include_steps`, default true), or the steps of one `step_id` |
| `core_workflow_run_cancel` | Cancels a queued or waiting run at once and a running run before its next step; no `onFailure` steps run |
| `core_workflow_run_retry` | Queues a failed run again from the step that failed, as that step's next attempt; it acts as its starter, and a person retrying their own run lends it their current session |

**Who sees a run:** the caller who started it, and every caller who sees the
Workflows of its namespace. Workflows are read in muster's namespace and every
caller sees them, so every caller sees the runs there. Who sees a run can
cancel and retry it, as who sees a Workflow can run it. List and get are
read-only (on the governance safe list); cancel and retry are writes.

### Retention

Ended runs and their history are kept for `workflowRuns.retention` (default
`720h`, 30 days); open runs are never deleted. Each replica deletes ended runs
past retention in batches once an hour and drops the monthly partitions whose
runs are all gone. The memory store also keeps at most 10,000 ended runs.

### Metrics and events

`muster_workflow_runs_total` and `muster_workflow_run_duration_seconds` (by
`workflow` and `status`), `muster_workflow_run_store_errors_total` and the
gauge `muster_workflow_runs_open` (open runs by `workflow` and `status`). The
Kubernetes events are `WorkflowRunStarted`, `WorkflowRunCompleted`,
`WorkflowRunFailed` and `WorkflowRunCancelled`. The run store also keeps run
events (`started`, `waiting`, `resumed`, `completed`, `failed`, `cancelled`)
with a store-wide sequence number and the transaction that appended them.
Clients follow them as the MCP event type `core_workflow_run`: by poll or
stream, narrowed by workflow, namespace, subject and type, for the runs
`core_workflow_run_list` shows them, from a cursor that never passes an event
still being committed. See
[muster's own events](../mcp-events.md#core_workflow_run-workflow-runs).
