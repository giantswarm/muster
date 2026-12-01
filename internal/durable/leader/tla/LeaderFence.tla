---------------------------- MODULE LeaderFence ----------------------------
(***************************************************************************)
(* The Lease election and the fence of muster's durable runs               *)
(* (internal/durable/leader). Time is whole ticks; the .cfg files use 5 s. *)
(*                                                                         *)
(* What the model keeps from the code:                                     *)
(*  - Each write of the Lease is a compare-and-swap on its version         *)
(*    (resourceVersion). A write can be slow or lost, and the API server   *)
(*    can apply it after the client stopped waiting for it.                *)
(*  - fencedLock takes the time BEFORE it sends a write. When the API      *)
(*    server accepts the write, the fence records that time (renewedAt).   *)
(*  - Fence.Check passes while the replica leads and                       *)
(*    now - renewedAt < Window (RenewDeadline, 10 s).                      *)
(*  - client-go: a follower claims the Lease only when the holder is empty *)
(*    or now >= observedTime + LeaseDuration (15 s). observedTime is when  *)
(*    the follower saw the record change, on its own clock.                *)
(*  - A replica stops leading at any moment (renew deadline, shutdown,     *)
(*    crash). It releases the Lease only after it stopped leading.         *)
(*  - An effectful call passes Fence.Check, then reaches its tool up to    *)
(*    MaxCallLatency ticks later (network, GC pause, slow tool), or        *)
(*    never.                                                               *)
(*                                                                         *)
(* Time is kept as ages, not as clock readings: "ticks since". Each age    *)
(* stops growing at the largest value any rule compares it with, so a      *)
(* state does not change when only the clock moves on, and the state space *)
(* is finite without a time bound. -1 means "never".                       *)
(***************************************************************************)
EXTENDS Integers, FiniteSets, TLC

CONSTANTS
    Replicas,        \* the muster replicas
    None,            \* "no holder" and "no request"
    LeaseDuration,   \* DefaultLeaseDuration
    Window,          \* DefaultRenewDeadline: the fence closes after it
    RetryPeriod,     \* DefaultRetryPeriod: one Lease write per period
    MaxNetDelay,     \* the longest a Lease write stays in flight
    MaxCallLatency,  \* the longest from Fence.Check to the call's effect
    Release,         \* TRUE: replicas release the Lease on shutdown
    MaxVersion,      \* bound of the search: Lease writes
    MaxTerm          \* bound of the search: leaderships

ASSUME Window > 0 /\ RetryPeriod > 0 /\ MaxNetDelay > 0 /\ MaxCallLatency > 0

VARIABLES
    lease,       \* the Lease: [holder, ver, trans]
    net,         \* Lease writes on their way to the API server, with their age
    replies,     \* answers of the API server on their way back
    pending,     \* the write each replica waits for, or None
    pendAge,     \* ticks since that write was sent (fencedLock's "sent")
    sendAge,     \* ticks since the replica last sent a claim
    leading,     \* fence.leading
    fenceAge,    \* ticks since fence.renewedAt; -1 when zeroed
    term,        \* fence.term: leaseTransitions of the last accepted write
    obsHolder,   \* holder of the record the replica last observed
    obsVer,      \* version of that record
    obsAge,      \* ticks since the replica saw that record change
    calls,       \* calls that passed the fence and have not reached their tool
    landedTerm,  \* the highest term of a call that reached its tool
    outOfOrder   \* TRUE once a call of an older term reached its tool late

vars == <<lease, net, replies, pending, pendAge, sendAge, leading, fenceAge,
          term, obsHolder, obsVer, obsAge, calls, landedTerm, outOfOrder>>

Min(a, b) == IF a < b THEN a ELSE b
Max(a, b) == IF a > b THEN a ELSE b

\* One tick older, stopping at cap; "never" stays "never".
Older(age, cap) == IF age < 0 THEN age ELSE Min(age + 1, cap)

\* Fence.Check passes.
Open(r) == leading[r] /\ fenceAge[r] >= 0 /\ fenceAge[r] < Window

\* A write as the client knows it, without its age.
Write(m) == [from |-> m.from, kind |-> m.kind, ver |-> m.ver]

\* A write has no request ID in the model, so a replica sends a new one only
\* when no write or answer of its own is still in flight: an old answer then
\* cannot pass for the answer to a new request, as HTTP guarantees in muster.
Quiet(r) ==
    /\ \A m \in net : m.from /= r
    /\ \A rp \in replies : rp.msg.from /= r

-----------------------------------------------------------------------------

Init ==
    /\ lease = [holder |-> None, ver |-> 0, trans |-> 0]
    /\ net = {}
    /\ replies = {}
    /\ pending = [r \in Replicas |-> None]
    /\ pendAge = [r \in Replicas |-> 0]
    /\ sendAge = [r \in Replicas |-> RetryPeriod]
    /\ leading = [r \in Replicas |-> FALSE]
    /\ fenceAge = [r \in Replicas |-> -1]
    /\ term = [r \in Replicas |-> 0]
    /\ obsHolder = [r \in Replicas |-> None]
    /\ obsVer = [r \in Replicas |-> 0]
    /\ obsAge = [r \in Replicas |-> LeaseDuration]
    /\ calls = {}
    /\ landedTerm = 0
    /\ outOfOrder = FALSE

\* One tick passes. A write or a call cannot stay in flight past its
\* bound: before that it must arrive or be lost.
Tick ==
    /\ \A m \in net : m.age + 1 <= MaxNetDelay
    /\ \A c \in calls : c.age + 1 <= MaxCallLatency
    /\ net' = {[m EXCEPT !.age = @ + 1] : m \in net}
    /\ calls' = {[c EXCEPT !.age = @ + 1] : c \in calls}
    /\ pendAge' = [r \in Replicas |->
                     IF pending[r] = None THEN 0 ELSE Older(pendAge[r], Window)]
    /\ sendAge' = [r \in Replicas |-> Older(sendAge[r], RetryPeriod)]
    /\ fenceAge' = [r \in Replicas |-> Older(fenceAge[r], Window)]
    /\ obsAge' = [r \in Replicas |-> Older(obsAge[r], LeaseDuration)]
    /\ UNCHANGED <<lease, replies, pending, leading, term, obsHolder, obsVer,
                   landedTerm, outOfOrder>>

\* The replica reads the Lease and sees that it changed.
Observe(r) ==
    /\ lease.ver /= obsVer[r]
    /\ obsHolder' = [obsHolder EXCEPT ![r] = lease.holder]
    /\ obsVer' = [obsVer EXCEPT ![r] = lease.ver]
    /\ obsAge' = [obsAge EXCEPT ![r] = 0]
    /\ UNCHANGED <<lease, net, replies, pending, pendAge, sendAge, leading,
                   fenceAge, term, calls, landedTerm, outOfOrder>>

\* tryAcquireOrRenew: write this replica's holdership, if the record it
\* observed lets it (its own, empty, or expired on its own clock).
SendClaim(r) ==
    /\ pending[r] = None
    /\ Quiet(r)
    /\ sendAge[r] >= RetryPeriod
    /\ \/ obsHolder[r] \in {r, None}
       \/ obsAge[r] >= LeaseDuration
    /\ LET m == [from |-> r, kind |-> "claim", ver |-> obsVer[r]]
       IN /\ net' = net \cup {m @@ [age |-> 0]}
          /\ pending' = [pending EXCEPT ![r] = m]
    /\ pendAge' = [pendAge EXCEPT ![r] = 0]
    /\ sendAge' = [sendAge EXCEPT ![r] = 0]
    /\ UNCHANGED <<lease, replies, leading, fenceAge, term, obsHolder,
                   obsVer, obsAge, calls, landedTerm, outOfOrder>>

\* ReleaseOnCancel: give the Lease up, only after the work stopped.
SendRelease(r) ==
    /\ Release
    /\ ~leading[r]
    /\ pending[r] = None
    /\ Quiet(r)
    /\ obsHolder[r] = r
    /\ LET m == [from |-> r, kind |-> "release", ver |-> obsVer[r]]
       IN /\ net' = net \cup {m @@ [age |-> 0]}
          /\ pending' = [pending EXCEPT ![r] = m]
    /\ pendAge' = [pendAge EXCEPT ![r] = 0]
    /\ UNCHANGED <<lease, replies, sendAge, leading, fenceAge, term,
                   obsHolder, obsVer, obsAge, calls, landedTerm, outOfOrder>>

\* The API server answers a write. A client that no longer waits for it
\* (it gave up or stopped leading) never reads the answer: none is kept.
Answer(m, ok, rec) ==
    IF Write(m) = pending[m.from]
    THEN replies \cup {[msg |-> Write(m), ok |-> ok, ver |-> rec.ver, trans |-> rec.trans]}
    ELSE replies

\* The API server applies a write: compare-and-swap on the version.
Apply(m) ==
    /\ m \in net
    /\ net' = net \ {m}
    /\ IF m.ver = lease.ver
       THEN LET new == [holder |-> IF m.kind = "claim" THEN m.from ELSE None,
                        ver    |-> lease.ver + 1,
                        trans  |-> IF m.kind = "claim" /\ lease.holder /= m.from
                                   THEN lease.trans + 1 ELSE lease.trans]
            IN /\ lease' = new
               /\ replies' = Answer(m, TRUE, new)
       ELSE /\ UNCHANGED lease
            /\ replies' = Answer(m, FALSE, lease)
    /\ UNCHANGED <<pending, pendAge, sendAge, leading, fenceAge, term,
                   obsHolder, obsVer, obsAge, calls, landedTerm, outOfOrder>>

\* The write is lost before the API server sees it.
LoseWrite(m) ==
    /\ m \in net
    /\ net' = net \ {m}
    /\ UNCHANGED <<lease, replies, pending, pendAge, sendAge, leading,
                   fenceAge, term, obsHolder, obsVer, obsAge, calls,
                   landedTerm, outOfOrder>>

\* The replica gets the answer to the write it waits for. An accepted claim
\* records the time it was sent (fencedLock.accepted, the newer of the two)
\* and makes it lead.
Receive(r) ==
    \E rp \in replies :
        /\ rp.msg = pending[r]
        /\ replies' = replies \ {rp}
        /\ pending' = [pending EXCEPT ![r] = None]
        /\ pendAge' = [pendAge EXCEPT ![r] = 0]
        /\ IF rp.ok
           THEN /\ obsHolder' = [obsHolder EXCEPT ![r] =
                                   IF rp.msg.kind = "claim" THEN r ELSE None]
                /\ obsVer' = [obsVer EXCEPT ![r] = rp.ver]
                /\ obsAge' = [obsAge EXCEPT ![r] = 0]
                /\ IF rp.msg.kind = "claim"
                   THEN /\ fenceAge' = [fenceAge EXCEPT ![r] =
                                          IF @ < 0 THEN pendAge[r] ELSE Min(@, pendAge[r])]
                        /\ term' = [term EXCEPT ![r] = rp.trans]
                        /\ leading' = [leading EXCEPT ![r] = TRUE]
                   ELSE UNCHANGED <<fenceAge, term, leading>>
           ELSE UNCHANGED <<obsHolder, obsVer, obsAge, fenceAge, term, leading>>
        /\ UNCHANGED <<lease, net, sendAge, calls, landedTerm, outOfOrder>>

