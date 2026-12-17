"""Replay a HITL job trace through reservation-scheduling policies.

Policies
--------
today      What the fleet does now. Single reservations: one priority-aged FIFO
           with greedy best-fit placement (the earliest waiter that has a free
           compatible unit takes the free unit with the fewest extra caps), any
           rig (an approximation of the client's pick + 30 s work stealing that
           favours today). Gangs (mesh tests): the client picks one rig by free
           room, queues its n members as n independent reservations, and once
           the first is active gives the rest GATHER_S; otherwise it lets go of
           everything, backs off uniform(30,120) x attempt and re-queues at the
           back. Held-but-waiting members are idle-held board time.
atomic     Desk item D-785: the daemon grants a gang's n units at once (no idle
           holds), still greedy FIFO with best-fit, no planning. A gang waits
           until n compatible units of one domain are free at the same instant.
plan       The proposal: one spatiotemporal plan over every unit. Every queued
           job, in priority-aged order, gets the earliest slot [t, t+estimate)
           where a satisfying unit set (n units, caps, pins, colocation domain)
           is free in the plan; jobs whose slot starts now are granted
           atomically (conservative backfill: a later job may start early only
           in a hole that does not move any earlier job's slot). Among sets the
           planner prefers the one using the fewest SCARCE units (a cap fewer
           than 4 units have, e.g. the logic analyzer), and pays up to
           --scarce-penalty seconds of later start to leave a scarce unit free
           when a queued job needs that cap. Running jobs that overrun their
           estimate are extended in the plan (now + max(60 s, 25% of the
           estimate)) and everything re-plans on every event.
plan-fed   The same planner run per host (each daemon plans only its own units)
           with client routing: a job goes to the host whose plan quotes the
           earliest start, and every 60 s a queued job moves if another host now
           quotes >= 120 s earlier (today's client rebalancing, driven by quotes
           instead of free-room counts). Cross-host gangs are impossible here
           (none exist in the trace).

Estimates come from history only (no oracle): p75 of the last 20 completed works
of the same (owner, shape) key, else of the shape, else 600 s. --oracle uses each
job's true work instead (an upper bound on what better estimates could buy).

Usage:
  python3 sim.py trace.json fleet.json --policy plan [--gantt out.json]
                 [--snapshot <epoch> --snapshot-out plan.json] [--json metrics.json]

Stdlib only.
"""

from __future__ import annotations

import argparse
import bisect
import heapq
import json
import math
import random
import statistics
import sys
from collections import defaultdict

AGING = {"merge-queue": 0.0, "pr-ci": 1200.0, "dev": 3600.0}
GATHER_S = 900.0
BACKOFF = (30.0, 120.0)
DEFAULT_EST = 600.0
SCARCE_MAX_UNITS = 3
MIGRATE_EVERY = 60.0
MIGRATE_GAIN = 120.0


# ----------------------------------------------------------------- model ---


class Unit:
    __slots__ = ("idx", "name", "host", "type", "caps", "pin_only", "domains", "holder")

    def __init__(self, idx, d):
        self.idx = idx
        self.name = d["name"]
        self.host = d["host"]
        self.type = d["type"]
        self.caps = frozenset(d["caps"])
        self.pin_only = bool(d.get("pin_only"))
        self.domains = list(d.get("domains") or [d["host"]])
        self.holder = None


def serves(u: Unit, job: dict) -> bool:
    if job["type"] and u.type != job["type"]:
        return False
    if job["caps"] and not set(job["caps"]) <= u.caps:
        return False
    if job["pins"]:
        return u.name in job["pins"]
    if job["type"]:
        return True
    return not u.pin_only


def shape_of(job: dict) -> str:
    if job["n"] > 1:
        return f"gang x{job['n']}" + (" pinned" if job["pins"] else "")
    if job["type"] == "led-mapper-pi":
        return "pi"
    if "logic-analyzer-led-strip" in job["caps"]:
        return "c6 + analyzer"
    if job["pins"]:
        return "c6 pinned"
    return "c6 x1"


