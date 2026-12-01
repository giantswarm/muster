# ADR-013: Workflows run on one engine

## Status

Accepted, 2026-12-01. Supersedes [ADR 012](012-durable-runs-are-a-new-kind.md).

## Context

Long work, such as an issue on its way through a software delivery lifecycle, an alert being
handled or a mail being answered, does not fit into one tool call. Its runs start from events
outside muster, wait minutes or weeks without holding a call open, are admitted under limits,
start child runs, can run dry before they act, and keep a history. An installation may see
millions of them.

The 5.67.0 release candidates built this as a separate kind and engine beside `Workflow`
(ADR 012): `Procedure`, `ProcedureRun`, `Trigger`, `Queue` and `Observation`, with CEL
expressions, a history in Postgres and one replica elected on a Lease to drive the runs. It
doubled the concepts that people write and muster keeps: two definition languages, two kinds of
run, two sets of tools for one job. No stable release shipped it, and it is removed.

`Workflow` runs its steps inside the `workflow_<name>` call, as the caller. Each run leaves a
`WorkflowExecution` object in etcd: written twice, pruned by listing every record, and capped at
21 days or 10,000 records. etcd is the cluster's own control-plane store; it cannot hold millions
of runs.

## Decision

There is one engine, and every `Workflow` run goes through it.

- Every run is a record in a run store: Postgres in a cluster, memory for a single replica (the
  local mode and unit tests).
- A run is driven the same way whoever starts it: a `workflow_<name>` call, an event or a parent
  run. A run without waits ends inside the call that started it, as it does today.
- Any replica drives due runs. It claims a run with a row lease and commits each step's result
  before the next step. There is no leader election.
- `WorkflowExecution` goes: one object per run in etcd does not scale to millions of runs.
- Triggers are subscriptions under the MCP events extension (SEP-3415,
  `io.modelcontextprotocol/events`). muster supports it as a client, to the servers it
  aggregates, and as a server, to its own clients, which can follow muster's own runs this way.
- Admission limits, waits, loops, child runs and a dry run become fields of the existing
  `Workflow` kind, not of a new one.

## Alternatives considered

### Keep the separate kind and engine

It works, but every concept exists twice: a definition language of its own (CEL, states and
transitions) beside Go templates and jq, a run of its own beside `workflow_<name>`, and tools of
their own. A person writing a workflow has to choose an engine before writing the first step,
and every improvement has to be made in both.

### Keep `WorkflowExecution` as the run record

Every write is a Raft commit in the control plane's store, every prune lists every record, and
the store's quota is a few GiB. It holds thousands of runs, not millions.

### Triggers that poll tools

The separate engine started runs from tools it polled and diffed. Events let the server say what
changed and pace its clients; polling stays only as the bridge for a tool that offers no events.

## Consequences

- An installation whose runs must survive a restart, or that runs more than one replica, needs a
  Postgres database.
- There is no Lease leader: replicas claim runs and event subscriptions with row leases.
- Breaking for users of `WorkflowExecution` and the `core_workflow_execution_*` tools, which are
  replaced by run tools on the store.
- MCP servers are expected to offer events; muster bridges a tool without events by polling it.
- The five CRDs of the 5.67.0 release candidates stay on a cluster that ran one, kept by their
  `helm.sh/resource-policy: keep`. The
  [muster-crds upgrade notes](https://github.com/giantswarm/muster/blob/main/helm/muster-crds/UPGRADE.md)
  say how to delete them.