\* The answer to the write is lost: the client times out. The write itself
\* was applied or lost already. Whatever the API server did, the client
\* does not learn it.
GiveUp(r) ==
    /\ pending[r] /= None
    /\ \A m \in net : Write(m) /= pending[r]
    /\ pending' = [pending EXCEPT ![r] = None]
    /\ pendAge' = [pendAge EXCEPT ![r] = 0]
    /\ replies' = {rp \in replies : rp.msg /= pending[r]}
    /\ UNCHANGED <<lease, net, sendAge, leading, fenceAge, term, obsHolder,
                   obsVer, obsAge, calls, landedTerm, outOfOrder>>

\* The replica stops leading: renew deadline passed, shutdown or crash.
\* setLeading(false) zeroes renewedAt. The client stops waiting for its
\* write; the API server may still apply it.
StepDown(r) ==
    /\ leading[r]
    /\ leading' = [leading EXCEPT ![r] = FALSE]
    /\ fenceAge' = [fenceAge EXCEPT ![r] = -1]
    /\ pending' = [pending EXCEPT ![r] = None]
    /\ pendAge' = [pendAge EXCEPT ![r] = 0]
    /\ replies' = {rp \in replies : rp.msg.from /= r}
    /\ UNCHANGED <<lease, net, sendAge, term, obsHolder, obsVer, obsAge,
                   calls, landedTerm, outOfOrder>>

