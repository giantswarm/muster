// Package clock is the source of the current time for muster's timers that
// measure elapsed time: the reconnect backoff of a remote MCPServer, the
// orchestrator's retry and health-probe ticks, the aggregator's capability
// poll, the age of its core catalogue and the reconciler's requeues and
// resync.
//
// # The clock controllers take
//
// Clock is k8s.io/utils/clock's WithTickerAndDelayedExecution: Now, Since,
// After, NewTimer, Sleep, Tick, NewTicker and AfterFunc. It plugs into
// client-go's delaying and rate-limiting work queues (their Clock option),
// and through them into controller-runtime's RequeueAfter, which such a queue
// schedules. The controllers of durable runs (giantswarm/muster#1934) take a
// Clock in their constructors and build their queue with it: production
// passes Process(), unit tests k8s.io/utils/clock/testing's FakeClock.
//
// Process returns the process clock. In production it is the system time
// (k8s.io/utils/clock.RealClock) and nothing can move it. The package-level
// functions (Now, Since, Until, NewTicker) are the process clock's, for code
// that is not handed a Clock.
//
// # The controllable clock
//
// When MUSTER_TEST_CLOCK names a Unix socket -- the integration test harness
// sets it for every instance it runs -- the process clock is controllable and
// the process serves a control endpoint on that socket (StartControl).
// A plain scenario advance makes one jump. Each due timer fires once at the
// landing instant, even when the jump spans many ticks of the harness's retry,
// health and resync timers. To fire each interval's timers at its own instant,
// pass step to test_advance_clock. The runner waits for idle after each step
// so callbacks can re-arm. It refuses calls requiring more than 5000 landings
// before advancing any clock.
// The offset is process-wide and only ever grows, as wall time does.
//
// Two more variables shape that clock, and act only together with
// MUSTER_TEST_CLOCK, so production can never move its clock:
//
//   - MUSTER_TEST_CLOCK_START (RFC 3339) freezes the clock: Now is that
//     instant plus the offset and does not follow the system time, and
//     timers, tickers and AfterFuncs fire only through an advance. Every
//     time muster stores is then an exact instant a scenario can assert on.
//   - MUSTER_TEST_CLOCK_OFFSET (a Go duration) starts the process already
//     advanced by it: a process the harness restarts resumes the scenario's
//     time from its first instant instead of running on the system time
//     until it is advanced again.
//
// # Quiescence
//
// Track marks work in flight -- a reconcile queued or running, a capability
// poll, an orchestrator tick -- and RegisterBusyProbe adds a probe for work no
// code runs for yet, such as a work queue's items not yet handed to a worker.
// The control endpoint's idle verb answers idle only when no probe answers
// busy, no tracked work is in flight, no AfterFunc callback is running and no
// timer or ticker is due and not yet fired or has fired a value its receiver
// has not taken yet. The harness's test_wait_idle waits for it, so a scenario
// can assert that nothing more happens. In production Track and
// RegisterBusyProbe cost an atomic load and a compare, and no probe is ever
// called.
//
// What muster has not received yet is no work: a watch event on its way from
// the API server, a request in transit. A scenario waits for its effect
// before it waits for idle.
//
// # Wall time on purpose
//
// Leader election must stay on the system time, not on this clock: a large
// advance would expire every Lease at once and hand it to a follower. A
// scenario that needs a leader change soon shortens the lease durations
// through the environment instead. The timeouts of single requests and the
// filesystem detector's debounce stay on the system time too: they bound how
// long something takes rather than when it is due.
package clock
