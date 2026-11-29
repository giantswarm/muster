// Package runs is the durable-run controller: on the replica that leads, it
// reconciles Procedure and ProcedureRun objects in muster's own namespace and
// drives each run through its pinned revision, one external step at a time.
//
// # Level-triggered
//
// Every reconcile reads the object again and derives what to do from its
// status alone, with engine.Next: a call, an observation, a settle between
// steps, or nothing. What the process keeps in memory (the history rows it
// has confirmed written, the poll schedule of a wait, one wake timer per run)
// only saves work; a restart or a new leader that has none of it decides the
// same thing from the same status.
//
// # Checkpoints and the history outbox
//
// A step's outcome is folded into the status by the engine and written with
// the object's resourceVersion, so a concurrent writer conflicts instead of
// being overwritten. The history rows the step committed travel in the same
// write (status.pendingHistory) and are appended to the history right after
// it. A run never moves past a row that is not written: a failed append is
// retried, with backoff on the process's own clock, before anything else. A
// write that changes nothing is not made, so a wait whose observation stays
// the same leaves the object, and its resourceVersion, untouched.
//
// After a checkpoint the reconcile goes on from the object the write returned
// rather than reading it again, so a cached read that lags behind the
// controller's own write can't make a recorded call again. A read whose
// history is older than the last write this process made is skipped for the
// same reason.
//
// # Calls and observations
//
// A call step resolves its <MCPServer>.<tool> through Tools and goes through
// call.Caller: keyed, fenced, transient failures retried. A dry run holds
// every call to a tool that is not read-only. An observation is a read and
// carries no key; it is polled when its wait begins (or when this process
// first sees the wait) and then as often as the answer's _meta.nextPollMs
// asks, one minute without it, and once more at the wait's deadline. Polls
// and deadlines run on the injected clock; retries after errors run on the
// process's own clock, so a frozen test clock doesn't stall them.
//
// # Procedures
//
// A Procedure's generation is compiled and checked against the open runs it
// would migrate; an accepted one is stored as a revision (before the status
// that names it) and becomes status.currentRevision, the revision new runs
// start on. A refused one leaves currentRevision as it was and says why in a
// condition.
//
// # Watching
//
// Run is the lead function of the leader elector. It adds event handlers to
// a cache the caller owns and has started (or starts), reconciles with a few
// workers until its context ends, and then removes its handlers, stops its
// timers and forgets what it kept in memory: a later term starts as a
// restarted process would.
package runs