\* An effectful call passes Fence.Check. One call per replica is in flight
\* at a time: enough to see two leaderships' calls cross.
StartCall(r) ==
    /\ Open(r)
    /\ \A c \in calls : c.from /= r
    /\ calls' = calls \cup {[from |-> r, term |-> term[r], age |-> 0]}
    /\ UNCHANGED <<lease, net, replies, pending, pendAge, sendAge, leading,
                   fenceAge, term, obsHolder, obsVer, obsAge, landedTerm, outOfOrder>>

\* The call reaches its tool.
LandCall(c) ==
    /\ c \in calls
    /\ calls' = calls \ {c}
    /\ outOfOrder' = (outOfOrder \/ c.term < landedTerm)
    /\ landedTerm' = Max(landedTerm, c.term)
    /\ UNCHANGED <<lease, net, replies, pending, pendAge, sendAge, leading,
                   fenceAge, term, obsHolder, obsVer, obsAge>>

\* The call fails before it reaches its tool.
LoseCall(c) ==
    /\ c \in calls
    /\ calls' = calls \ {c}
    /\ UNCHANGED <<lease, net, replies, pending, pendAge, sendAge, leading,
                   fenceAge, term, obsHolder, obsVer, obsAge, landedTerm, outOfOrder>>

Next ==
    \/ Tick
    \/ \E r \in Replicas :
          Observe(r) \/ SendClaim(r) \/ SendRelease(r) \/ Receive(r)
          \/ GiveUp(r) \/ StepDown(r) \/ StartCall(r)
    \/ \E m \in net : Apply(m) \/ LoseWrite(m)
    \/ \E c \in calls : LandCall(c) \/ LoseCall(c)

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Properties *)

