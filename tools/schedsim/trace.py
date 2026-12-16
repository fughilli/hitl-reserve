"""Turn hitl-reserved lifecycle journals into a replayable job trace.

Input: the reservation list `resv.py` builds from the daemons' `reserve:` /
`reconcile: ... active` / `release:` journal lines (one dict per reservation:
id, host, owner, cls, caps, type, unitreq, reserve, active, unit, release,
reason, wasActive).

Output: one JOB per unit of work a client wanted, in arrival order:

  single reservation  -> a job of n=1 with the hold it actually used
  gang (mesh_* owner) -> the n reservations one client queued together on one
                         rig, chained across its abandoned attempts; the job
                         arrives at its FIRST attempt and its work is the span
                         all n members were active together in the attempt that
                         succeeded (the test only runs once the last member is in)

Each job also records what the journal says it OBSERVED (wait, idle-held
board-seconds, attempts) so the simulator's "today" model can be checked
against reality.

Stdlib only. Usage: python3 trace.py resv.json > trace.json
"""

from __future__ import annotations

import json
import sys
from collections import defaultdict

# A gang's members are reserved by one client within this many seconds.
GANG_WINDOW_S = 5.0
# An abandoned gang attempt is retried within GATHER_S-independent back-off:
# uniform(30,120) x attempt (capped at 4) => at most 480 s, plus slack.
RETRY_LINK_S = 900.0
LEASE_EXPIRED = "lease expired (no heartbeat)"


def is_gang_owner(owner: str) -> bool:
    return owner.startswith("mesh_")


def norm_caps(c: str | None) -> list[str]:
    caps = sorted(x for x in (c or "").split() if x and x != "chip:esp32c6")
    return caps


def build(resv: list[dict]) -> dict:
    resv = [r for r in resv if "reserve" in r]
    resv.sort(key=lambda r: (r["reserve"], r["id"]))

    singles, gang_rows = [], []
    for r in resv:
        (gang_rows if is_gang_owner(r.get("owner", "")) else singles).append(r)

    jobs: list[dict] = []
    dropped = defaultdict(int)

    # --- singles -----------------------------------------------------------
    for r in singles:
        if not r.get("wasActive") or "active" not in r or "release" not in r:
            dropped["single_never_active"] += 1  # gave up / died while queued
            continue
        jobs.append(
            {
                "id": r["id"],
                "owner": r.get("owner", "").split("@")[0],
                "prio": r.get("cls") or "pr-ci",
                "arrival": r["reserve"],
                "n": 1,
                "type": r.get("type") or "",
                "caps": norm_caps(r.get("caps")),
                "pins": [r["unitreq"]] if r.get("unitreq") else [],
                "coloc": "any",
                "work": r["release"] - r["active"],
                "dead_lease": r.get("reason") == LEASE_EXPIRED,
                "obs": {
                    "host": r["host"],
                    "units": [r.get("unit")],
                    "wait": r["active"] - r["reserve"],
                    "idle_held": 0.0,
                    "attempts": 1,
                    "start": r["active"],
                },
            }
        )

    # --- gangs: group members into attempts --------------------------------
    attempts: list[list[dict]] = []
    open_by_key: dict[tuple, list[dict]] = {}
    for r in gang_rows:
        key = (r["owner"], r["host"])
        cur = open_by_key.get(key)
        if cur and r["reserve"] - cur[0]["reserve"] <= GANG_WINDOW_S:
            cur.append(r)
        else:
            cur = [r]
            open_by_key[key] = cur
            attempts.append(cur)

    def attempt_info(a: list[dict]) -> dict:
        acts = [m.get("active") for m in a]
        rels = [m.get("release") for m in a]
        ok = (
            all(m.get("wasActive") for m in a)
            and all(x is not None for x in acts + rels)
            and all(m.get("reason") != "cancelled by holder" for m in a)
        )
        if ok:
            last_in, first_out = max(acts), min(rels)
            ok = first_out > last_in
        end = max((x for x in rels if x is not None), default=a[0]["reserve"])
        idle = 0.0
        if ok:
            idle = sum(last_in - x for x in acts)
        else:
            idle = sum((m["release"] - m["active"]) for m in a if m.get("wasActive") and m.get("active") and m.get("release"))
        return {"ok": ok, "end": end, "idle": idle, "acts": acts, "rels": rels}

    # chain attempts of one owner: failed attempt -> next attempt within RETRY_LINK_S
    by_owner: dict[str, list[list[dict]]] = defaultdict(list)
    for a in attempts:
        by_owner[a[0]["owner"]].append(a)
    gang_jobs = 0
    for owner, alist in by_owner.items():
        alist.sort(key=lambda a: a[0]["reserve"])
        chain: list[tuple[list[dict], dict]] = []

        def flush(chain):
            nonlocal gang_jobs
            if not chain:
                return
            a_last, info_last = chain[-1]
            first = chain[0][0]
            idle_all = sum(i["idle"] for _, i in chain)
            if not info_last["ok"]:
                dropped["gang_never_gathered"] += 1
                dropped["gang_never_gathered_idle_s"] += idle_all
                return
            n = len(a_last)
            pins = [m["unitreq"] for m in a_last if m.get("unitreq")]
            last_in, first_out = max(info_last["acts"]), min(info_last["rels"])
            gang_jobs += 1
            jobs.append(
                {
                    "id": "g-" + first[0]["id"],
                    "owner": owner,
                    "prio": first[0].get("cls") or "pr-ci",
                    "arrival": first[0]["reserve"],
                    "n": n,
                    "type": a_last[0].get("type") or "esp32c6",
                    "caps": norm_caps(a_last[0].get("caps")),
                    "pins": sorted(pins),
                    "coloc": "rig" if n > 1 else "any",
                    "work": first_out - last_in,
                    "dead_lease": False,
                    "obs": {
                        "host": a_last[0]["host"],
                        "units": [m.get("unit") for m in a_last],
                        "wait": last_in - first[0]["reserve"],
                        "idle_held": idle_all,
                        "attempts": len(chain),
                        "start": last_in,
                    },
                }
            )

        for a in alist:
            info = attempt_info(a)
            if chain and (chain[-1][1]["ok"] or a[0]["reserve"] - chain[-1][1]["end"] > RETRY_LINK_S):
                flush(chain)
                chain = []
            chain.append((a, info))
        flush(chain)

    jobs.sort(key=lambda j: (j["arrival"], j["id"]))
    t0 = min(j["arrival"] for j in jobs)
    t1 = max(j["obs"]["start"] + j["work"] for j in jobs)
    return {
        "t0": t0,
        "t1": t1,
        "jobs": jobs,
        "dropped": dict(dropped),
        "gang_attempts": len(attempts),
        "gang_jobs": gang_jobs,
    }


def main() -> None:
    resv = json.load(open(sys.argv[1]))
    out = build(resv)
    json.dump(out, sys.stdout)
    print(
        f"{len(out['jobs'])} jobs ({out['gang_jobs']} gangs from {out['gang_attempts']} attempts); dropped {out['dropped']}",
        file=sys.stderr,
    )


if __name__ == "__main__":
    main()
