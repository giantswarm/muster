// Package runs is the durable-run controller: on the replica that leads, it
// reconciles Procedure, ProcedureRun, Trigger and Queue objects in muster's
// own namespace and in every namespace with a configured organization
// principal, driving each run through its pinned revision, one external step
// at a time. Its cache watches no other namespace; a run of another
// namespace that still reaches it is marked Blocked (NoOrganizationPrincipal)
// only while nothing has started it, and otherwise left alone: it may be
// another muster's.
//
// # Level-triggered
//
// Every reconcile reads the object again and derives what to do from its
// status alone, with engine.Next: a call, an observation, a settle between
// steps, or nothing. What the process keeps in memory (the history rows it
// has confirmed written, the active source subscriptions and wake timers)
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
// write is made only when the checkpoint changes. Shared observations publish
// their own freshness and reader count.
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
// every call to a tool that is not read-only. A shared observation polls while its
// active readers need it. Readers in the same namespace with the same authority
// and evaluated source arguments consume a single answer. Its kind, bounded
// _meta.nextPollMs hint and earliest waiter deadline determine the next poll. Polls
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