def pct(xs, p):
    if not xs:
        return 0.0
    xs = sorted(xs)
    k = (len(xs) - 1) * p / 100.0
    f = math.floor(k)
    c = min(f + 1, len(xs) - 1)
    return xs[f] + (xs[c] - xs[f]) * (k - f)


class Estimator:
    """p75 of the last 20 completed works per (owner, shape), then per shape."""

    def __init__(self, oracle=False):
        self.oracle = oracle
        self.by_key = defaultdict(list)
        self.by_shape = defaultdict(list)

    @staticmethod
    def keys(job):
        shape = (job["n"], job["type"], tuple(job["caps"]), tuple(job["pins"]))
        return (job["owner"],) + shape, shape

    def est(self, job) -> float:
        if self.oracle:
            return max(job["work"], 1.0)
        k, s = self.keys(job)
        for xs in (self.by_key.get(k), self.by_shape.get(s)):
            if xs:
                return max(60.0, pct(xs[-20:], 75))
        return DEFAULT_EST

    def done(self, job):
        if job.get("dead_lease"):
            return  # a dead client's hold is the lease, not the job (as in engine.recordHold)
        k, s = self.keys(job)
        self.by_key[k].append(job["work"])
        self.by_shape[s].append(job["work"])


# ------------------------------------------------------------- simulator ---


