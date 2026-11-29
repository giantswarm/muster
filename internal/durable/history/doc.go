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
// The Postgres store creates its table so that the role muster connects with
// may insert and select rows, never update, delete or truncate them: the
// schema revokes those privileges from every role, the table's owner
// included, and a trigger refuses the statements should a grant ever come
// back. A process that writes the record cannot rewrite it through the
// statements it is allowed to run. A database administrator who wants the
// stronger guarantee that muster cannot even re-grant itself those privileges
// creates the schema as another role and grants muster INSERT and SELECT only;
// see docs/explanation/components/durable-runs.md.
//
// # Order without gaps, and retries without duplicates
//
// The run numbers its entries itself, from 1, and checkpoints the numbered
// entries in its status before it appends them: the history then holds
// exactly the transitions the run committed, in order and without gaps. A
// reconcile that crashed after appending appends the same numbered entries
// again; the store keeps the first copy of each number.
package history
