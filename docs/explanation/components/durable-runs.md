# Durable runs

A muster workflow runs inside one tool call, as its caller, in memory: a restart ends it and
nothing waits, retries or resumes. A process that lasts days, such as an issue on its way from
"Up Next" to production, needs a run that outlives the process that drives it. This page
describes the parts such a run rests on. They are built one at a time; each section says what
exists today.

## Definitions and runs

A [`Procedure`](../../reference/crds.md#procedure) is the definition: the states a process moves
through, the steps each state runs and the transitions between them. A
[`ProcedureRun`](../../reference/crds.md#procedurerun) is one run of it for one subject. muster
drives the Procedures, Triggers, Queues and runs of its own namespace and of every namespace with
a configured [organization principal](../../reference/configuration.md#organization-principals-organizationprincipals),
on the replica that leads (see [Leadership](#leadership)) when `procedures.enabled` turns it on;
the chart leaves it off
([configuration](../../reference/configuration.md#durable-runs)). Who writes them is the chart's
admission policy: Flux writes Procedures, because a Procedure acts as the organization, and only
muster writes runs and the status of both. [ADR 012](../decisions/012-durable-runs-are-a-new-kind.md)
says why this is a kind of its own and not a version of `Workflow`.

A run moves like this:

- **Start.** A new run is pinned to its Procedure's current revision and mode
  (`status.revision`, `status.mode`) and enters the `start` state.
- **Steps.** Entering a state starts a new attempt of it and runs its steps in order. A call step
  calls `<MCPServer>.<tool>` once per attempt, as a [keyed call](#keyed-calls). Its answer is
  kept in `status.results` by the step's id, where later expressions read it. An answer is kept
  up to 64 KiB of encoded JSON, and a run keeps at most 512 KiB of answers in all. A named
  observation's reading is bounded the same way, within what the results leave of the 512 KiB:
  a source is read again, so its reading comes back whole once there is room. An answer or
  reading past either bound is kept as `{"tooLarge": true, "bytes": <its size>}`, and a
  `resultTooLarge` history row names the step or source, the size and the bound (`step` or
  `run`). A run calls the
  servers of its own namespace, so the server is named without a namespace: a Procedure that
  names one as `<namespace>/<name>` is refused (`DefinitionRefused`, naming the step).
- **A tool not served.** When no server serves a step's tool now, the run holds with the
  condition `Blocked`, reason `ToolNotServed`, naming the tool and the step, and tries again with
  backoff: its server may come back. The condition goes once the tool is served, or once the run
  has moved past that step or ended. A source the state reads, a named observation or a task's
  follow, whose tool no server serves sets the condition `SourceNotServed`, reason
  `ToolNotServed`, naming the tool and the source; the run keeps reading it on its poll schedule,
  and the condition goes once the tool is served or the run has ended.
- **Waits.** A `waitUntil` step fixes its deadline when it begins. It can read several named
  observations or poll its own `observe` tool. An optional `id` names the wait. Without one,
  status and history use its definition path, for example `states.ELIGIBLE.steps.0`.
  The run advances when its condition holds. Its history records changes to the answer.
- **Deadlines.** At the deadline muster observes once more: the run acts on what holds at the
  deadline, not on the last answer it saw. If the condition still does not hold, the run follows
  `atDeadline`: `escalate` moves it to the Procedure's `escalate` state with the reason in
  `status.escalation`; the name of a state moves it there.
- **Transitions.** Once the steps are done, the first transition whose `when` holds fires: to
  another state, a new attempt with new call keys, or to the end of the run with an outcome. When
  every transition is false, the run escalates. A run that must escalate
  without an `escalate` state, or from it, ends with outcome `blocked`.
- **Pinning.** A run follows the revision it started on until it ends, whatever the Procedure
  says now. muster compiles each new generation of a Procedure; an accepted one is stored as a
  revision beside the history and becomes `status.currentRevision`, the revision new runs start
  on, while open runs stay where they are. `status.revisions` counts the open runs of each
  revision in use. A generation that does not compile is refused (`DefinitionRefused`, naming
  where) and leaves `currentRevision` as it was.
- **`migrate`.** A revision may map the states of an older generation onto its own. Once it is
  accepted, every open run of that generation moves to the mapped state, recorded as a
  `migrated` row. Where the new state begins with the same steps as the old one up to where the
  run is, the run keeps its place, attempt and wait, so no call is made again; otherwise it
  starts the new state afresh. A mapping that leaves out a state an open run is in is refused as
  a whole (`MigrationRefused`, naming each run and state): no run moves, and none is stranded.
- **Observation tools.** Before each poll, muster checks that the tool declares
  `readOnlyHint: true` from its MCP server. If no server serves the tool, the run holds
  (`ToolNotServed`, above) and tries again on the shared poll schedule. A tool with
  `readOnlyHint: false` (or without the hint) is refused in both live and dry runs
  (`SourceRefused`, reason `NotReadOnly`), and never called. A server that serves the
  namespace's organization principal (`spec.auth.principalAudience`) lists its tools to that
  principal only, so muster reads the hint from the principal's own listing, through the
  principal's live connection to the server, opened first when this muster holds none. A tool
  that listing lacks, every tool of a server that needs a person's sign-in, and every tool of a
  server muster cannot reach as the principal at that moment (Dex or the server unavailable, a
  failed connect in its backoff) counts as not read-only; a later poll reads the hint again. In
  a dry run, a tool declaring `readOnlyHint: true` on a server outside
  `procedures.dryRun.trustedServers` is also refused (`SourceRefused`, reason
  `HintNotTrusted`) while its wait deadline is held.
  muster's own `muster.list_runs` is always trusted; an MCPServer that happens to be named
  `muster` is not.
- **Dry runs.** A run starts in `dryRun` mode when its Procedure's revision has `mode: dryRun`
  (the default), or when its parent run is dry (`spec.dryRun: true`). Switching a Procedure from
  `dryRun` to `live` affects only runs started afterwards; Triggers start one live run for each
  subject whose last run ended `dryRun` without waiting for a version change. In a dry run:
  - Reads of read-only tools on trusted servers (`procedures.dryRun.trustedServers`, by server
    name in the run's namespace) and of `muster.list_runs`, observations, `decide` rules, and
    queue admissions run for real.
  - Every other `call`, `start`, `ensure` and `ask` is recorded as a `held` history row with its
    server, catalogue status, MCP hints (`destructive_hint`, `idempotent_hint`), evaluated
    arguments, idempotency key, observation versions, the principal a live run would have called
    as, and outcome (`not-read-only`, `hint-not-trusted`, or `not-listed`), and is never called. A
    step tool no server serves is held as `not-listed` rather than blocking the run
    (`ToolNotServed`). A tool without `readOnlyHint: true` counts as a write; a step declaring
    `readOnly` is refused at compile time (`DefinitionRefused`, reason `ReadOnlyDeclared`).
  - A `call` step with a `dryRun` CEL expression continues with that assumed result; one without
    leaves its result unknown and ends the run `dryRun` (`status.dryRun.stoppedAt` naming the held
    step with `why: unknown-result`) as soon as a later expression needs it.
  - An `ensure` records a held write only when its evaluated arguments change, persisting its
    digest across polls and restarts.
  - An `ask` with a default records `held` and `answered` (`outcome: default`) immediately and
    continues; one without a default ends `dryRun` (`why: ask-without-default`).
  - A `start` step the run would follow is held and ends `dryRun` (`why: start-would-follow`).
  - When a child run ends `dryRun`, its parent (dry or live) stops `dryRun` at its `run` step
    (`why: unknown-result`).
  - Reaching an `end` transition after holding writes ends with `outcome: dryRun` and records the
    transition's outcome in `status.dryRun.wouldEnd`; reaching an `end` transition with zero held
    writes (for example `withdrawn` before any write) keeps that transition's outcome. Ending a dry
    run releases its queue lease.
- **The outbox.** A step's outcome and the history rows it commits are written together, in the
  run's status (`status.pendingHistory`), with the object's `resourceVersion`, so a concurrent
  writer conflicts instead of being overwritten. muster appends the rows to the history right
  after and drops them from the status with its next write. A run never moves past a row that is
  not written: a failed append is retried, with backoff, before anything else.
- **Deletion.** A deleted run is held by the finalizer `muster.giantswarm.io/history` until its
  last rows are written; its history stays.

Every reconcile reads the run again and decides from its status alone, so a restart, a new leader
or an upgraded build that reads the same status does the same thing next. "Now", for a run's
waits and deadlines, is muster's clock; retries after errors run on the process's own clock.

## Operating a run

Start a run by Procedure and subject. A retry returns the open run in that namespace and
preserves the first caller's inputs. A start after it ends uses the next ordinal. Manual
starts and Triggers share the same conditional Kubernetes create, including the collision
check for subjects whose names normalize alike. Every run muster creates, a child run
included, carries `muster.giantswarm.io/started-at`: its start on muster's clock, to the
nanosecond. A list orders runs oldest first by their creation second, then by that start,
then by ordinal, so runs started within one second, and a subject's successors, keep their
order.

A signal writes its latest value to `status.signals` and a `signalled` history entry to the
same checkpoint. The run watch wakes the leader, including when another replica accepted
the signal. A wait can read `signals.approval == 'go'`. An undelivered signal is unknown
in CEL. Use `has(signals.approval)` to test for delivery, including delivery of a JSON null.
Names use 1–63 ASCII letters, digits and underscores and start with a letter or underscore.
Values are limited to 4,096 encoded JSON bytes each and 64 KiB across the stored map.
A run with 64 pending history entries pauses signal delivery until its history flushes.
Ended runs refuse new signals.

Cancel sets `muster.giantswarm.io/cancel-reason`. The leader cancels owned tasks, requests
cancellation of live children, then runs `onCancel` and records the outcome. A get or list
explains the wait or hold from the run's checkpoint. An inline observation's answer is
bound to its step ID, so a wait with `id: review` and `observe: fixture.pr` reads
`review.approved`. See the [run tool reference](../../reference/mcp-tools.md#procedure-run-tools)
for arguments, results and namespace permissions.

## Shared observations

The leader keeps one namespaced `Observation` for a server, tool and evaluated arguments.
A run subscribes to the named sources referenced by its current state's checked expressions,
including applicable `always` transitions, ensures, and dependencies through `let` and source
arguments. Inline waits subscribe while active. A Trigger can read the same answer. Each
key has one poll schedule. A poll wakes its readers, and the last reader leaving removes the
Observation. A new leadership term reads active sources again before making a deadline decision.

An Observation belongs to one namespace: runs, Triggers and Queue gates share a reading only
with readers of their own namespace, so one organization's answer never reaches another's
runs. The namespace's organization principal authorizes shared reads when present; a principal
that cannot act shows on its Observation as `Unobserved`. In muster's own namespace without a
principal, runs share reads as muster. Task follows and decision responses read as muster
calling as itself. A change of principal or toolset starts a separate reading.

Tools default to one minute between polls and event streams to 15 seconds. The source can
suggest a different interval with `_meta.nextPollMs`. Configuration bounds the suggestion
with `observations.interval.min` and `max` (defaults `1s` and `10m`). A failing source is
polled at the pace it last asked for, without a backoff, so its recovery is seen at the next
interval. An earlier wait deadline brings the poll forward for every reader of that key. A
deadline action waits for its observation inputs to answer at or after the deadline.

An Observation records `lastAttemptAt` and `lastAnswerAt`, including successful unchanged
answers. A failed poll makes it `Unobserved` since the last answer, or since its first
attempt if it has never answered. An unanswered named source is unknown in CEL. A named
wait lists its unmet conditions and their inputs' last answer times in `status.wait.readings`.
For an inline wait, `status.wait.ref` names the Observation with its live freshness.

## Organization namespaces and identity

Runs in an organization's namespace act as that organization's configured
[principal](../../reference/configuration.md#organization-principals-organizationprincipals):

- **Effectful calls.** Before every effectful call (`call`, `start`, `ensure`, `ask` delivery,
  task `cancel` and `onCancel`), muster obtains the namespace's principal context via `ActAs` and
  calls the tool in that namespace (`<MCPServer>.<tool>` resolves only MCP servers of the run's
  own namespace). The principal's subject (`client:<clientId>`) is recorded in the history row's
  `principal` column. No person's token is used, stored or logged even when a person started the
  run.
- **Reads.** Trigger sources, Queue gates, a run's named observations and a wait's own `observe`
  read as the organization's principal, in the run's namespace, through that namespace's
  [shared observations](#shared-observations). A task's `follow` and an `ask`'s answer
  (`klaus.decision`) stay as muster calling as itself: when muster serves MCPServers of several
  namespaces, they see the servers of muster's own namespace only, so a follow or an answer
  tool served from the organization's namespace is refused as not visible. The run records that
  refusal in `status.refusals` with its reason, as it does a call's, and does not read it again
  until its arguments change; it neither polls on nor takes the question's default. A wait that
  depends on a refused follow is unobserved, and `Stalled` (`DeadlinePassed`) past its deadline.
  A task's handle and a question's decision don't change, so the read stays refused while the
  run is in that state: serve the tool where muster's own namespace sees it, then cancel the run
  and start it again.
- **Transient vs. permanent failures.** A transient Dex failure (`ErrOrganizationPrincipalUnavailable`)
  retries with backoff on the process's own clock. Any other `ActAs` failure (such as a missing
  client Secret or a Dex client refusal), any call refusal enforced for the principal
  (`outside-toolset` or `needs-person`) and a tool on a server the caller may not see are
  permanent: they are handled by the run's existing
  refusal path, recorded in `status.refusals` with the reason and in the history with the
  principal's subject, and not retried until the step's evaluated arguments change. A Procedure's
  `classify` rules cannot override a principal refusal or Dex unavailability.
- **Namespaces without a principal.** Runs in muster's own namespace act as muster itself when no
  organization principal is configured for it (history rows record an empty `principal`). Any
  other namespace without a configured organization principal is not watched nor reconciled:
  muster reads and writes the runs of its own namespace and of its organizations' only, so two
  muster installations on one API server leave each other's runs alone. A run in such a namespace
  gets no status from this muster; if one ever reaches it untouched (no finalizer, empty status),
  it is marked `Blocked` (`Reason: NoOrganizationPrincipal`), and a run that any writer has
  started is never written. So before an organization principal is removed from the
  configuration, cancel its namespace's open runs and let them end: afterwards muster no longer
  drives that namespace, and a run still holding muster's finalizer there is deleted only once
  the finalizer is removed by hand.

## Writing a definition

The following two states call tools in a loop. Entering `FIXING` a third time would exceed
its budget, so the run enters `ESCALATED` and records which state exhausted its attempts.
A retry returns to `VERIFYING` and restores the two-attempt budget. Each visit gets fresh
call keys. A transport retry within a visit keeps the original key.

```yaml
start: VERIFYING
escalate: ESCALATED
states:
  VERIFYING:
    steps:
      - {id: verdict, call: checks.verify, args: {subject: "${ subject }"}}
    transitions:
      - {when: verdict.green, end: done}
      - {to: FIXING}
  FIXING:
    attempts: 2
    steps:
      - {call: checks.repair, args: {subject: "${ subject }"}}
    transitions:
      - {to: VERIFYING}
  ESCALATED:
    steps:
      - id: owner
        ask: maintainer
        question: Retry verification?
        options: [retry, stop]
        deadline: 1d
        atDeadline: escalate
        escalateTo: team-maintainers
    transitions:
      - {when: "owner.answer == 'retry'", to: previous}
      - {cancel: stopped by maintainer}
```

Named `observe` sources and `let` bindings are available throughout the definition.
Before its first successful read, a source is unknown in CEL. For example,
`pr.closed || ticket.closed` can become true from either answer. Reading an absent
field of a successful answer sets a `Bug` condition with the expression and the error.
A refused revision identifies the definition path and the CEL column.

An `always` transition can interrupt a wait. Limit it to particular states with `in`
or `notIn`. An `ensure` call keeps a remote value current. The run checkpoints a digest
of its evaluated arguments after a successful call. Repeated polls and controller restarts
only produce another write when the arguments change. With `forEach` and `as`, each
element gets its own checkpoint. An object’s `id` identifies it across edits.

A `start` step keeps the returned handle and polls its read-only `follow` tool. On
leaving the state it calls the configured `cancel` tool for each outstanding handle; when
`cancel` is omitted, the task is left to finish and its handle is listed in
`status.leaving.leftToFinish` and the `leaving` history row.
A `cancel` transition also executes the Procedure’s `onCancel` calls and requests
cancellation of its children. An ordinary end lets children finish.

A rule-mode `decide` step records its answer, rule, evaluated inputs and other free
variables in a `decided` history row. That row holds at most 16 KiB, less than a step's answer
may take, so a rule or `shadow` that reads a large answer whole stops the run with the condition
`Bug`, reason `ExpressionError`, naming the step. Its `inputs` can pick the keys the rule needs
(`inputs: {verdict: "${ ci.verdict }"}`, read as `inputs.verdict`), which keeps the row small.
An `ask` creates a decision with `klaus.create_decision` and polls `klaus.decision`. At the
deadline it polls again before applying a declared default or addressing the question to
`escalateTo`.
A shared `key` lets the decision service deduplicate identical questions across runs
of the same Procedure. Each run records its answer in its own history.

## Queue admission

An `admit` step waits for a lease in a Queue in the run's namespace. A Queue
can serve several Procedures. Its CEL order expressions rank candidates using
`entry.class`, `entry.fields` and the current `leases`. Ties go to the oldest
request and then to the run name. Each grant counts in the same batch. A held
candidate leaves room for other candidates that pass their checks.

Muster checks limits in definition order, then applicable gates in definition
order. A list key counts each different element once per lease. A distinct limit
counts different nonempty values for each key. With `reserveUntilEnded`, a
distinct value keeps its slot between leases until the named Procedure's run
for that subject ends. Bypass classes skip limits. Their leases count toward
subsequent admissions, and gates whose `appliesTo` includes them still apply.

An admit step's `class` and `fields` are templates over the same values as a call's
arguments: `subject`, `input`, step results, named `observe` sources and `let` bindings.
The run polls its named sources as in any other state. Until a source the fields read has
answered, the request waits in the queue with an input error. A run keeps its place in
time when its fields change. A run a Trigger created with `queue` and `fields` waits in
that queue before its first step, its class in `fields.class`. A child run waits at the
admit steps of its own Procedure, like any run.

Gate observations share reads by tool and rendered arguments, and read through the same
path as a run's named sources: as the namespace's organization principal when it has
one. A tool must be read-only. A missing reading or one older than `maxAge` closes the
gate. A decision gate evaluates a CEL rule against the candidate and existing leases.
Source polls follow the tool's `_meta.nextPollMs`. Queue evaluations wake on changed
inputs.

The Queue commits a batch of leases and reservations with one status update.
The Queue's `status.observedGeneration` identifies the policy generation it evaluated.
A lease freezes its entry, queue and ledger versions and the timestamps of the tool
gates it passed. The run copies those versions to `status.admission.inputs` and
records each gate's answer in an `observed` history row before the `admitted`
decision. A new leader can deliver the committed grant with the original answers.
The lease drops the answers once its run has recorded them, without a new ledger version.
A `release` step or the end of the run frees the slot, including the end of
a dry run. The current hold is in `status.admission.hold` on the run.

## History

Every run has a history: one row per state it entered, call it made, observation that changed
something, decision it took and the end it reached. The run's custom resource says where the
run is now; the history says how it got there, and it outlives the resource. Deleting a run
leaves its rows. A question about one run ("why did it wait, what did it call, as whom") is
answered from these rows, not from a label per run in Prometheus.

The history lives in Postgres, in the table `procedure_run_history`, which muster creates on
start when it is given a database (`MUSTER_POSTGRES_DSN`). Without a database, muster keeps the
history in memory, which is enough for a local trial and lost on restart.

| Column | Meaning |
|---|---|
| `run_uid` | The UID of the run's resource. It identifies the history after the resource is gone. |
| `seq` | The row's position in its run's history, from 1, without gaps. |
| `at` | When the event happened, on muster's clock. |
| `namespace`, `run_name`, `procedure`, `revision`, `mode` | The run, its definition, the revision of the definition it is pinned to, and whether it runs live or dry. |
| `kind` | `entered`, `called`, `held`, `observed`, `decided`, `answered`, `signalled`, `migrated`, `waitPassed`, `child`, `childUpdated`, `childrenCancelled`, `resultTooLarge` or `ended`. An `observed` row is a tool's answer; a wait that holds or reaches its deadline is `decided`, and a change in a parent's view of its children is `childUpdated`. |
| `state`, `step`, `attempt` | Where in the definition the event happened; `NULL` when it belongs to none. |
| `tool`, `server`, `listed`, `destructive_hint`, `idempotent_hint`, `idempotency_key`, `principal` | For a call or held write: the tool, MCP server name, whether the tool was listed in the catalogue, its MCP hints (defaulting to destructive and non-idempotent when unannotated), the key that makes a retry a no-op, and the subject it was (or, held, would have been) made as. An `observed` row names its tool and the subject that read it. The `principal` of a call or read is the organization principal's Dex subject (`client:<id>`), empty when muster made it as itself. |
| `outcome` | The result in one word: `ok`, `refusal`, `transient`, `not-read-only`, `hint-not-trusted`, `not-listed`, `default`, or the end a run reached. |
| `arguments`, `observation_versions` | The event's data as JSON, at most 16 KiB each: a call's arguments, the values an observation changed to, a decision's inputs; and for a held write, the digests of the named observations it depended on. Arguments past 16 KiB are kept as `{"tooLarge": true, "bytes": <their size>}`, so an answer of 16 to 64 KiB is whole in the run's status but only its size in the history; a decision whose record passes the bound is not taken (see [Writing a definition](#writing-a-definition)). |

### Ordered without gaps, retried without duplicates

The run numbers its rows itself and writes the numbered rows into its status before it appends
them to the table. The history then holds exactly the transitions the run committed, in the
order it committed them, and `seq` runs 1, 2, 3… with no gap. A reconcile that crashed after
appending appends the same numbered rows again; the table keeps the first copy of each number.

### Append-only

For separate database roles, set `MUSTER_POSTGRES_DSN` to a runtime login that owns no tables
and `MUSTER_POSTGRES_MIGRATE_DSN` to the schema owner in the same database. On each start
muster applies outstanding migrations as the owner. It grants the runtime login `SELECT`
and `INSERT` on `procedure_run_history` and `procedure_revisions`, and `SELECT` on
`procedure_run_history_schema`, which records the applied migrations.

Muster closes the owner pool after setup. The runtime login can append entries and read them
back. PostgreSQL rejects attempts to update, delete or truncate either data table at the
privilege check. Triggers on both tables also reject these operations if a role later gains
the privileges.

With only `MUSTER_POSTGRES_DSN`, muster applies migrations as the runtime role. The migrations
revoke `UPDATE`, `DELETE` and `TRUNCATE` from the owner and `PUBLIC`. An owner retains the
power to change grants and drop triggers. In either configuration muster refuses a schema
version newer than its build supports.

## Long steps

Before the first delivery of a `start` or an `ask`, the run freezes the call in
`status.pendingCall`: its tool, arguments and key. A retry replays that same call, and so does
a cancellation that comes before the handle is saved, so the provider sees one key and muster
learns the handle it has to cancel. The run saves the returned `handle` before advancing. The
`follow` tool receives that handle and refreshes the step result while the state is active,
at least every `maxSilence`. An answer with `ended: true` releases the handle. On any earlier
exit, muster calls `cancel` with the saved handle and a stable cleanup key; a refused `cancel`
is held like any other refused call. The tools must honour idempotency keys across retries,
including a retry after the provider succeeded and muster lost its response.

A reported `heartbeatAt` older than `maxSilence` sets `Stalled` with reason `HeartbeatSilent`.
When a task follow fails, `wait.unobservedSince` records the first failure. A failed re-read five
minutes past a deadline sets `Stalled` with reason `DeadlinePassed`. A successful read clears
the visibility failure and lets the run evaluate its deadline action. The gauge
`muster_procedure_stalls` counts open stalled runs by Procedure and namespace.

An `ask` creates a decision through `klaus.create_decision` and polls the read-only
`klaus.decision` tool. Its wait shows the party and decision reference. At the deadline a
fresh open reading applies a declared default, or re-addresses the question to `escalateTo`.
Without a default the decision remains open. Set `reversible: false` to reject a default on
an irreversible choice. A shared `key` identifies one decision per namespace and recipient.
Each run checkpoints an `answered` history entry when it consumes an answer or a default. A
default's entry is stamped at the deadline, with the reading it relied on as evidence.

A `decide` step records the rule text, revision, evaluated inputs, and the values of the names
its expression reads. Its `type` (`choice`, `yesno` or `score`) checks the answer. The rule
selects the result. In `shadow` mode the `shadow` expression's answer, or its error, is
recorded next to the rule's as evidence only. Either can read an earlier tool result.

A `run` step retains its children in first-seen order and exposes their names, states,
outcomes and visited states in the step result. Each new `forEach` element gets a stable
child name such as `fan-out-change-fixture-p2-x-1`. Children use the same normalized
Procedure, subject and ordinal as other runs. Long names keep a readable prefix, a
digest and the ordinal within 63 characters. A different parent or step requesting
the same subject gets a new ordinal. On restart, muster uses the parent UID and
creation key to recover the same child, including children with older digest names.
A normal end lets children finish. A `cancel` transition or the run annotation
`muster.giantswarm.io/cancel-reason`, whose value is the reason, cancels owned tasks,
requests cancellation of each live child, then runs the definition's `onCancel` calls in
order. `status.leaving` remains visible until muster has checkpointed these effects. A
deleted run that owns such work is cancelled with the reason `run deleted` before its
finalizer is removed.

A historical wait deadline uses successful durations from other runs of the same Procedure
UID, namespace, state and step. The first wait uses `atLeast`. Later waits take the larger
of that floor and `times` the nearest-rank `quantile`. Each run fixes the resulting deadline
before polling.

## Leadership

One muster replica drives durable runs at a time: the one that holds the Lease `muster` in
muster's namespace (`coordination.k8s.io/v1`). The other replicas keep serving their other
traffic and campaign for the Lease; `spec.leaseTransitions` counts the handovers.

- **Handover.** A replica that shuts down stops the work it leads first and only then releases
  the Lease, so a follower takes over within a retry period, about two seconds, and never while
  the old leader is still at work. A replica that crashes holds the Lease until it expires: a
  follower takes over 15 seconds after the last renewal it saw.
- **Losing the Lease.** A replica that can't renew stops what it leads, keeps running and
  campaigns again as a follower. muster does not exit for it: it is also the gateway people and
  agents are connected to.
- **Fencing.** A leader cut off from the API server still believes it leads until its renewals
  have failed for the renew deadline, and a call it starts in that time could reach a tool after
  a follower took over. So the leader records when it sent the last renewal the API server
  accepted, and every effectful call is checked against that first: 10 seconds after it, the
  fence closes. A follower takes over 15 seconds after the last renewal it saw at the earliest,
  so at least 5 seconds lie between the fence closing and the earliest takeover. A call already
  in flight when the fence closes is retried by the new leader with the same idempotency key.

The election and the fence run on the process's own clock, not on the clock a test advances:
what they guard against is measured on the other replicas' clocks.

A TLA+ model of the election and the fence,
[`internal/durable/leader/tla`](https://github.com/giantswarm/muster/tree/main/internal/durable/leader/tla),
checks these timings: with them, at most one replica passes the fence, and only while the Lease
names it. It also shows that the order of calls across a handover is not kept by the timings. A
call that takes longer than the 5-second gap, or a request still on its way after a graceful
handover, can reach its tool after a call of the new leader. The idempotency key is what keeps
such an effect single.

| Metric | Meaning |
|---|---|
| `muster_procedure_controller_leader{lease}` | 1 while this replica leads and its fence is open, else 0. Every replica reports, so "no replica leads" is visible. |
| `muster_procedure_controller_leader_decisions_total{lease,decision}` | This replica's decisions: `acquired`, `lost`, `released`, and `fenced` for each call the fence refused. |

## Keyed calls

Every effectful call a run makes carries an idempotency key that names the call, not the
request: by default the run's UID, the state, the attempt of that state and the step
(`<run-uid>/STARTING/1/start`). muster sends it in the request's `_meta` as
`giantswarm.io/idempotency-key`. The retries after a transient failure carry it, and so does the
repeat after a crash between the call and the checkpoint that records its answer. A tool that
honours the key does the effect once. A run that loops back into a state starts a new attempt
and makes a new call with a new key.

A run in a namespace with an organization principal makes its calls as that principal, which
sees the servers of its organization's namespace. Every other call of a run is muster calling as
itself, and so are the follow of a task and the answer to a question, which muster started: when
muster serves MCPServers of several namespaces (`mcpServerNamespaceSelector`), such a call sees
the servers of muster's own namespace and no other; it carries no person's token, so it never
asks the API server what a person may see. A tool on a server the caller may not see is a
refusal that names why, not a transient failure.

Delivery is at least once. muster records each answer in the run's status before it makes the
next call, so a call whose answer was recorded is never made again; only the call in flight
when muster stopped can be repeated, with its key. Before each request muster checks the
leader's fence (see [Leadership](#leadership)) and makes none once it is closed.

| Outcome | When | What muster does |
|---|---|---|
| `ok` | The tool answered. | The run continues with the answer. |
| `refusal` | The tool answered with `isError`, a refusal rule matched, the organization principal may not make the call, or its server is one the caller may not see. | Records the reason and holds the step until its evaluated arguments change. |
| `transient` | The tool could not be reached, answered HTTP 429 or 5xx, or timed out. | Up to five requests in all, 100 ms apart and doubling, on the process's own clock; then the run tries again later. |
| `bug` | A protocol error or a bug rule matched. | Sets the run’s `Bug` condition and increments `muster_procedure_bugs_total`. |

## Metrics

The controller reports the runs it drives, with no label per run: a question about one run is
answered from its [history](#history). The elector's metrics are under [Leadership](#leadership).

| Metric | Meaning |
|---|---|
| `muster_procedure_runs{namespace,procedure,state,mode}` | Open runs in each state. |
| `muster_procedure_run_state_age_seconds{namespace,procedure,state,mode}` | How long the oldest open run in that state has been in it, on muster's clock. |
| `muster_procedure_state_duration_seconds{procedure,state,mode}` | Histogram of the time runs spent in a state, recorded as they leave it; buckets from a second to a week. |
| `muster_procedure_held_writes_total{namespace,procedure,mode}` | Writes held instead of executed during dry runs. |
| `muster_procedure_bugs_total{procedure}` | New bug conditions committed by this controller. |
| `muster_procedure_reconcile_errors_total{kind,reason}` | Errors reconciling a `run` or a `procedure`: `get`, `list`, `history` (an append failed), `status` and `conflict` (a status write), `finalizer`, `revision`, `unresolved` (a tool muster cannot resolve), `transient` (a call to retry), `poll`, `refused` (a follow or an answer refused), `blocked`. |
| `muster_procedure_waits_past_deadline{namespace,procedure}` | Open waits whose deadline has passed. Every Procedure muster knows reports, 0 included, so "nothing is late" is told apart from "nothing reports". |
| `muster_procedure_stalls{namespace,procedure}` | Open runs with a true `Stalled` condition: a followed task's heartbeat is older than its `maxSilence`, or a wait is past its deadline and can't be re-observed. Every Procedure muster knows reports, 0 included. |
| `muster_queue_admission_evaluations_total{namespace,queue}` | Admission evaluations. |
| `muster_queue_admissions_total{namespace,queue}` | New leases committed to the ledger. |
| `muster_queue_held{namespace,queue,limit,gate}` | Runs held by each limit or gate. |
| `muster_queue_age_seconds{namespace,queue}` | Age of the oldest waiting run. |

## Triggers

The leader watches Triggers alongside Procedures and runs. It reads the runs for the
Procedure and conditionally creates each new run before checkpointing the answer. Two
triggers racing to start the same subject choose the same name. The API server accepts one
create. A successor carries the new subject version and an incremented ordinal in its
immutable spec. See the [Trigger reference](../../reference/crds.md#trigger).

The controller exports `muster_trigger_polls_total`, `muster_trigger_gaps_total` and
`muster_trigger_runs_started_total`. The counters count trigger reads, newly checkpointed
gaps and successful creates, respectively. Tool and event sources require an organization
principal for their namespace. A missing principal leaves the trigger Unobserved.
Schedule triggers use the controller clock and need no external source.