TypeOK ==
    /\ lease.holder \in Replicas \cup {None}
    /\ \A r \in Replicas :
          /\ leading[r] \in BOOLEAN
          /\ fenceAge[r] \in -1..Window
          /\ obsAge[r] \in 0..LeaseDuration

\* The promise of the fence: at most one replica passes Fence.Check at a time.
FenceExclusive ==
    \A r1, r2 \in Replicas : r1 /= r2 => ~(Open(r1) /\ Open(r2))

\* Stronger: while a replica's fence is open, no other replica holds the
\* Lease, not even one whose accepted claim is still on its way back.
FenceImpliesHolder ==
    \A r \in Replicas : Open(r) => lease.holder = r

\* No call of an older leadership reaches its tool after a call of a newer
\* one. This holds only when no replica releases the Lease and
\* MaxCallLatency is at most the gap between the fence closing and the
\* earliest takeover (LeaseDuration - Window). Muster does not rely on it:
\* a repeated call carries the same idempotency key.
CallsInTermOrder == ~outOfOrder

\* Bound of the search: the Lease's version and leaderships. Ages need none.
StateBound == lease.ver <= MaxVersion /\ lease.trans <= MaxTerm

\* The replicas are interchangeable: search one of each mirrored pair of states.
Perms == Permutations(Replicas)
=============================================================================