class Sim:
    def __init__(self, trace, fleet, policy, oracle=False, scarce_penalty=300.0, seed=1, depth=math.inf):
        self.jobs = [dict(j) for j in trace["jobs"]]
        self.units = [Unit(i, d) for i, d in enumerate(fleet["units"])]
        self.domain_kind = {k: v.get("kind", "") for k, v in (fleet.get("domains") or {}).items()}
        self.policy = policy
        self.est = Estimator(oracle)
        self.scarce_penalty = scarce_penalty
        self.scarce_first = False
        self.scarce_always = False
        self.reserve_after = 0.0  # a job earns a future reservation only after waiting this long
        self.depth = depth  # how many blocked jobs get a future reservation (inf = conservative, 1 = EASY)
        self.rng = random.Random(seed)
        self.ev = []
        self.seq = 0
        self.now = trace["t0"]
        self.queue = []  # queued entries (dict), any order; sorted on use
        self.intervals = []  # (unit, t0, t1, label, kind, job id)
        self.snap_at = None
        self.snapshot = None
        cap_count = defaultdict(int)
        for u in self.units:
            for c in u.caps:
                cap_count[c] += 1
        self.scarce = {c for c, n in cap_count.items() if n <= SCARCE_MAX_UNITS}
        self.planned_first = {}  # job id -> first planned start (plan stability)
        self.hosts = sorted({u.host for u in self.units})
        self.gang_seq = 0
        self.live = {}  # job id -> (job, units, start) for running jobs (plan policies)

    # -- events --
    def push(self, t, kind, payload):
        self.seq += 1
        heapq.heappush(self.ev, (t, self.seq, kind, payload))

    def run(self):
        for j in self.jobs:
            j["vt"] = j["arrival"] + AGING.get(j["prio"], AGING["pr-ci"])
            j["start"] = None
            j["idle_held"] = 0.0
            j["attempts"] = 0
            self.push(j["arrival"], "arrive", j)
        if self.policy == "plan-fed":
            self.push(self.now + MIGRATE_EVERY, "migrate", None)
        while self.ev:
            t, _, kind, p = heapq.heappop(self.ev)
            if self.snap_at is not None and self.snapshot is None and t >= self.snap_at:
                self.now = self.snap_at
                self.take_snapshot()
            self.now = t
            getattr(self, "on_" + kind)(p)
            # Keep migrating while other events are pending (arrivals, finishes, gang
            # timers) or something is running. With neither, nothing can ever change
            # again and the queue left over can never start: stop, and count those
            # jobs as unstarted, instead of re-pushing "migrate" forever.
            if kind == "migrate" and (self.live or any(e[2] != "migrate" for e in self.ev)):
                self.push(t + MIGRATE_EVERY, "migrate", None)
        return self

    def servable(self, job) -> bool:
        """Whether ANY set of the fleet's units (busy or not) could ever run job: its
        n members, pins, caps and colocation. The real daemon rejects such a request
        at once (400 "no set of N units ..."), and the client fails over to another
        rig or fails the test, so it never queues (e.g. a pin to a unit that has
        since left the fleet)."""
        cands = [u for u in self.units if serves(u, job)]
        return any(self.pick_set(job, g) is not None for g in self.colocated_sets(job, cands))

    # -- shared helpers --
    def hold(self, job, units, t0, label_kind="work"):
        for u in units:
            u.holder = job["id"]

    def free(self, job, units, t1, start, kind="work"):
        for u in units:
            u.holder = None
            self.intervals.append((u.name, start, t1, job, kind))

    def label(self, job):
        return f"{job['owner']} {job['id'][:8]}"

    # ================================================================ today
    def on_arrive(self, job):
        if not self.servable(job):
            job["unservable"] = True
            return
        if self.policy == "today":
            if job["n"] == 1:
                self.queue.append({"job": job, "m": 0, "host": None, "vt": job["vt"], "att": None})
            else:
                self.today_gang_attempt(job)
        elif self.policy == "atomic":
            self.queue.append({"job": job, "vt": job["vt"], "host": None})
        else:
            job["host"] = None
            if self.policy == "plan-fed":
                job["host"] = self.best_quote_host(job)
            self.queue.append({"job": job, "vt": job["vt"]})
        self.dispatch()

    def today_gang_attempt(self, job):
        job["attempts"] += 1
        n = job["n"]
        best = []
        for h in self.hosts:
            cands = [u for u in self.units if u.host == h and serves(u, job)]
            if len(cands) < n:
                continue
            room = sum(1 for u in cands if u.holder is None)
            qlen = sum(1 for e in self.queue if e["host"] in (h, None))
            best.append((h, room, qlen))
        if not best:
            return
        for need in (n, 1):
            roomy = [b for b in best if b[1] >= need]
            if roomy:
                host = self.rng.choices([b[0] for b in roomy], weights=[b[1] for b in roomy])[0]
                break
        else:
            m = min(b[2] for b in best)
            host = self.rng.choice([b[0] for b in best if b[2] == m])
        self.gang_seq += 1
        att = {"id": self.gang_seq, "job": job, "host": host, "active": {}, "first": None, "done": False}
        job["att"] = att
        vt = self.now + AGING.get(job["prio"], AGING["pr-ci"])
        for m in range(n):
            self.queue.append({"job": job, "m": m, "host": host, "vt": vt + m * 1e-3, "att": att})

    def on_gather(self, att):
        if att["done"] or att is not att["job"].get("att"):
            return
        job = att["job"]
        att["done"] = True
        for m, (u, t_act) in att["active"].items():
            u.holder = None
            self.intervals.append((u.name, t_act, self.now, job, "idle"))
            job["idle_held"] += self.now - t_act
        self.queue = [e for e in self.queue if e.get("att") is not att]
        wait = self.rng.uniform(*BACKOFF) * min(job["attempts"], 4)
        self.push(self.now + wait, "retry", job)
        self.dispatch()

    def on_retry(self, job):
        self.today_gang_attempt(job)
        self.dispatch()

    def best_fit(self, cands, job):
        need = set(job["caps"])
        return min(cands, key=lambda u: (len(u.caps - need), u.idx))

    def dispatch_today(self):
        while True:
            placed = False
            for e in sorted(self.queue, key=lambda e: e["vt"]):
                job = e["job"]
                cands = [u for u in self.units if u.holder is None and serves(u, job) and (e["host"] is None or u.host == e["host"])]
                if job["n"] > 1 and e["att"] is not None:
                    taken = {u.name for u, _ in e["att"]["active"].values()}
                    cands = [u for u in cands if u.name not in taken]
                    # a pinned gang member takes the pin no other member holds
                if not cands:
                    continue
                u = self.best_fit(cands, job)
                self.queue.remove(e)
                if job["n"] == 1:
                    u.holder = job["id"]
                    job["start"] = self.now
                    job["units"] = [u.name]
                    self.push(self.now + job["work"], "finish", (job, [u], self.now))
                else:
                    att = e["att"]
                    u.holder = job["id"]
                    att["active"][e["m"]] = (u, self.now)
                    if att["first"] is None:
                        att["first"] = self.now
                        self.push(self.now + GATHER_S, "gather", att)
                    if len(att["active"]) == job["n"]:
                        att["done"] = True
                        units = []
                        for m, (uu, t_act) in att["active"].items():
                            if self.now > t_act:
                                self.intervals.append((uu.name, t_act, self.now, job, "idle"))
                            job["idle_held"] += self.now - t_act
                            units.append(uu)
                        job["start"] = self.now
                        job["units"] = [x.name for x in units]
                        self.push(self.now + job["work"], "finish", (job, units, self.now))
                placed = True
                break
            if not placed:
                return

    # =============================================================== atomic
    def colocated_sets(self, job, free_units):
        """Candidate unit groups for job among free_units: one group per
        colocation domain (or all units when the job has no colocation)."""
        if job["coloc"] == "any" or job["n"] == 1:
            return [free_units]
        groups = defaultdict(list)
        for u in free_units:
            for d in u.domains:
                if self.domain_kind.get(d, "rf") == "rf":
                    groups[d].append(u)
        return list(groups.values())

    def pick_set(self, job, group, scarce_needed=frozenset()):
        """Best n units of group for job: pins first, then fewest scarce, then
        fewest extra caps. Returns (units, scarce_used) or None."""
        n = job["n"]
        need = set(job["caps"])
        if job["pins"]:
            pinned = [u for u in group if u.name in job["pins"]]
            if len(pinned) < n:
                return None
            return pinned[:n], 0
        if len(group) < n:
            return None
        ranked = sorted(group, key=lambda u: (len((u.caps - need) & scarce_needed), len(u.caps - need), u.idx))
        chosen = ranked[:n]
        return chosen, sum(1 for u in chosen if (u.caps - need) & scarce_needed)

    def dispatch_atomic(self):
        while True:
            placed = False
            for e in sorted(self.queue, key=lambda e: e["vt"]):
                job = e["job"]
                free = [u for u in self.units if u.holder is None and serves(u, job)]
                best = None
                for g in self.colocated_sets(job, free):
                    r = self.pick_set(job, g, frozenset(self.scarce))
                    if r and (best is None or r[1] < best[1]):
                        best = r
                if not best:
                    continue
                units = best[0]
                self.queue.remove(e)
                for u in units:
                    u.holder = job["id"]
                job["start"] = self.now
                job["units"] = [u.name for u in units]
                self.push(self.now + job["work"], "finish", (job, units, self.now))
                placed = True
                break
            if not placed:
                return

    # ================================================================= plan
    def running(self):
        """{unit idx: planned end} for held units."""
        out = {}
        for job, units, start in self.live.values():
            e = self.est.est(job)
            end = start + e
            if end <= self.now:
                end = self.now + max(60.0, 0.25 * e)
            for u in units:
                out[u.idx] = end
        return out

    def plan(self, host=None, extra=None, record=False):
        """Build the conservative-backfill plan for the queue (optionally one
        host's units only). Returns [(entry, start, units, est)] in plan order.
        `extra`, if given, is a job planned LAST (a quote)."""
        units = [u for u in self.units if host is None or u.host == host]
        busy = {u.idx: [] for u in units}  # sorted [(t0,t1)]
        for idx, end in self.running().items():
            if idx in busy:
                busy[idx].append((self.now, end))
        q = sorted((e for e in self.queue if host is None or e["job"].get("host") == host), key=lambda e: e["vt"])
        if self.scarce_first:
            # Jobs that NEED a scarce capability are planned first, in their own
            # priority-aged order: everyone else still backfills the scarce units'
            # holes, but never takes a slot a scarce-cap job could use.
            q = [e for e in q if set(e["job"]["caps"]) & self.scarce] + [e for e in q if not set(e["job"]["caps"]) & self.scarce]
        need_caps = set()
        for e in q:
            need_caps |= set(e["job"]["caps"]) & self.scarce
        out = []
        reserved_future = 0
        entries = q + ([{"job": extra, "vt": math.inf}] if extra is not None else [])
        for e in entries:
            job = e["job"]
            est = self.est.est(job)
            cands = [u for u in units if serves(u, job)]
            if len(cands) < job["n"]:
                out.append((e, math.inf, [], est))
                continue
            times = {self.now}
            for u in cands:
                for (_, t1) in busy[u.idx]:
                    if t1 > self.now:
                        times.add(t1)
            # Scarce caps this job would waste. With --scarce-always every scarce cap
            # counts (a burst's analyzer jobs may not have arrived yet); otherwise only
            # those some queued job needs.
            scarce_needed = frozenset((self.scarce if self.scarce_always else need_caps) - set(job["caps"]))
            best = None  # (score, t, units)
            tlist = sorted(times)
            if extra is None and (reserved_future >= self.depth or self.now - job["arrival"] < self.reserve_after):
                tlist = [self.now]  # past the reservation depth: start now in a hole, or wait unplanned
            for t in tlist:
                if best is not None and t >= best[0]:
                    break
                free = [u for u in cands if all(b1 <= t or b0 >= t + est for (b0, b1) in busy[u.idx])]
                if len(free) < job["n"]:
                    continue
                for g in self.colocated_sets(job, free):
                    r = self.pick_set(job, g, scarce_needed)
                    if not r:
                        continue
                    score = t + self.scarce_penalty * r[1]
                    if best is None or score < best[0]:
                        best = (score, t, r[0])
            if best is None:
                out.append((e, math.inf, [], est))
                continue
            _, t, chosen = best
            if t > self.now:
                reserved_future += 1
            for u in chosen:
                bisect.insort(busy[u.idx], (t, t + est))
            out.append((e, t, chosen, est))
        return out

    def dispatch_plan(self):
        hosts = [None] if self.policy == "plan" else self.hosts
        started = True
        while started:
            started = False
            for h in hosts:
                for e, t, units, est in self.plan(host=h):
                    jid = e["job"]["id"]
                    if jid not in self.planned_first and t != math.inf:
                        self.planned_first[jid] = t
                    if t <= self.now + 1e-9 and units and all(u.holder is None for u in units):
                        job = e["job"]
                        self.queue.remove(e)
                        for u in units:
                            u.holder = job["id"]
                        job["start"] = self.now
                        job["units"] = [u.name for u in units]
                        self.live[job["id"]] = (job, units, self.now)
                        self.push(self.now + job["work"], "finish", (job, units, self.now))
                        started = True
                if started:
                    break

    def best_quote_host(self, job):
        best = None
        for h in self.hosts:
            if not any(serves(u, job) for u in self.units if u.host == h):
                continue
            if job["n"] > 1 and sum(1 for u in self.units if u.host == h and serves(u, job)) < job["n"]:
                continue
            q = self.plan(host=h, extra=job)[-1][1]
            if best is None or q < best[0]:
                best = (q, h)
        return best[1] if best else self.hosts[0]

    def on_migrate(self, _):
        if self.policy != "plan-fed" or not self.queue:
            return
        quotes = {}
        for h in self.hosts:
            for e, t, units, est in self.plan(host=h):
                quotes[e["job"]["id"]] = t
        moved = False
        for e in sorted(self.queue, key=lambda e: e["vt"]):
            job = e["job"]
            cur = quotes.get(job["id"], math.inf)
            if cur <= self.now + MIGRATE_GAIN:
                continue
            for h in self.hosts:
                if h == job["host"]:
                    continue
                if sum(1 for u in self.units if u.host == h and serves(u, job)) < job["n"]:
                    continue
                q = self.plan(host=h, extra=job)[-1][1]
                if q + MIGRATE_GAIN < cur:
                    job["host"], cur, moved = h, q, True
        if moved:
            self.dispatch()

    # ============================================================== common
    def dispatch(self):
        if self.policy == "today":
            self.dispatch_today()
        elif self.policy == "atomic":
            self.dispatch_atomic()
        else:
            self.dispatch_plan()

    def on_finish(self, p):
        job, units, start = p
        for u in units:
            u.holder = None
            self.intervals.append((u.name, start, self.now, job, "dead" if job.get("dead_lease") else "work"))
        self.est.done(job)
        if self.policy.startswith("plan"):
            self.live.pop(job["id"], None)
        self.dispatch()

    def take_snapshot(self):
        snap = {"now": self.now, "policy": self.policy, "running": [], "planned": []}
        if self.policy.startswith("plan"):
            for job, units, start in self.live.values():
                e = self.est.est(job)
                snap["running"].append({"job": job["id"], "owner": job["owner"], "shape": shape_of(job), "units": [u.name for u in units],
                                        "start": start, "expected_end": max(start + e, self.now + 60)})
            hosts = [None] if self.policy == "plan" else self.hosts
            # Binding slots: what the policy actually reserves. Display slots: the full
            # conservative plan, so a job too young for a binding reservation (see
            # --reserve-after) still shows where it would land (its ETA).
            binding = set()
            for h in hosts:
                for e, t, units, est in self.plan(host=h):
                    if t != math.inf:
                        binding.add(e["job"]["id"])
            saved = (self.reserve_after, self.depth)
            self.reserve_after, self.depth = 0.0, math.inf
            display = {h: self.plan(host=h) for h in hosts}
            self.reserve_after, self.depth = saved
            for h in hosts:
                latest = -math.inf  # latest planned start of any job AHEAD in priority order
                for e, t, units, est in display[h]:
                    job = e["job"]
                    if t == math.inf:
                        continue
                    backfilled = t < latest  # starts before a job that is ahead of it: it fills a hole
                    latest = max(latest, t)
                    snap["planned"].append({"job": job["id"], "owner": job["owner"], "shape": shape_of(job), "units": [u.name for u in units],
                                            "arrival": job["arrival"], "planned_start": t, "expected_end": t + est,
                                            "backfilled": backfilled, "binding": job["id"] in binding, "prio": job["prio"]})
        self.snapshot = snap

    # ============================================================= metrics
    def metrics(self, t0, t1=None):
        done = [j for j in self.jobs if j["start"] is not None]
        unservable = [j for j in self.jobs if j.get("unservable")]
        unstarted = [j for j in self.jobs if j["start"] is None and not j.get("unservable")]
        by = defaultdict(list)
        for j in done:
            by[shape_of(j)].append(j)
        shapes = {}
        for s, js in sorted(by.items()):
            w = [j["start"] - j["arrival"] for j in js]
            shapes[s] = {
                "jobs": len(js),
                "wait_p50": pct(w, 50), "wait_p90": pct(w, 90), "wait_p99": pct(w, 99), "wait_max": max(w),
                "over_1h": sum(1 for x in w if x > 3600),
                "idle_held": sum(j["idle_held"] for j in js),
            }
        end = max(j["start"] + j["work"] for j in done)
        span = end - t0
        c6 = [u for u in self.units if u.type == "esp32c6"]
        c6n = {u.name for u in c6}
        busy = sum(b - a for (un, a, b, job, k) in self.intervals if un in c6n)
        work = sum(b - a for (un, a, b, job, k) in self.intervals if un in c6n and k == "work")
        idle = sum(b - a for (un, a, b, job, k) in self.intervals if k == "idle")
        allw = [j["start"] - j["arrival"] for j in done]
        stab = [j["start"] - self.planned_first[j["id"]] for j in done if j["id"] in self.planned_first]
        return {
            "policy": self.policy,
            "jobs": len(done), "unstarted": len(unstarted), "unservable": len(unservable),
            "makespan_h": span / 3600.0,
            "c6_busy_util": busy / (len(c6) * span),
            "c6_work_util": work / (len(c6) * span),
            "idle_held_board_s": idle,
            "wait_all_p50": pct(allw, 50), "wait_all_p90": pct(allw, 90), "wait_all_max": max(allw),
            "gang_attempts": sum(j["attempts"] for j in done if j["n"] > 1),
            "plan_slip_p90": pct(stab, 90) if stab else None,
            "shapes": shapes,
        }

    def gantt(self, lo, hi):
        rows = []
        for un, a, b, job, k in self.intervals:
            if b < lo or a > hi:
                continue
            u = next(x for x in self.units if x.name == un)
            rows.append({"unit": un, "host": u.host, "start": a, "end": b, "kind": k, "job": job["id"], "owner": job["owner"],
                         "shape": shape_of(job), "n": job["n"]})
        return rows


