// Package call makes a durable run's effectful tool calls: each with an
// idempotency key that a retry repeats, and each only while this replica can
// prove it leads.
//
// # Keys
//
// A call's key names the call, not the request: by default the run's UID,
// the state, the attempt of that state and the step, for example
// "3f6c…/STARTING/1/start". Every request for that call carries the same key
// in its _meta as io.giantswarm.muster/idempotencyKey: the retries after a
// transient failure, and the repeat after a crash between the call and the
// checkpoint that records its answer. A tool that honours the key does the
// effect once. Entering the state again starts a new attempt, so a run that
// loops back makes a new call with a new key.
//
// Delivery is at least once. muster records each answer in the run's status
// before it makes the next call, so a call whose answer was recorded is never
// made again; only the call in flight when muster stopped can be repeated,
// and it is repeated with its key.
//
// # Outcomes
//
// An answer is ok, a refusal (the tool answered with isError, an organization
// principal call refusal, a tool on a server the caller may not see, or a
// permanent ActAs refusal), transient (the tool
// could not be reached or answered with HTTP 429 or a 5xx, the call timed out,
// or Dex did not answer) or a bug (a JSON-RPC error: a request the tool can't
// parse or a tool or argument that doesn't exist). Only transient failures are
// retried, a few times with a short pause on the process's own clock, so a
// frozen test clock doesn't stall them; the run controller retries again later.
//
// # Fencing
//
// Before each request the caller checks the leader's fence and makes no
// request once it is closed: a replica cut off from the API server stops
// calling tools before another replica can have taken over.
package call
