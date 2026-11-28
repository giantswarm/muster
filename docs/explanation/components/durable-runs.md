# Durable runs

A muster workflow runs inside one tool call, as its caller, in memory: a restart ends it and
nothing waits, retries or resumes. A process that lasts days, such as an issue on its way from
"Up Next" to production, needs a run that outlives the process that drives it. This page
describes the parts such a run rests on. They are built one at a time; each section says what
exists today.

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
| `kind` | `entered`, `called`, `held`, `observed`, `decided`, `answered`, `migrated` or `ended`. |
| `state`, `step`, `attempt` | Where in the definition the event happened; `NULL` when it belongs to none. |
| `tool`, `idempotency_key`, `principal` | For a call: the tool, the key that makes a retry of it a no-op, the subject it was made as. |
| `outcome` | The result in one word: `ok`, `refusal`, `transient`, `held`, the end a run reached. |
| `arguments` | The event's data as JSON, kept small: a call's arguments, the values an observation changed to, a decision's inputs. |

### Ordered without gaps, retried without duplicates

The run numbers its rows itself and writes the numbered rows into its status before it appends
them to the table. The history then holds exactly the transitions the run committed, in the
order it committed them, and `seq` runs 1, 2, 3… with no gap. A reconcile that crashed after
appending appends the same numbered rows again; the table keeps the first copy of each number.

### Append-only

The history is evidence, so the process that writes it must not be able to rewrite it. The
schema revokes `UPDATE`, `DELETE` and `TRUNCATE` on the table from every role, its owner
included, and a trigger refuses those statements should a grant ever come back. muster's own
role can insert and select rows, nothing more:

```text
muster=> DELETE FROM procedure_run_history;
ERROR:  permission denied for table procedure_run_history
```

The table's owner can still grant itself the privileges back and drop the trigger. Where that
matters, an administrator applies the schema as another role and gives muster a role that may
only insert and select: muster reads the schema version on start and, finding it current,
creates nothing. A muster that finds a schema newer than it knows refuses to start rather than
write rows a newer release may not expect.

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

Delivery is at least once. muster records each answer in the run's status before it makes the
next call, so a call whose answer was recorded is never made again; only the call in flight
when muster stopped can be repeated, with its key. Before each request muster checks the
leader's fence (see [Leadership](#leadership)) and makes none once it is closed.

| Outcome | When | What muster does |
|---|---|---|
| `ok` | The tool answered. | The run continues with the answer. |
| `refusal` | The tool answered with `isError`. | No retry. |
| `transient` | The tool could not be reached, answered HTTP 429 or 5xx, or timed out. | Up to five requests in all, 100 ms apart and doubling, on the process's own clock; then the run tries again later. |
| `bug` | A JSON-RPC error: a request the tool can't parse, an unknown tool or argument. | No retry. |
