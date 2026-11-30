# Admission cases

Admission decides which runs waiting at a procedure's `admit` step take a lease in their Queue now, and why each of the others waits. It is a pure function, `admit(queued runs, leases, limits, gate readings, now) → admissions and holds`; the cases below become its table-driven tests in the queue slice ([giantswarm/muster#1939](https://github.com/giantswarm/muster/issues/1939)).

## How to read the tables

- A run is written `name class owner/epic/repos/footprint/priority, queued at`, with only the fields the case needs. Times are on 2026-11-23; `now` is 09:10 unless a row says otherwise.
- Leases are the runs that hold one, with their fields. A reservation (last table) is part of the lease ledger and an input in the same way.
- One call is one batch. Candidates are taken in order, and each admission counts for the candidates after it in the same batch.
- Each candidate is checked in this order: limits in spec order (skipped for a bypass class), then the gates whose `appliesTo` is unset or includes its class, in spec order. The first check that fails is the hold's only reason.
- Hold reasons:
  - a limit: `limit <name> <key>=<value> <count>/<max>`, where `<key>` is the last segment of the key expression and `<count>` is counted over the leases, without the candidate;
  - a closed gate: `gate <name>: <the gate's reason expression>`;
  - a stale gate: `gate <name>: last reading at <time> is older than <maxAge>`;
  - a gate with no reading for the candidate's arguments: `gate <name>: no reading yet`.
- A hold's `since` is when the run began to be held by that limit or gate. It stays when only the numbers or the text change.

A Queue keeps the last successful gate reading and polls its source while any waiting run of an applicable class uses the same arguments, even if a limit holds that run. A failed poll preserves the reading and its original time. When the last matching waiter leaves, polling stops and the Queue drops the reading.

## Order

Queue: `runs per team`, key team, max 1, no bypass; order class (`incident` 0, `repair` 1, `starting` 2), then priority (lower first), then age. One lease of team bumblebee is freed before each row.

| # | Queued | Admitted | Held, with reason |
|---|---|---|---|
| O1 | s starting p1 09:01; r repair p9 09:02; i incident p9 09:03 | i | r, s: `limit runs per team team=bumblebee 1/1` |
| O2 | a starting p3 09:01; b starting p1 09:02 | b | a: `limit runs per team team=bumblebee 1/1` |
| O3 | b starting p1 09:02; c starting p1 09:01 | c (older) | b: as above |
| O4 | x starting p1 09:01; y starting p1 09:01 | x (equal age: name ascending) | y: as above |
| O5 | a's priority read 3 at 09:01, read 0 at 09:05; b starting p1 09:02 | a (fields as last evaluated) | b: as above |
| O6 | max 2, no lease: a, b, c starting p1, p2, p3 | a, b | c: `limit runs per team team=bumblebee 2/2` |
| O7 | order adds "epic active first" before priority; max 2; e1a epic E1 p1, x p2, e1b epic E1 p3; no lease of E1 | e1a, then e1b: e1a's admission made E1 active and moved e1b ahead of x in the same batch | x: `limit runs per team team=bumblebee 2/2` |

## Limits

| # | Limits and leases | Candidate | Admitted | Held, with reason |
|---|---|---|---|---|
| L1 | items per person max 2; dave ×2 | dave | | `limit items per person owner=dave 2/2` |
| L2 | items and epics per team max null (off); bumblebee ×9 | team Bumblebee | yes | |
| L3 | items and epics per team max 0; no lease | team Bumblebee | | `limit items and epics per team team=Bumblebee 0/0` |
| L4 | items per person max 1, then open Changes per repo max 1; dave on alpha ×1 | dave on alpha | | `limit items per person owner=dave 1/1` (the first limit in spec order) |
| L5 | items per person max 1; dave ×2, one of them a repair | dave starting | | `limit items per person owner=dave 2/1` |

## Distinct

Limit `epics per person`: key owner, distinct epic, max 1.

| # | Leases | Candidate | Admitted | Held, with reason |
|---|---|---|---|---|
| D1 | dave E1 | dave E1 (a sibling) | yes, no new slot | |
| D2 | dave E1 | dave E2 | | `limit epics per person owner=dave 1/1` |
| D3 | dave E1 ×3 | dave E2 | | `limit epics per person owner=dave 1/1` (distinct values, not 3/1) |
| D4 | dave E1 | dave, epic `''` | yes: an empty value is not counted | |

## List keys

Limit `open Changes per repo`: key the list of target repos, max 2. Repos are giantswarm/alpha and giantswarm/beta.

