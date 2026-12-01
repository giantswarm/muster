# ADR-012: Durable runs are a new kind, Procedure, beside Workflow

## Status

Superseded by [ADR 013](013-workflows-run-on-one-engine.md). The kinds and their engine shipped
in 5.67.0 and were removed in 6.0.0; the record below is kept as it was decided.

## Context

A muster `Workflow` runs inside one tool call: `workflow_<name>` evaluates Go templates and jq
over the call's arguments and the answers of earlier steps, calls one tool after another as its
caller, and returns. It lives in memory for the length of that call. A restart ends it, and
nothing waits, retries or resumes; the `WorkflowExecution` it leaves behind is a record, not
something that runs.

A process that lasts days, such as an issue on its way from "Up Next" to production, needs
something else: a definition of states, the steps each state runs and the transitions between
them, and a run of it that is a resource of its own. Such a run outlives the muster process that
drives it, waits for an observation with a deadline, is driven by whichever replica leads, is
pinned to the revision of the definition it started on, and keeps a history.

The question is where that definition lives: in the `Workflow` kind, as a new version of it, or
in a kind of its own.

## Decision

Durable definitions are a new kind, `Procedure`, and each of their runs is a `ProcedureRun`, both
in `muster.giantswarm.io/v1alpha1`. `Workflow` stays as it is: Go templates, jq, one tool call.

- A `Procedure` holds states, steps (a call, or a `waitUntil` that polls a read-only tool with a
  deadline), transitions and the migrations of older revisions. Its expressions are CEL.
- A `ProcedureRun` names its Procedure and subject; its status is where the run is, written by
  muster alone.
- The names live in one place: the kind and resource constants in
  `pkg/apis/muster/v1alpha1/procedure_types.go` and the Go type names. The controller, the chart's
  RBAC and admission policy, and the test harness take them from there, so a rename is one change.

`Procedure` says what the kind is for: a fixed way of carrying something out, step by step, that
an organization agrees on. muster uses the word nowhere else.

## Alternatives considered

### A `v1alpha2` of `Workflow`

A new version of the `Workflow` CRD would keep one kind for "steps that call tools". It does not
work: every version a CRD serves must convert into every other, because the API server stores one
version and serves the others through conversion. Nothing converts a one-call template, with its
Go templates and jq, into a state machine with waits, deadlines and transitions, and nothing
converts a state machine back. The two also have different lifecycles: a `Workflow` is called and
returns within one request; a `Procedure`'s run is a resource that outlives muster's process,
leader changes and upgrades. One kind for both would give every field two meanings.

### The name `StateMachine`

`StateMachine` says how the definition is built, not what it is for. muster's orchestrator also
already calls the lifecycle of its services a state machine, so the word would mean two things in
one codebase.

### The name `Run`

`Run` for the runs is short, but another project already serves a `Run` kind, and
`kubectl get runs` would be ambiguous on a cluster that has both. `ProcedureRun` names its
definition.

## Consequences

- `Workflow` users keep what they have; nothing about `workflow_<name>` changes.
- Two kinds and their CRDs are added (`procedures.muster.giantswarm.io` with short name `proc`,
  `procedureruns.muster.giantswarm.io` with `prun`); the CRD chart ships five CRDs.
- Durable runs get their own vocabulary, independent of the workflow engine's: CEL instead of Go
  templates and jq, states and transitions instead of a step list. The two engines share no code
  and can evolve apart.
- The chart grants muster RBAC on the new kinds and a Lease, and an admission policy decides who
  writes them: Flux writes Procedures, muster writes ProcedureRuns and the status of both.
