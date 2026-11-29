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
