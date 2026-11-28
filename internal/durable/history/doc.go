// Package history is the record of what a durable run did: one row per state
// it entered, call it made, observation that changed something, decision it
// took and the end it reached, appended in order and never rewritten.
//
// A run's live state is its custom resource; it says where the run is now.
// The history says how it got there, and it outlives the resource: deleting a
// run leaves its rows. A question about one run ("why did it wait, what did it
// call, as whom") is answered from these rows rather than from a label per run
// in Prometheus.
//
// # Append-only
//
// With a separate migration login, muster prepares the schema as its owner
// on every start, grants the runtime login SELECT and INSERT on history and
// revisions and SELECT on the schema version, then closes the owner pool.
// With one login, the migrations revoke UPDATE, DELETE and TRUNCATE from
// the owner and PUBLIC. Triggers on both data tables reject these operations
// even if a role later gains those privileges.
//
// # Order without gaps, and retries without duplicates
//
// The run numbers its entries itself, from 1, and checkpoints the numbered
// entries in its status before it appends them: the history then holds
// exactly the transitions the run committed, in order and without gaps. A
// reconcile that crashed after appending appends the same numbered entries
// again; the store keeps the first copy of each number.
package history
