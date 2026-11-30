// Package engine decides what a durable run does next, as pure functions of
// the run's status, its pinned revision and the time.
//
// The run controller reads a ProcedureRun, asks Next for the one external
// thing the run needs (a call, an observation, or nothing), makes it, and
// folds the answer back with ApplyCall or ApplyObservation. Each returns the
// run's next status, with the history rows it commits appended to the
// status's pending history and numbered after the last one. The controller
// writes that status, and only then appends the rows: the history holds
// exactly the transitions a run committed.
//
// Nothing here calls a tool, reads a clock or touches the API server, so a
// restart, a new leader or an upgraded build that reads the same status
// decides the same thing.
//
// # Semantics
//
// Entering a state runs its steps in order. A call step is made once per
// attempt of the state; its answer is kept by step id and is what later
// expressions read. A waitUntil step begins a wait whose deadline is fixed
// when it begins; each observation that changes is recorded, and once the
// condition holds the run goes on. An observation made at or after the
// deadline that still doesn't satisfy the condition acts on atDeadline. Once
// a state's steps are done, the first transition whose condition holds
// fires: to another state, or the end of the run with an outcome.
package engine