def observed_metrics(trace):
    by = defaultdict(list)
    for j in trace["jobs"]:
        by[shape_of(j)].append(j)
    shapes = {}
    for s, js in sorted(by.items()):
        w = [j["obs"]["wait"] for j in js]
        shapes[s] = {"jobs": len(js), "wait_p50": pct(w, 50), "wait_p90": pct(w, 90), "wait_p99": pct(w, 99), "wait_max": max(w),
                     "over_1h": sum(1 for x in w if x > 3600), "idle_held": sum(j["obs"]["idle_held"] for j in js)}
    allw = [j["obs"]["wait"] for j in trace["jobs"]]
    return {"policy": "observed", "jobs": len(trace["jobs"]), "idle_held_board_s": sum(j["obs"]["idle_held"] for j in trace["jobs"]),
            "wait_all_p50": pct(allw, 50), "wait_all_p90": pct(allw, 90), "wait_all_max": max(allw),
            "gang_attempts": sum(j["obs"]["attempts"] for j in trace["jobs"] if j["n"] > 1), "shapes": shapes}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("trace")
    ap.add_argument("fleet")
    ap.add_argument("--policy", default="plan", choices=["today", "atomic", "plan", "plan-fed", "observed"])
    ap.add_argument("--oracle", action="store_true")
    ap.add_argument("--scarce-penalty", type=float, default=300.0)
    ap.add_argument("--seed", type=int, default=1)
    ap.add_argument("--depth", type=float, default=math.inf, help="reservation depth: inf = conservative backfill, 1 = EASY")
    ap.add_argument("--scarce-first", action="store_true")
    ap.add_argument("--scarce-always", action="store_true", help="charge --scarce-penalty for any scarce unit, not only when a queued job needs it")
    ap.add_argument("--reserve-after", type=float, default=0.0, help="seconds a job waits before it gets a future reservation (0 = at once)")
    ap.add_argument("--json")
    ap.add_argument("--gantt")
    ap.add_argument("--gantt-window", nargs=2, type=float)
    ap.add_argument("--snapshot", type=float)
    ap.add_argument("--snapshot-out")
    a = ap.parse_args()
    trace = json.load(open(a.trace))
    fleet = json.load(open(a.fleet))
    if a.policy == "observed":
        m = observed_metrics(trace)
    else:
        s = Sim(trace, fleet, a.policy, oracle=a.oracle, scarce_penalty=a.scarce_penalty, seed=a.seed, depth=a.depth)
        s.live = {}
        s.scarce_first = a.scarce_first
        s.scarce_always = a.scarce_always
        s.reserve_after = a.reserve_after
        s.snap_at = a.snapshot
        s.run()
        m = s.metrics(trace["t0"])
        if a.oracle:
            m["policy"] += "+oracle"
        if a.scarce_first:
            m["policy"] += "+scarcefirst"
        if a.scarce_always:
            m["policy"] += "+scarcealways"
        if a.reserve_after:
            m["policy"] += f"+after{a.reserve_after:g}"
        if a.depth != math.inf:
            m["policy"] += f"+depth{a.depth:g}"
        if a.scarce_penalty != 300.0:
            m["policy"] += f"+pen{a.scarce_penalty:g}"
        if a.gantt:
            lo, hi = a.gantt_window or (trace["t0"], trace["t1"])
            json.dump(s.gantt(lo, hi), open(a.gantt, "w"))
        if a.snapshot_out and s.snapshot:
            json.dump(s.snapshot, open(a.snapshot_out, "w"))
    if a.json:
        json.dump(m, open(a.json, "w"), indent=1)
    print(json.dumps({k: v for k, v in m.items() if k != "shapes"}))
    for sh, v in m["shapes"].items():
        print(f"  {sh:18s} n={v['jobs']:4d} p50={v['wait_p50']/60:6.1f}m p90={v['wait_p90']/60:6.1f}m p99={v['wait_p99']/60:6.1f}m max={v['wait_max']/60:6.1f}m >1h={v['over_1h']:3d} idle={v['idle_held']:8.0f}")


if __name__ == "__main__":
    main()