| # | Leases | Candidate | Admitted | Held, with reason |
|---|---|---|---|---|
| K1 | [alpha], [alpha] | [beta, alpha] | | `limit open Changes per repo repos=giantswarm/alpha 2/2` |
| K2 | [alpha] | [alpha, alpha] | yes: a repeated element counts once (alpha is then 2/2) | |
| K3 | [alpha, alpha], [alpha] | [alpha] | | `limit open Changes per repo repos=giantswarm/alpha 2/2` (a lease's repeated element counts once too) |
| K4 | [alpha], [alpha], [beta], [beta] | [beta, alpha] | | `limit open Changes per repo repos=giantswarm/beta 2/2` (the first full element in the candidate's list) |
| K5 | [alpha] ×2 | [] | yes: no element, nothing to count | |

## Gates

Gate `capacity`: tool beekeeper.capacity with the candidate's kind and board fields, for example `{kind: implement, fields: {Team: [Bumblebee]}}`, pass `result.available`, reason `result.reason`, maxAge 2m, appliesTo [starting]. Limits are free unless a row says otherwise.

| # | Reading for the candidate's arguments | Queued | Admitted | Held, with reason |
|---|---|---|---|---|
| G1 | closed, read 09:09, reason "no runner with focus team:Bumblebee has a free slot: r1 1/1" | s starting | | s: `gate capacity: no runner with focus team:Bumblebee has a free slot: r1 1/1` |
| G2 | open, read 09:08:00; now 09:10:00 (exactly maxAge) | s starting | s: fresh | |
| G3 | open, read 09:08:00; now 09:10:00.000000001 | s starting | | s: `gate capacity: last reading at 2026-11-23T09:08:00Z is older than 2m` |
| G4 | none yet | s starting | | s: `gate capacity: no reading yet` |
| G5 | a reading for `Team: [Hornet]` only | s starting, `Team: [Bumblebee]` | | s: `gate capacity: no reading yet` (a reading counts only for the arguments it was read with) |
| G6 | closed, read 09:09 | s starting (head); m maintenance | m: the gate does not apply to it | s: as G1 |
| G7 | closed for team:Bumblebee, open for team:Hornet | s starting team:Bumblebee (head); h starting team:Hornet | h | s: as G1 |
| G8 | closed; items per person dave 1/1 | s starting dave | | s: `limit items per person owner=dave 1/1` (limits come first) |
| G9 | gate `freeze` without appliesTo, closed, reason "release freeze until 12:00" | r repair | | r: `gate freeze: release freeze until 12:00` (bypass passes limits, not a gate that applies to its class) |

## Bypass

Queue: items per person max 1, open Changes per repo max 1, capacity as above and closed, bypass [repair, incident].

| # | Leases | Queued | Admitted | Held, with reason |
|---|---|---|---|---|
| B1 | dave on alpha | r repair dave on alpha; i incident alice on alpha | r, i | |
| B2 | none | r repair dave on alpha, then s starting dave on beta, in one batch | r | s: `limit items per person owner=dave 1/1` (r's lease counts) |

## Parallel-safe footprints

Decision gate `parallel-safe?` with the rule in `queue-parallel-safe-decision-gate.yaml`; appliesTo [starting]; open Changes per repo max 3. Leases and candidate are in giantswarm/alpha unless a row says otherwise. Every hold reads `gate parallel-safe: a Change that may overlap is open in giantswarm/alpha`.

| # | Lease footprint | Candidate footprint | Admitted | Held |
|---|---|---|---|---|
| P1 | [pkg/auth/token.go] | [pkg/auth/token.go] (same file) | | yes |
| P2 | [pkg] | [pkg] (same directory) | | yes |
| P3 | [pkg] | [pkg/auth] (the lease is an ancestor) | | yes |
| P4 | [pkg/auth] | [pkg] (the candidate is an ancestor) | | yes |
| P5 | [pkg/] | [pkg/auth] (trailing slash) | | yes |
| P6 | [pkg] | [pkg2] (lexical sibling) | yes | |
| P7 | [pkg] in giantswarm/beta | [pkg] in giantswarm/alpha (different repos) | yes | |
| P8 | [] (missing) | [cmd] | | yes |
| P9 | [cmd] | [] (missing) | | yes |
| P10 | no lease in the repo | [] | yes | |
| P11 | [.] (the repo root) | [cmd] | | yes |
| P12 | [cmd, docs] | [api, docs/guide] | | yes (one overlapping pair is enough) |

## Effective owner

The owner is the procedure's expression, evaluated before `admit`: the item's assignee, else its epic's assignee, else the team's triage owner (bob). Limit `items per person`, max 1.

| # | Item | Owner | Leases | Admitted | Held, with reason |
|---|---|---|---|---|---|
| E1 | assignee alice, epic assigned to dave | alice | dave ×1 | yes | |
| E2 | no assignee, epic assigned to dave | dave | alice ×1 | yes | |
| E3 | no assignee, no epic | bob | dave ×1, alice ×1 | yes | |
| E4 | no assignee, epic without assignee | bob | bob ×1 | | `limit items per person owner=bob 1/1` |
| E5 | assignee alice, epic E1 of dave; epics per person max 1 | alice | alice E3 | | `limit epics per person owner=alice 1/1` (an epic counts for each owner of its items) |

## Group reservation

Limit `epics per person`: key owner, distinct epic, max 1, reserved until the run of procedure `epic` whose subject is the value has ended. Reservations are written `owner=value since`.

| # | Leases and reservations | Queued | Admitted | Held, with reason |
|---|---|---|---|---|
| R1 | no lease; dave=E1 since 09:00 | n dave E2 p1 | | n: `limit epics per person owner=dave 1/1` |
| R2 | no lease; dave=E1 since 09:00 | c dave E1 p3 | c, into the reserved slot | |
| R3 | no lease; dave=E1 since 09:00 | n dave E2 p1 09:01; c dave E1 p3 09:02 | c | n: as R1 |
| R4 | none: E1's run has ended | n dave E2 p1 | n; reservation dave=E2 since 09:10 | |
| R5 | none | c dave E1 | c; reservation dave=E1 since 09:10 | |
