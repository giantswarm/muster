# Beekeeper placement cases

The pending `beekeeper-*` scenarios in `internal/testing/scenarios/` exercise placement through muster. These cases show the inputs, offers and holds that the scenarios rely on. Beekeeper’s [placement reference](https://github.com/giantswarm/beekeeper/blob/main/docs/placement.md) defines the gates, their order and the reasons they return. Its [placement tests](https://github.com/giantswarm/beekeeper/blob/main/internal/placement/placement_test.go) exercise the function directly, including the capacity probe.

## How to read the tables

- Times are on 2026-11-23, and `now` is 09:00 unless a row says otherwise. Even pace is 50% of the week at 09:00.
- A task is written `class kind priority, queued at`, with only the fields the case needs. Its fields are `Team: [Bumblebee]` unless the row says otherwise.
- A runner is written `name slots used/total, focus, purposes, capabilities`. Unless a row says otherwise, it is connected, its host may work, its focus is `team:Bumblebee`, it takes `implement`, it has the `claude` harness on subscription `claude-1`, its pressure is within bounds, and `claude-1` read 30% at 08:55.
- One call places every queued task in order. Each offer takes its slot and its reservation before the next task is placed.
- A runner is checked gate by gate: `offline`, `host`, `purpose`, `focus`, `capability`, `harness`, `declined`, `slot`, `pressure`, `pace`. A task that no runner takes gets the reason of the runners that failed the latest gate.
- The heartbeat lease and the offer-answer timeout are each 30 seconds. Affinity lasts 5 minutes and a decline backs off for 10 minutes.
- An executor failure within the first 30 seconds counts as a placement failure. The coordinator requeues the task after the first two placement failures and fails it on the third.
- The default pressure bounds are 0.90 load per CPU, 2 GiB free memory, 10 GiB free disk and 500 GitHub requests left. A reading goes stale after 30 minutes. The short window stops at 90%, incident, repair and continuing tasks have 10 points of weekly headroom, and each offer reserves 1% of the week and 5% of the short window.
- Rows marked *coordinator* are decided around `place`, by the leader that calls it; they belong in the coordinator's tests.

## Order

| # | Tasks and runners | Offered | Held, with reason |
|---|---|---|---|
| O1 | now 09:03; i incident p9 09:03; r repair p5 09:02; c continuing p3 09:01; s starting p1 08:59; laptop-a 0/1 | i to laptop-a | r, c, s: `no runner with focus team:Bumblebee has a free slot: laptop-a 1/1` |
| O2 | a starting p3 08:58; b starting p1 08:59; laptop-a 0/1 | b | a: as in O1 |
| O3 | a starting p1 08:59; b starting p1 08:58; laptop-a 0/1 | b, the older | a: as in O1 |
| O4 | a starting, no priority, 08:50; b starting p9 08:59; laptop-a 0/1 | b: an unset priority goes last | a: as in O1 |
| O5 | a, b, c starting p1, p2, p3; laptop-a 0/2 | a, b | c: `no runner with focus team:Bumblebee has a free slot: laptop-a 2/2` |
| O6 | d starting p0, requires docker; s starting p1; laptop-a 0/1 without docker | s: a task nobody fits never holds back the next | d: `no runner with focus team:Bumblebee has docker` |

## Matching

| # | Tasks and runners | Offered | Held, with reason |
|---|---|---|---|
| M1 | starting implement; no runner in the task's organization, one in another | | `no runner is registered` |
| M2 | laptop-a not connected | | `runner laptop-a is not connected`; with two, `no runner is connected` |
| M3 | laptop-a's host may no longer use the organization's namespace | | `no runner's host may take work: laptop-a: <the access check's reason>` |
| M4 | laptop-a takes `review` only; starting implement | | `no runner takes starting implement tasks` |
| M5 | task fields `Team: [Atlas]` | | `no runner's focus matches Team:Atlas` |
| M6 | focus `team:Atlas,Bumblebee -customer:Acme`; fields `Team: [bumblebee]`, no customer | laptop-a: values and field names ignore case | |
| M7 | requires docker and agentlab; laptop-a has docker | | `no runner with focus team:Bumblebee has docker and agentlab` |
| M8 | requires harness codex; laptop-a has claude only | | `no runner with focus team:Bumblebee has harness codex` |
| M9 | laptop-a declined the task at 08:55 with `disk filling up`; now 09:00 | | `every matching runner declined: laptop-a: disk filling up` |
| M10 | requires docker; laptop-a 2/2 with docker | | `no free slot with docker: laptop-a 2/2` |
| M11 | laptop-a 2/2, laptop-b 1/1 | | `no runner with focus team:Bumblebee has a free slot: laptop-a 2/2, laptop-b 1/1` |
| M12 | laptop-a fails focus, laptop-b 1/1 | | `no runner with focus team:Bumblebee has a free slot: laptop-b 1/1`: laptop-b came closer |

## Pressure

| # | laptop-a's pressure | Offered | Held, with reason |
|---|---|---|---|
| P1 | never reported | | `no matching runner is within its pressure bounds: laptop-a: has not reported its pressure` |
| P2 | busy, set by its host | | `no matching runner is within its pressure bounds: laptop-a: busy, set by its host` |
| P3 | load 0.95 per CPU | | `…: laptop-a: load 0.95 per CPU above 0.90` |
| P4 | free memory 512 MiB | | `…: laptop-a: free memory 512 MiB below 2 GiB` |
| P5 | free disk 2.5 GiB | | `…: laptop-a: free disk 2.5 GiB below 10 GiB` |
| P6 | the host's GitHub budget 120 | | `…: laptop-a: host's GitHub budget 120 below 500` |
| P7 | busy and free disk 2 GiB | | `…: laptop-a: busy, set by its host`: the first signal out of bounds, in the order busy, load, memory, disk, GitHub budget |

## Subscription pace

| # | Readings and task | Offered | Held, with reason |
|---|---|---|---|
| S1 | claude-1 50%; starting | laptop-a on claude-1, reserving 1% and 5% | |
| S2 | claude-1 50.1%; starting | | `subscription claude-1 ahead of pace: 50.1% of the week used at 50% elapsed` |
| S3 | claude-1 60%; continuing, repair or incident | laptop-a: within the headroom | |
| S4 | claude-1 61%; continuing | | `subscription claude-1 ahead of pace by more than its headroom of 10%: 61% of the week used at 50% elapsed` |
| S5 | claude-1 short window 90%; any class, incident included | | `subscription claude-1: short window at 90%, stop at 90%` |
| S6 | claude-1 short window 87%, and 5% reserved since | | `subscription claude-1: short window at 92% (87% read, 5% reserved), stop at 90%` |
| S7 | claude-1 read at 08:29 | | `subscription claude-1: reading is 31m0s old, older than 30m0s` |
| S8 | laptop-a has claude on claude-1 40% and codex on codex-1 20% | codex-1, furthest behind its pace | |
| S9 | as S8, the task prefers provider claude | claude-1 | |
| S10 | claude-1 62% and an unpaced API-key subscription | the unpaced one, reserving nothing | |

## Affinity

A continuing task prefers the runner of its subject's last session, and any task its `prefer.runner`.

| # | Tasks and runners | Offered | Held, with reason |
|---|---|---|---|
| A1 | continuing for acme/app#1, whose last session ran on laptop-b; laptop-a further behind its pace | laptop-b | |
| A2 | as A1, laptop-b 1/1, task queued at 09:00 | | `waiting up to 5m0s for runner laptop-b, the runner of the subject's last session: no free slot (1/1)` |
| A3 | as A2, now 09:05 | laptop-a | |
| A4 | as A1, laptop-b's focus no longer matches | laptop-a, at once: a runner that can't take the task gets no wait | |
| A5 | as A1, laptop-b declined this task at 08:58 | laptop-a, at once: a decline is not waited out | |
| A6 | *coordinator*: laptop-b doesn't answer its offer | after 30 seconds the offer counts as a decline, `no answer within 30s`, then A5 | |
| A7 | as A1, laptop-b disconnected when the task queues at 09:00 | | `waiting up to 5m0s for runner laptop-b, the runner of the subject's last session: not connected` |

## Reservations

| # | Readings, reservations and tasks | Offered | Held, with reason |
|---|---|---|---|
| R1 | laptop-a and laptop-b on one subscription, claude-1 at 50%; s1 and s2 starting | s1 to laptop-a, reserving 1% at 09:00 | s2: `no new headroom on claude-1: 50% of the week used and 1% reserved at 50% elapsed` |
| R2 | as R1 after s1's offer, a reading observed at 08:58 arrives at 09:01 | | s2: as in R1: an older reading never drops a newer reservation |
| R3 | as R1 after s1's offer, a reading of 51% observed at 09:01 | | s2: `subscription claude-1 ahead of pace: 51% of the week used at 50% elapsed`: the reading includes s1's use |
| R4 | *coordinator*: the leader changes after R1 | the new leader loads s1's reservation from its status: as in R1 | |
| R5 | *coordinator*: `offer_task` again with s1's key | s1's handle, no new task, no new reservation | |

## Deadlines

| # | Task | Offered | Ends |
|---|---|---|---|
| D1 | starting, deadline 08:59, still queued at 09:00 | | Failed: `not started by its deadline 2026-11-23T08:59:00Z` |

## Capacity

| # | State | Answer |
|---|---|---|
| K1 | laptop-a 0/1; `{kind: implement, fields: {Team: [Bumblebee]}}` | `{available: true, runner: laptop-a, harness: claude, subscription: claude-1, provider: claude}` |
| K2 | laptop-a 0/1, one starting task queued at 08:59 | `{available: false, gate: slot, reason: "no runner with focus team:Bumblebee has a free slot: laptop-a 1/1"}`: the probe queues behind it |
| K3 | as K1, asked twice | the same answer; no task, no offer, no reservation |

## Callers

These are decided before `place` runs, by Beekeeper's caller check and the leader's host check.

| # | Caller and call | Result |
|---|---|---|
| C1 | bumblebee's principal: `offer_task`, `cancel_task`, `capacity`, `task` | accepted, for organization bumblebee |
| C2 | alice, a member, with her own token: any of C1's tools | refused, logged `[AUDIT]` and counted; no task, no offer |
| C3 | other's principal: `cancel_task` for bumblebee's task, or `offer_task` naming bumblebee's runner and organization | the cancel is refused; the offer is other's task, and bumblebee's runners are never considered |
| C4 | a missing, wrong or revoked runner key | HTTP 403 at the runner API |
| C5 | before an offer, the host's token has expired or the access check refuses | no offer; `status.hostAccess` records why, and M3's reason holds the task |
