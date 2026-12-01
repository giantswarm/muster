// Package runstore keeps every Workflow run: the run itself, the steps it
// ran and the events it went through. A run is a row, whatever started it: a
// person's workflow_<name> call today, an event or a parent run later. Any
// replica drives a run by holding its lease; a run that waits holds no
// goroutine and no memory, only its row.
//
// # Stores
//
// Store has two implementations. Postgres is the one for production: several
// replicas share it, and a run outlives the replica that started it. Its
// schema is applied on start by versioned migrations, as the schema owner
// when a migrate DSN is configured. Memory serves a single replica, local
// (filesystem) mode and unit tests: its runs end with the process.
//
// # Runs, steps and events
//
// A run carries the Workflow spec it started with (later edits apply to new
// runs only), its input, its result or error, who started it (Starter), its
// lease and the execution state the driver needs to go on after a restart.
// The state is opaque to the store: the driver encodes and decodes it.
//
// Steps are the run's history, one row per tool step that ran, appended and
// never changed. Run events (started, waiting, resumed, completed, failed,
// cancelled, and signalled, delivered and held) are appended with a
// store-wide sequence number, so a reader can follow every run's changes
// from a cursor (Events).
//
// # Following the run events
//
// Postgres numbers events as transactions append them, but commits them in
// whatever order the transactions end, so a reader that went on from the
// highest seq it saw could pass an event still being committed. Each event
// therefore keeps the ID of the transaction that appended it, and Events
// reads in the order of transaction, then seq (EventPosition), and only the
// events of transactions older than the oldest one still open: the head
// (EventBounds). A reader that goes on from the last position it read, or
// from the head, misses nothing. Retention records the position of the
// newest event it deleted, so a reader behind it learns that it missed
// some. Observed tells this replica's followers when a write appended
// events.
//
// # Leases
//
// Claim hands due runs to a replica: queued runs, waiting runs whose wake
// time passed, and running runs whose lease expired because their replica
// stopped. Postgres claims with FOR UPDATE SKIP LOCKED, so replicas never
// claim the same run and need no leader. Checkpoint commits a step's rows and
// the run's state in one transaction, and only while the caller still holds
// the lease: a replica that lost it learns so (ErrLeaseLost) instead of
// overwriting the new holder's work.
//
// # Concurrency limits
//
// A run may count against concurrency limits of its workflow (Limit). A
// queued run with limits is admitted when it is created if each limit has
// room, else it is held (Run.Held says why) and no replica claims it. When
// an admitted run ends, the held runs of its workflow that share one of its
// keys are admitted oldest first while there is room. Postgres serializes
// admission per workflow with a transaction lock, counts admitted runs with
// a GIN index over their keys and finds held runs by an index of their own.
//
// # Event subscriptions
//
// A Subscription is an MCP event type muster polls for the Workflows that
// start runs on it and for the runs that wait on it, shared by everyone who
// names it with the same arguments in the same namespace as the same
// principal. Replicas lease due subscriptions as they lease runs. Deliver
// records each occurrence once per subscription (deliveries, kept for the
// retention), starts the runs it starts -- one open run per workflow and
// subject -- and appends it as a delivered event to the open runs subscribed
// to it, waking those that wait, in the same transaction as the cursor that
// moves past it. A subscription no one uses, and that no open run waits on,
// is dropped after a grace period.
//
// # Dry runs
//
// A run keeps whether it is dry (Run.DryRun), which lists filter on and open
// counts carry; a step a dry run held keeps what its call would have sent
// (Step.Held). One open run per workflow and subject counts dry and live
// runs apart, and a dry Workflow's subscription has a key of its own
// (SubscriptionKey).
//
// # Scale and retention
//
// Lists are keyset-paginated (a cursor, never an offset) and filtered by
// indexed columns; nothing loads every run. Steps and events are partitioned
// by the month their run was created in (Postgres), so retention drops whole
// partitions once none of their runs is left. Ended runs are deleted in
// batches once they ended longer ago than the retention; open runs are never
// deleted. Memory applies the same age and keeps at most MemoryMaxEndedRuns
// ended runs.
//
// # Payloads
//
// Every payload a run or step keeps (input, result) is capped at
// MaxPayloadBytes; a larger one is replaced by a marker and the row is
// flagged truncated (Cap).
package runstore
