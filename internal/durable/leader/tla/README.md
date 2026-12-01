# LeaderFence: a TLA+ model of muster's Lease election and fence

`LeaderFence.tla` models this package (`fence.go`, `elector.go`, `term.go`) and the
[Leadership](../../../../docs/explanation/components/durable-runs.md#leadership) section of the
durable runs explanation: two replicas, the `muster` Lease written with compare-and-swap,
slow and lost writes, the fence, and effectful calls that reach their tool late.

## Run

The checker is [everystate](https://github.com/mattzcarey/everystate), a TLC-compatible model
checker. TLC itself reads the same `.tla` and `.cfg` files.

```sh
npm install --prefix "$TMPDIR/everystate" everystate
./run.sh "$TMPDIR/everystate/node_modules/everystate/native/darwin-arm64/everystate"
```

Give the native binary, not `node_modules/.bin/everystate`: that wrapper starts Node, which
starts the binary, and the watchdog would watch only the wrapper. `run.sh` refuses it.

`run.sh` runs each configuration alone with 2 workers (`WORKERS`), stops a check above
3000 MB (`MAX_RSS_MB`) or 600 s (`MAX_SECONDS`), and compares each verdict with the expected
one. `ONLY=<config>` runs one configuration.

## Results (everystate 0.4.1, Apple silicon, 2 workers)

| Configuration | Expected | Result | Distinct states | Time |
|---|---|---|---:|---:|
| `LeaderFence` | pass | pass | 11,339,631 | 57 s |
| `LeaderFenceCrashOrder` | pass | pass | 2,624,893 | 12 s |
| `LeaderFenceSlowCall` | fail `CallsInTermOrder` | fails, 15 steps | 52,481 | 1 s |
| `LeaderFenceReleaseOrder` | fail `CallsInTermOrder` | fails, 15 steps | 88,067 | 1 s |
| `LeaderFenceWideWindow` | fail `FenceImpliesHolder` | fails, 10 steps | 6,199 | 1 s |

What they show:

1. **The fence works.** With muster's timing, at most one replica passes `Fence.Check` at a
   time (`FenceExclusive`), and only while the Lease names it (`FenceImpliesHolder`). This
   holds with lost writes, writes applied after the client gave up, step-downs and releases.
2. **The margin is the only thing between the timings.** A fence open longer than the
   Lease duration (`WideWindow`) lets a follower take the Lease while the old leader still
   passes the fence. `New` refuses `RenewDeadline + RetryPeriod >= LeaseDuration`, which
   prevents it.
3. **After a crash, calls keep their order only when they are fast.** A call that lands
   within the 5 s gap after its check lands before any call of the next leader
   (`CrashOrder`). A call that takes 10 s (GC pause, slow tool) can land after a call of the
   next leader (`SlowCall`).
4. **A graceful handover has no gap.** The leader releases the Lease and a follower takes it
   at once. A call that the old leader cancelled can still reach its tool after a call of
   the new leader (`ReleaseOrder`).

Points 3 and 4 are not muster bugs: `durable-runs.md` says delivery is at least once and a
repeated call carries the same idempotency key. They show that the order of effects across a
handover depends on the tools honouring the key, not on the fence timing. Point 4 also
qualifies "never while the old leader is still at work" in the Leadership section: the old
leader has stopped making calls, but a request it sent before it stopped can still be on its
way.

## Modelling choices

- **Time is ages, not clock readings.** Each value is "seconds since" and stops at the
  largest value a rule compares it with, so the state space is finite without a time bound.
- **One tick is 5 s.** `LeaseDuration = 3` (15 s), `Window = 2` (10 s), gap 1 tick (5 s).
  The rules depend only on the ratios. Retries come every 5 s instead of 2 s, and network
  delays are up to 5 s: coarser, thus more adversarial.
- **Bounds:** 2 replicas (with `SYMMETRY`), at most 4 Lease writes and 3 leaderships, one call
  in flight per replica, one write in flight per replica.
- **`Quiet(r)`:** a write has no request ID in the model, so a replica sends a new write only
  when no write or answer of its own is in flight. Without it, an old answer could pass for
  the answer to a new request, which HTTP prevents in muster.

## What it does not check

- The Go code. The spec is the design; `everystate conform` with an export of
  `procedure_run_history` is the way to check the code against it.
- Clock rate drift between replicas, and runs, history and keyed calls themselves.
