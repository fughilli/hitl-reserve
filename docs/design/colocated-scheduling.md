# Colocated multi-unit reservations and cooperative spatiotemporal scheduling

Status: **proposal, awaiting owner approval** (no daemon change yet). Simulator and
results: [`tools/schedsim`](../../tools/schedsim). Supersedes splanc desk item D-785
("atomic gangs + best-fit units").

## 1. Problem

The splanc fleet's mesh HITL tests need 2–3 ESP32-C6 boards that share one RF
environment (today: one rig's provisioning AP). The daemon hands out exactly one
unit per reservation, so the client (`pi/hitl/harness/mesh_gang.py`) queues n
reservations on one rig and gathers them:

- **Idle holds.** The first members to activate sit idle while the rest queue, up
  to `GATHER_S` = 900 s, then the gang gives everything back and retries from the
  back of the queue. On 2026-12-16 that held boards idle for **24.8 board-hours**
  (89,000 board-s, about 19% of real demand), and 16 gangs never gathered at all.
- **No shape awareness.** The daemon's best-fit only chooses among the units free
  *now*. When the only free board is one of rig-2's two logic-analyzer C6s, a
  plain or mesh job takes it, and the analyzer tests (wifi_cadence, led_capture)
  then wait: **p90 93 min** observed.
- **Atomic grants alone starve big shapes.** The obvious fix (grant n units at
  once, D-785) removes idle holds but, with greedy FIFO placement, a 3-board gang
  waits until 3 boards of one rig happen to be free at the same instant while
  single-board jobs keep taking each board as it frees. In the replay below, 3-DUT
  gangs get *worse* than today at p90 (76 → 88 min).
- **Queue state is in memory**: a daemon restart drops every queued reservation.

The owner's direction (2026-12-16): generalise the existing "group of DUTs" support
so the hardware registry states physical colocation, possibly across rigs; any
satisfying combination of units can fill a reservation; and the schedulers
cooperate so no reservation shape starves or starves others (spatiotemporal bin
packing). Plus: a Grafana view of the schedule showing how groups are bin-packed.

## 2. What exists today (and what this builds on)

- **Composite units** (`catalog.UnitSpec.components`): a unit is one or more
  components attached together. The amd-rig phone units and the mesh RF bench
  (`mesh-bench-1`: 4 u.FL C6s + 2 P4 + RF controller + camera + analyser) are
  static composites.
- **Shared components (#20, 3d8d616):** two units may list the same component
  (a lamp reservable alone and together with a phone). Holding a unit holds its
  components; any other unit sharing one is `blocked_by` until release. This is
  the "groups both independently and as a reservable unit" feature.
- **Priority classes with aging (#17):** virtual arrival = arrival + class offset
  (merge-queue 0, pr-ci 20 min, dev 60 min). Per-type hold EWMA feeds a list-scheduling
  ETA, `/queue`, and the capacity metrics behind the Grafana capacity dashboard
  (splanc #377/#387).
- **Leases (#19):** queued and active reservations heartbeat; the reaper releases
  lapsed ones; a lapsed waiter is never started.
- **Client routing (splanc #628/#364):** the client picks a rig by admittable room
  and re-picks queued reservations every 30 s; it re-queues on 404 after a restart.

The proposal keeps all of this. A static composite becomes a special case of a
*dynamic* composite: a reservation for n units inside one colocation domain is a
composite the scheduler assembles at grant time, and component locking (#20) is
exactly the mechanism that keeps the members exclusive.

## 3. Registry model: colocation domains

Add **domains** to the catalog. A domain is a named set of units with a kind:

```json
"domains": {
  "ap:rig-2":        {"kind": "rf",   "parent": "rack:lab-a",
                      "comment": "rig-2's provisioning AP; every rig-2 C6 joins it"},
  "rfmatrix:rig-4":  {"kind": "rf-conducted", "parent": "ap:rig-4",
                      "comment": "XIAO u.FL nodes on the attenuator matrix",
                      "paths": {"xiao-0/xiao-1": {"atten_db": [0, 90]}}},
  "rack:lab-a":      {"kind": "rack"},
  "site:lab":        {"kind": "site"}
},
"units": [
  {"name": "c6-003f08", "domains": ["ap:rig-2"], ...},
  {"name": "xiao-0",    "domains": ["rfmatrix:rig-4"], ...}
]
```

- A unit is in one or more domains; `parent` makes the tree (a unit in
  `rfmatrix:rig-4` is also in `ap:rig-4`, `rack:lab-b`, `site:lab`).
- **Discovered units** (USB C6s) get their host's default domain from a catalog
  key (`discovery.domains: ["ap:<host>"]`), so nothing per-board is needed for
  the common case.
- **Cross-rig domains** are allowed: a domain lists units on several hosts (for
  example two rigs in one rack sharing an AP or an RF enclosure). Every host's
  catalog carries the same fleet-wide `domains` block (splanc already bakes one
  fleet-identical catalog), and each host's units name their domains. The
  domain's **owner** host is the lexically first host that has a member, unless
  set with `"owner"` (see §5.4).
- `paths` is free-form metadata a test can read (attenuation ranges, which
  antenna port goes where). The scheduler only uses domain membership.
- Capabilities stay as they are (`flash`, `logic-analyzer-led-strip`, `ufl`,
  `real-ble`, `chip:esp32c6` ...), from components, unit extras and shared-resource
  bindings. The scheduler also derives a **scarcity** for each capability: a cap
  held by at most 3 units of a host (today the analyzer, the Pi FPGA, the phones)
  is scarce. `"scarce": true|false` on a resource type or binding overrides it.

Static composite units stay valid and unchanged (`mesh-bench-1` remains one
pin-only unit). Over time a static composite whose members are also independently
useful can be replaced by its members plus a domain.

## 4. Reservation shape

`ReserveRequest` gains an optional `shape`; a request without one is today's
single-unit request (n = 1, its existing `unit`/`unit_type`/`require_caps`):

```json
{
  "owner": "mesh_smoke@runner-x", "priority": "pr-ci",
  "shape": {
    "members": [
      {"unit_type": "esp32c6", "count": 3},
      {"require_caps": ["logic-analyzer-led-strip"], "count": 1, "optional": false}
    ],
    "colocation": {"within": "rf"},
    "expected_seconds": 600
  },
  "estimate_key": "//pi/hitl/tests:mesh_smoke"
}
```

- `members`: one or more member specs (type pin, caps, optional name pin), each with
  a count. Members are matched as a bipartite assignment, so "2 plain C6 + 1 with
  the analyzer" works.
- `colocation.within`: a domain kind (`rf`, `rf-conducted`, `rack`, `site`) or a
  domain name (`ap:rig-4`); every member must share one domain of that kind. `any`
  (the default) means no constraint. Mesh tests send `{"within": "rf"}`.
- **Granted atomically**: the reservation becomes active only when every member's
  environment is up. If one start fails, the others are torn down and the request
  is released with the error, exactly as a failed single-unit start is today (a
  re-queue could trap a request in a start/fail loop on a broken unit; the client
  re-reserves). No partial holds ever exist.
- The active reservation reports `units: [...]` and `endpoints: [...]` in member
  order; the existing single `unit`/`endpoint` fields carry member 0 for old
  clients. Each member runs in its own environment, as today (same isolation,
  same per-unit raw-USB tree), so the harness code that drives one DUT per
  endpoint does not change. One `release` ends all members.
- `expected_seconds` and `estimate_key` feed the duration estimate (§6). Both are
  optional; the daemon falls back to history.

## 5. Scheduling

### 5.1 The plan

Each daemon keeps a **plan**: for every unit it is authoritative for, a time line
of intervals. Running reservations occupy `[start, expected_end)`; queued ones get
planned slots. The plan is recomputed from scratch on every event (reserve,
release, heartbeat-expiry, hot-plug, a 30 s tick). That is cheap: the Python
simulator replans about 3,000 times over the 14 h trace, with up to 160 queued
requests, in 20 s (about 7 ms a replan).

Planning, in queue order (priority-aged virtual arrival, unchanged from #17):

1. For a request, candidate start times are *now* and every interval end in the
   plan of the units that could serve it.
2. At each candidate t (earliest first), the units free for `[t, t + estimate)`
   are grouped by colocation domain; if a domain has a satisfying assignment, the
   request gets that slot. Among satisfying sets the planner picks the one using
   the fewest scarce units the request does not need, then the fewest extra caps
   (today's best-fit, now with lookahead).
3. The slot is written into the plan, so later requests plan around it.
4. Every request whose slot starts *now* is granted (atomically).

This is **conservative backfill**: a request can start early only in a hole that
moves no earlier request's slot, so a large shape is never starved by a stream of
small ones, and small ones still fill gaps in front of it.

Two refinements, both chosen by the simulator (§8):

- **Scarce-first.** Requests that *need* a scarce capability are planned before
  the others (each group in its own priority order). Everyone else may still use a
  scarce unit, but only in a hole no scarce-cap request can use. Analyzer tests'
  p90 wait drops from 61 min (today's model) to 14–24 min at almost no cost to
  anyone else.
  The penalty only applies when a queued request needs the scarce cap, so the
  first plain request of a CI burst can still take the analyzer board a second
  before the burst's analyzer requests arrive. `scarce_always` charges it for any
  scarce unit; in the per-daemon replay that brings analyzer p90 from 24 to 14 min
  but moves 2-DUT gang p90 from 37 to 52 min, so it is left as a tunable for the
  shadow phase (§7).
- **Reserve after 30 min.** A request gets a *binding* future slot only once it has
  waited `reserve_after` = 30 min (or is at the head of its class). Younger
  requests start greedily in any hole that does not touch a binding slot. Pure
  conservative backfill holds boards idle in front of every planned gang even when
  the gang has only just arrived; deferring the reservation keeps today's quick
  turnaround for single jobs and still bounds every shape's wait (the aging bound
  of #17 plus one estimated hold). Younger requests still get a non-binding slot
  for ETA and display.

Nothing is preempted, ever. Priority classes keep their meaning: they reorder the
queue, the plan follows the queue.

### 5.2 Where coordination lives (decision)

| option | how | failure behaviour | cost |
|---|---|---|---|
| **A. Federated (recommended)** | Each daemon plans only its own units. Clients ask every daemon for a **quote** (`POST /quote {shape}` → earliest planned start) and queue where it is earliest; queued requests re-quote every 60 s and move if another daemon now quotes ≥ 120 s earlier (today's rebalancing, driven by quotes instead of free-room counts). Cross-host domains are planned by the domain's owner daemon (§5.4). | A down rig stops quoting; requests that only it can serve fail fast as RIG_DOWN (the owner's rule: a down rig is a CI failure). Others route around it. No new single point of failure. | Small: the planner is local, the quote is the planner run with one extra request. |
| B. Central scheduler | One scheduler (a daemon elected by lease, or a separate service) plans every unit; daemons become executors. | The scheduler host is a single point of failure for the whole fleet; leader election needs a consensus/lease store the fleet does not have (stdlib-only, no etcd). | Large, and the simulator shows little to gain (below). |
| C. Gossip | Daemons exchange queue state and each computes the global plan deterministically. | Split-brain and divergent plans under partitions; hard to debug. | Large. |

Simulator: the federated planner is within a few minutes of a single global
planner at nearly every percentile (3-DUT gang p90 66 vs 65 min, all-jobs p90 39 vs
39 min). The one visible gap is the analyzer jobs (p90 24 vs 14 min, max 29 vs 25). Single-rig gangs, which are
all of today's gangs, never need cross-daemon agreement. So: **A**.

### 5.3 Cross-host colocation domains

When a domain spans hosts, its **owner** daemon plans the domain's shapes. It holds
*advance reservations* on the member hosts: an ordinary reservation with
`not_before = t` (a new field) that the member host plans like any other and that
pins the unit. When every member host reports the advance reservation active, the
owner grants the request; if any member host does not confirm within one lease,
the owner releases the others and re-plans (two-phase, no consensus needed: each
unit still has exactly one authority). A member host that is down makes the
domain's shapes fail as RIG_DOWN, visibly. No cross-host domain exists yet; this
lands only when the rig-4 XIAO RF bench or a shared enclosure needs it.

### 5.4 Persistence

The queue and the active set are written through to `<state-dir>/queue.json`
(atomic rename, fsync) on every change. On start the daemon reloads it:

- queued requests come back at their positions with their lease clocks intact (a
  client that died during the restart is reaped one lease later, as before);
- an active reservation whose environment is still running (the runner reports it)
  is adopted; one whose environment is gone is released with
  `reason="daemon restart: environment lost"`.

That removes the "a deploy drops the queue" problem, so idle-gated deploys no
longer need the fleet to drain to 0/0.

## 6. Durations, leases and overruns

- **Estimate** = p75 of the last 20 completed holds for the `estimate_key` (the
  Bazel target; the harness already knows it), else for the owner, else for the
  shape, else 10 min. A client's `expected_seconds` is used when there is no
  history yet. Dead-lease holds are excluded (as the hold EWMA already does).
  Shown in `/queue` and `/schedule`, so a bad estimate is visible.
- **Leases are unchanged**: heartbeat every 20 s, reclaimed after `lease_seconds`
  without one, queued and active alike. A dead gang member's lease ends the whole
  gang (all members release together).
- **Overrun**: a running job past its estimate is not touched. The plan extends it
  to `now + max(60 s, 25% of the estimate)` and replans; slots behind it slide. The
  next completed hold raises that key's estimate. A hold longer than
  `max_hold` (default 4 × p99 for its key, at least 1 h) is flagged on the status
  page and in metrics (`hitl_reservation_overrun_total`), never killed.
- **Cancellation**: `release` of a queued request removes its slot and replans; of a
  granted gang, releases all members.

## 7. Migration and rollout

Phased upstream PRs, each with unit tests and a simulator replay of the latest
journals:

1. **Registry**: `domains` in the catalog, discovery default domains, unit
   `domains` in `/status`, scarcity derivation. No behaviour change.
2. **Atomic shaped grants** in the engine: `shape` in `ReserveRequest`,
   member assignment, all-or-nothing start, multi-endpoint reservations, queue
   persistence. Single-unit requests behave exactly as now. A Go port of the
   simulator's replay (`cmd/hitl-schedsim`) drives the real engine against the
   trace and must match the Python model's numbers within a few percent.
3. **Planner**: the plan, scarce-first, reserve-after, estimates, `/schedule`
   and `/quote`. Feature-flagged (`--planner=off|shadow|on`): `shadow` computes and
   exports the plan while placement stays greedy, so the dashboards can be checked
   against reality for a few days before `on`.
4. **Client**: `hitl_client` sends shapes (mesh tests stop gathering; `mesh_gang.py`
   becomes one shaped request) and routes by quote. Old clients keep working: an
   old single request is a 1-member shape; an old gang client still works, it just
   wastes what it wastes today.
5. **Cross-host domains** (only when needed).

Rollout: one rig at a time, idle-gated, with owner approval, rig-4/5 first (two
boards each, least traffic), then rig-1, then rig-2 (analyzer). `shadow` first on
each rig. Old and new daemons coexist: the client falls back to free-room routing
for a daemon that does not answer `/quote`.

Observability:

- Existing capacity metrics (#17, dashboards #377/#387) stay; add
  `hitl_shape_wait_seconds{shape}` histograms, `hitl_plan_slip_seconds` (granted
  start minus first planned start), `hitl_scarce_unit_lent_seconds`, overrun
  counters, and per-unit `hitl_unit_idle_held_seconds` (should read 0).
- **The schedule view** (next section).

## 8. Simulator and results

`tools/schedsim` (Python, stdlib):

- `trace.py` turns the daemons' lifecycle journals into jobs. A single reservation
  is a job. A mesh gang's n reservations, chained across its abandoned attempts,
  are one job that arrives at its first attempt and whose work is the span all
  members were active together.
- `sim.py` replays the trace (open loop: original arrival times) through `today`
  (one reservation per unit, greedy best-fit, the gang client with GATHER_S and
  back-off), `atomic` (D-785), `plan` (one global planner) and `plan-fed`
  (per-daemon planners with quote routing), with the options above.

Trace: 2026-12-16 04:12–18:39 UTC, rig-1/2/4/5 journals, 2,165 reservations →
1,446 jobs (992 single C6, 66 analyzer, 73 name-pinned, 55 Pi, 82 + 26 pinned
2-DUT gangs, 152 3-DUT gangs). 15 units.

Waits in minutes (job arrival to the moment its work can start; for a gang, when
its last member is in):

| policy | idle-held board-h | wait p50 / p90, all jobs | c6 x1 p90 | c6 + analyzer p90 / max | gang x2 p90 | gang x3 p50 / p90 / max | waits > 1 h |
|---|---|---|---|---|---|---|---|
| observed (journals) | 24.8 | 9 / 62 | 52 | 93 / 107 | 67 | 34 / 79 / 123 | 152 |
| today (model) | 29.3 | 17 / 54 | 50 | 61 / 73 | 63 | 33 / 76 / 147 | 106 |
| D-785: atomic gangs, greedy | 0.0 | 5 / 33 | 22 | 29 / 45 | 33 | 37 / 88 / 110 | 52 |
| plan, conservative backfill, FIFO | 0.0 | 8 / 46 | 39 | 49 / 68 | 42 | 25 / 59 / 82 | 55 |
| plan + scarce-first | 0.0 | 7 / 45 | 41 | 13 / 25 | 44 | 26 / 59 / 80 | 53 |
| plan + scarce-first + reserve after 30 min (one planner) | 0.0 | 6 / 39 | 28 | 14 / 25 | 38 | 34 / 65 / 84 | 46 |
| **proposed: same, per daemon (federated)** | **0.0** | **5 / 39** | **27** | **24 / 29** | **37** | **35 / 66 / 85** | **41** |
| plan, EASY (only the head reserves) | 0.0 | 7 / 41 | 34 | 60 / 73 | 43 | 28 / 64 / 88 | 66 |
| plan, FIFO, perfect estimates | 0.0 | 7 / 43 | 38 | 47 / 66 | 43 | 25 / 55 / 77 | 50 |

Utilisation: today the C6s are *held* 77% of the replay span but do work only 61%
of it; under every atomic policy held = work = 62% (the rest is the idle-held gang
time). The same work is done; it no longer occupies boards that do nothing.

Reading the table:

- Atomic grants are where most of the gain comes from (idle holds → 0, single-job
  p90 halves). On their own they make 3-DUT gangs *worse* (p90 76 → 88, max 147 →
  110 only because demand fell): big shapes starve behind small ones.
- The plan bounds that: 3-DUT gang max 85 min and p90 66 min, the analyzer jobs'
  p90 61 → 24 min, and the fewest waits over an hour (106 → 41), while single jobs
  keep most of the atomic gain (p90 50 → 27 vs 22 under pure atomic). That 5-minute
  single-job cost is the price of not starving gangs; `reserve_after` is the knob
  (0 = strict conservative backfill, gangs p90 59 but single jobs p90 41; ∞ =
  greedy atomic).
- Better estimates help little (perfect estimates: −4 min at gang p90), so p75 of
  history is good enough; EASY (only the head reserves) is worse on every shape.
- Federated planning is within a few minutes of a global planner.

Reproduce (from the repo root; the journals come from `journalctl -u hitl-reserved` on each rig,
parsed into reservations by `journal.py`):

```
python3 tools/schedsim/journal.py journals/ resv.json
python3 tools/schedsim/trace.py resv.json > trace.json
python3 tools/schedsim/sim.py trace.json tools/schedsim/fleet-2026-12-16.json --policy today
python3 tools/schedsim/sim.py trace.json tools/schedsim/fleet-2026-12-16.json --policy plan-fed \
    --scarce-first --reserve-after 1800
```

Caveats: the replay is open loop (a retry arrives when it really did, although in
reality a faster first attempt would bring it earlier). The `today` model routes
single jobs globally (approximating the 30 s client rebalancing), which flatters
today's single-job waits (model p50 17 min vs 9 observed) and slightly
overstates idle holds (29 vs 25 board-h); gang waits match the journals (3-DUT
p50 33 vs 34 min). These biases favour *today*, so the gains are, if anything,
understated. Two pinned-gang shapes (`mesh_lone_gateway`, pinned to rig-2's two
analyzer boards) stay slow under every policy: they should ask for the analyzer cap,
or the test should not need those boards.

## 9. The schedule view (Grafana)

Daemon side: `GET /schedule` returns the plan: per unit, the running reservations
(id, owner, estimate key, shape, gang id, start, expected end) and planned slots
(id, shape, gang id, planned start, expected end, `binding`, `backfilled`), plus
the queue in plan order with each request's ETA. Federated: each daemon serves its
own; the dashboard queries all of them (one query per rig, unioned).

Panel: Grafana's built-in **state-timeline** used as a Gantt chart. The stack has
no Gantt or ECharts panel plugin installed, and the Editor token cannot install
plugins, so the least custom option that works is the built-in one:

- rows = units, ordered by colocation domain (`rig-2 · c6-003f08`);
- bars = reservations, text `<shape> <test> #<id>`; a gang's n bars share text and
  colour, so a gang reads as one block across its rows;
- colours by shape (purple 3-DUT gang, blue 2-DUT gang, orange analyzer, green
  single, yellow Pi), **red = idle-held**, pale = planned (`plan` binding, `fill`
  backfilled into a hole, `eta` not yet binding);
- the now line is an annotation.

Data path: the Infinity datasource (already used by the fx_bench and capacity
dashboards). For the simulator the frames are inline in the dashboard JSON
(`tools/schedsim/grafana_gantt.py`). For live data Grafana Cloud must reach the
daemons, which are only on the tailnet; two options:

1. **Grafana Cloud private data source connect (PDC)**: run the PDC agent on one
   host (rig-1); Infinity then queries `http://hitl-rig-N:8087/schedule` directly.
   Live, no new storage, a few lines of nix. Needs the owner to create the PDC
   network/token in the Grafana Cloud UI (admin).
2. A push: the daemon writes the plan to a file Alloy already ships (Loki) every
   30 s, and the panel reads the last snapshot. No admin step, but more parsing in
   the panel and a 30 s lag.

Recommended: PDC (to confirm with the owner). The dashboard-sync CI workflow still
403s (its GRAFANA_TOKEN cannot write dashboards; it needs an Editor service-account
token only the owner can create). Until then dashboards are posted by hand with the
Editor token in `credentials/`.

Live now (simulated): **https://splanc.grafana.net/d/hitl-schedule-sim**, the
2026-12-16 journals replayed, 09:30–11:45 UTC (the morning burst):

Today's model. Red is boards held idle by gangs waiting for their last member;
purple 3-DUT gangs are smeared across many short holds:

![today](img/schedsim-today.png)

Proposed (federated, scarce-first, reserve after 30 min). No red; each gang
starts as one block; rig-2's analyzer boards (orange) go to analyzer jobs:

![proposed](img/schedsim-proposed.png)

The plan at 10:15: what ran, the running holds to their expected end, then 78
queued requests at their planned slots (pale; `fill` = backfilled):

![plan snapshot](img/schedsim-plan-snapshot.png)

## 10. Open questions for the owner

1. Approve the design and the phase order (§7)? (desk decision)
2. Coordination: federated (recommended) vs a central scheduler (§5.2).
3. Live schedule view data path: PDC (needs a Grafana Cloud admin step) vs Loki push.
4. Dashboard-sync CI needs an Editor service-account token as the `GRAFANA_TOKEN`
   secret (owner-only action).
