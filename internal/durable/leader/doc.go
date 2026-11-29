// Package leader elects the one muster replica that drives durable runs, and
// fences it: a replica that can no longer prove it holds the Lease stops
// making calls before another replica can have taken over.
//
// # Election
//
// The replicas campaign for a coordination.k8s.io Lease with client-go's
// leader election. The leader renews the Lease every RetryPeriod; a follower
// takes it over once it has seen no renewal for LeaseDuration. A replica that
// loses the Lease stops what it led, waits for it to return and campaigns
// again as a follower; muster keeps serving its other traffic meanwhile. A
// replica that shuts down stops what it led first and only then releases the
// Lease, so a follower takes over at once and never while the old leader is
// still at work.
//
// # Fencing
//
// Leader election alone leaves a gap: a leader cut off from the API server
// still believes it leads until its renewals have failed for RenewDeadline,
// and the call it starts in that time may reach a tool after a follower took
// over. So the elector records when it sent the last renewal that the API
// server accepted, and Check refuses once that is RenewDeadline ago. A
// follower cannot take over before LeaseDuration has passed since it saw that
// renewal, which is later still, so between the moment the fence closes and
// the earliest takeover lies at least LeaseDuration - RenewDeadline. Every
// effectful call is checked against the fence just before it is made; a call
// already in flight when the fence closes is the case the keyed-call ledger
// covers, since its retry by the new leader carries the same key.
//
// The fence measures time on the same clock as the election, the process's
// monotonic clock, because the takeover it guards against is measured on the
// followers' clocks, not on the clock a test advances.
package leader
