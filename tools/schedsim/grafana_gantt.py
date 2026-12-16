"""Build the "HITL schedule" Grafana dashboard from simulator output.

The view is a Gantt chart made of Grafana's built-in state-timeline panel (no
plugin; Grafana Cloud's stack has no Gantt panel installed):

  rows  = units, grouped by colocation domain (labelled "<rig> · <unit>")
  bars  = reservations; the bar text is "<shape tag> <owner> #<job>", so the n
          bars of one gang carry the same text and colour and read as one block
  colour= shape: gang x3 purple, gang x2 blue, c6 + analyzer orange, plain c6
          green, pinned teal; IDLE-HELD (a gang member waiting for the rest) red;
          planned (not yet started) bars are a light shade of the shape colour
          with a "plan" prefix, and backfilled planned bars say "fill"
  now   = an annotation at the snapshot instant

Data rides inline in the Infinity datasource (source: inline), one wide frame
per panel: an ISO time column + one string column per unit holding the bar
label from that instant until the next row (null = free).

Usage:
  python3 grafana_gantt.py --fleet fleet.json --today gantt-today.json \
      --plan gantt-plan.json --snapshot snap-plan.json --metrics m1.json m2.json ... \
      --out dashboard.json [--post]

--post uploads it with the Editor token in $GRAFANA_TOKEN_FILE (never printed).
"""

from __future__ import annotations

import argparse
import json
import os
import urllib.request
from datetime import datetime, timezone

INFINITY = {"type": "yesoreyeram-infinity-datasource", "uid": "grafanacloud-infinity"}
URL = os.environ.get("GRAFANA_URL", "https://splanc.grafana.net")

SHAPE_TAG = {"gang x3": "G3", "gang x2": "G2", "gang x2 pinned": "G2p", "c6 + analyzer": "LA", "c6 pinned": "PIN", "c6 x1": "C6", "pi": "PI"}
SHAPE_COLOR = {  # (held, planned)
    "G3": ("purple", "super-light-purple"),
    "G2": ("blue", "super-light-blue"),
    "G2p": ("dark-blue", "light-blue"),
    "LA": ("orange", "super-light-orange"),
    "PIN": ("#3d9a9a", "#a5d6d6"),
    "C6": ("green", "super-light-green"),
    "PI": ("yellow", "super-light-yellow"),
}


def iso(t: float) -> str:
    return datetime.fromtimestamp(t, tz=timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def label(shape: str, owner: str, job: str, kind: str = "work") -> str:
    tag = SHAPE_TAG.get(shape, "C6")
    jid = job.replace("g-", "")[:4]
    if kind == "idle":
        return f"IDLE {tag} {owner} #{jid}"
    if kind == "dead":
        return f"DEAD {owner} #{jid}"
    if kind == "plan":
        return f"plan {tag} {owner} #{jid}"
    if kind == "fill":
        return f"fill {tag} {owner} #{jid}"
    if kind == "eta":
        return f"eta {tag} {owner} #{jid}"
    return f"{tag} {owner} #{jid}"


def unit_rows(fleet: dict) -> list[tuple[str, str]]:
    """(unit, display) in colocation order: by first domain, then name."""
    us = sorted(fleet["units"], key=lambda u: ((u.get("domains") or [u["host"]])[0], u["type"] != "esp32c6", u["name"]))
    return [(u["name"], f"{u['host'].replace('hitl-', '')} · {u['name']}") for u in us]


def wide_frame(intervals: list[tuple[str, float, float, str]], rows: list[tuple[str, str]], lo: float, hi: float) -> list[dict]:
    """intervals: (unit, start, end, label). One row per change instant."""
    times = {lo, hi}
    for u, a, b, _ in intervals:
        times.add(max(lo, min(hi, a)))
        times.add(max(lo, min(hi, b)))
    times = sorted(times)
    by_unit: dict[str, list] = {}
    for u, a, b, lab in intervals:
        by_unit.setdefault(u, []).append((a, b, lab))
    keys = {name: f"u{i}" for i, (name, _) in enumerate(rows)}
    out = []
    for t in times:
        row = {"time": iso(t)}
        for name, _ in rows:
            v = None
            for a, b, lab in by_unit.get(name, ()):
                if a <= t < b:
                    v = lab
                    break
            row[keys[name]] = v
        out.append(row)
    return out


def infinity_target(rows: list[tuple[str, str]], data: list[dict], ref: str = "A") -> dict:
    cols = [{"selector": "time", "text": "time", "type": "timestamp"}]
    cols += [{"selector": f"u{i}", "text": disp, "type": "string"} for i, (_, disp) in enumerate(rows)]
    return {
        "refId": ref,
        "datasource": INFINITY,
        "type": "json",
        "source": "inline",
        "format": "table",
        "parser": "backend",
        "data": json.dumps(data, separators=(",", ":")),
        "root_selector": "",
        "columns": cols,
    }


def mappings() -> list[dict]:
    out = [
        {"type": "regex", "options": {"pattern": "^IDLE.*", "result": {"color": "red", "index": 0}}},
        {"type": "regex", "options": {"pattern": "^DEAD.*", "result": {"color": "dark-red", "index": 1}}},
    ]
    i = 2
    for tag, (held, planned) in SHAPE_COLOR.items():
        out.append({"type": "regex", "options": {"pattern": f"^(plan|fill|eta) {tag} .*", "result": {"color": planned, "index": i}}})
        out.append({"type": "regex", "options": {"pattern": f"^{tag} .*", "result": {"color": held, "index": i + 1}}})
        i += 2
    return out


def timeline_panel(pid: int, title: str, desc: str, target: dict, y: int, h: int) -> dict:
    return {
        "id": pid,
        "type": "state-timeline",
        "title": title,
        "description": desc,
        "datasource": INFINITY,
        "gridPos": {"x": 0, "y": y, "w": 24, "h": h},
        "targets": [target],
        "options": {
            "showValue": "auto",
            "rowHeight": 0.85,
            "mergeValues": True,
            "alignValue": "left",
            "legend": {"showLegend": False},
            "tooltip": {"mode": "single"},
        },
        "fieldConfig": {
            "defaults": {
                "color": {"mode": "fixed", "fixedColor": "transparent"},
                "custom": {"fillOpacity": 85, "lineWidth": 1, "spanNulls": False, "insertNulls": False},
                "mappings": mappings(),
            },
            "overrides": [],
        },
    }


def metrics_table(metric_files: list[str], y: int) -> dict:
    rows = []
    for f in metric_files:
        m = json.load(open(f))
        for shape, v in m["shapes"].items():
            if shape == "pi":
                continue
            rows.append({
                "policy": m["policy"], "shape": shape, "jobs": v["jobs"],
                "wait p50 (min)": round(v["wait_p50"] / 60, 1), "wait p90 (min)": round(v["wait_p90"] / 60, 1),
                "wait p99 (min)": round(v["wait_p99"] / 60, 1), "wait max (min)": round(v["wait_max"] / 60, 1),
                "waits > 1 h": v["over_1h"], "idle-held board-s": round(v["idle_held"]),
            })
    cols = [{"selector": k, "text": k, "type": "number" if k not in ("policy", "shape") else "string"} for k in rows[0]]
    return {
        "id": 20, "type": "table", "title": "Per-shape queue wait, 2026-12-16 journals replayed (minutes)",
        "description": "observed = what the journals recorded; today = the simulator's model of today's daemon + gang client; atomic = D-785 (atomic gangs, greedy, no plan); plan = the proposal (spatiotemporal conservative backfill, scarce-first); plan-fed = the same planner per daemon with quote-based client routing.",
        "datasource": INFINITY, "gridPos": {"x": 0, "y": y, "w": 24, "h": 14},
        "targets": [{"refId": "A", "datasource": INFINITY, "type": "json", "source": "inline", "format": "table", "parser": "backend",
                     "data": json.dumps(rows), "root_selector": "", "columns": cols}],
        "options": {"showHeader": True, "cellHeight": "sm"},
        "transformations": [{"id": "organize", "options": {"indexByName": {k: i for i, k in enumerate(rows[0])}}}],
        "fieldConfig": {"defaults": {}, "overrides": []},
    }


def gantt_intervals(rows_json: list[dict]) -> list[tuple]:
    return [(r["unit"], r["start"], r["end"], label(r["shape"], r["owner"], r["job"], r["kind"])) for r in rows_json]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--fleet", required=True)
    ap.add_argument("--today", required=True)
    ap.add_argument("--plan", required=True)
    ap.add_argument("--snapshot", required=True)
    ap.add_argument("--metrics", nargs="*", default=[])
    ap.add_argument("--window", nargs=2, type=float, required=True)
    ap.add_argument("--out", required=True)
    ap.add_argument("--uid", default="hitl-schedule-sim")
    ap.add_argument("--post", action="store_true")
    a = ap.parse_args()
    fleet = json.load(open(a.fleet))
    rows = unit_rows(fleet)
    lo, hi = a.window
    today = gantt_intervals(json.load(open(a.today)))
    plan = gantt_intervals(json.load(open(a.plan)))
    snap = json.load(open(a.snapshot))
    now = snap["now"]
    # Snapshot view: the proposed replay up to `now`, then the plan.
    snap_iv = [(u, s, min(e, now), lab) for (u, s, e, lab) in plan if s < now]
    for r in snap["running"]:
        for u in r["units"]:
            snap_iv = [x for x in snap_iv if not (x[0] == u and x[2] >= now - 1)]
        for u in r["units"]:
            snap_iv.append((u, r["start"], r["expected_end"], label(r["shape"], r["owner"], r["job"])))
    for p in snap["planned"]:
        for u in p["units"]:
            kind = ("fill" if p["backfilled"] else "plan") if p.get("binding", True) else "eta"
            snap_iv.append((u, p["planned_start"], p["expected_end"], label(p["shape"], p["owner"], p["job"], kind)))

    h = 2 + len(rows)
    legend = (
        "**Rows** are units grouped by colocation domain (rig AP). **Bars** are reservations, labelled `<shape> <test> #<id>`: "
        "a gang's bars share text and colour. **Colours:** purple = 3-DUT gang, blue = 2-DUT gang (dark blue = pinned), "
        "orange = needs the logic analyzer, green = plain single C6, yellow = Pi, **red = IDLE-HELD** (a gang member holding a board "
        "while it waits for the rest). Pale bars prefixed `plan` are planned slots for queued work; `fill` marks a backfilled slot "
        "(a small job placed in a hole that does not delay anything ahead of it); `eta` is a queued job's expected slot that is not yet "
        "binding (it runs greedily until it has waited 30 min, then its slot is reserved). The dashed line is the snapshot's *now*.\n\n"
        "Source: the 2026-12-16 hitl-reserved journals (rig-1/2/4/5) replayed through `hitl-reserve/tools/schedsim` "
        "(design: `docs/design/colocated-scheduling.md`). Simulated, not live."
    )
    dash = {
        "uid": a.uid,
        "title": "HITL schedule — gang bin packing (simulated replay, 2026-12-16)",
        "tags": ["hitl", "scheduler", "simulation"],
        "timezone": "utc",
        "editable": True,
        "time": {"from": iso(lo), "to": iso(hi)},
        "annotations": {"list": [{
            "name": "now (snapshot)", "enable": True, "iconColor": "rgba(255,255,255,0.9)",
            "datasource": {"type": "grafana", "uid": "-- Grafana --"},
            "target": {"type": "tags", "tags": ["hitl-sched-sim-now"], "limit": 10, "matchAny": False},
        }]},
        "panels": [
            {"id": 1, "type": "text", "title": "How to read this", "gridPos": {"x": 0, "y": 0, "w": 24, "h": 5},
             "options": {"mode": "markdown", "content": legend}},
            timeline_panel(2, "TODAY (model): one reservation per DUT, gangs gather for up to 900 s",
                           "Today's daemon + mesh_gang client, replayed. Red = boards held idle by a gang waiting for its last members.",
                           infinity_target(rows, wide_frame(today, rows, lo, hi)), 5, h),
            timeline_panel(3, "PROPOSED: atomic gangs on a time plan (per-daemon, scarce-first, slot reserved after 30 min wait)",
                           "The same arrivals through the proposed planner: no idle holds, gangs start together, small jobs backfill holes.",
                           infinity_target(rows, wide_frame(plan, rows, lo, hi)), 5 + h, h),
            timeline_panel(4, f"PROPOSED plan at {iso(now)[11:16]} UTC: running + planned slots for {len(snap['planned'])} queued reservations",
                           "Left of the now line: what ran. Right: running holds to their expected end, then every queued reservation at its planned slot (pale). 'fill' = backfilled.",
                           infinity_target(rows, wide_frame(snap_iv, rows, lo, hi)), 5 + 2 * h, h),
        ],
        "schemaVersion": 39,
    }
    if a.metrics:
        dash["panels"].append(metrics_table(a.metrics, 5 + 3 * h))
    json.dump(dash, open(a.out, "w"), indent=1)
    print(f"wrote {a.out} ({os.path.getsize(a.out)} bytes)")
    if a.post:
        tok = open(os.environ.get("GRAFANA_TOKEN_FILE", "/workspace/credentials/grafana_local.token")).read().strip()

        def api(method, path, body=None):
            req = urllib.request.Request(URL + path, method=method, data=json.dumps(body).encode() if body is not None else None,
                                         headers={"Authorization": "Bearer " + tok, "Content-Type": "application/json"})
            with urllib.request.urlopen(req, timeout=60) as r:
                return json.loads(r.read() or b"{}")

        res = api("POST", "/api/dashboards/db", {"dashboard": dash, "overwrite": True, "folderUid": os.environ.get("GRAFANA_FOLDER_UID", ""),
                                                 "message": "schedsim replay"})
        print("posted:", res.get("url"))
        # The now line: one annotation, replaced on every post.
        for old in api("GET", f"/api/annotations?tags=hitl-sched-sim-now&limit=50"):
            api("DELETE", f"/api/annotations/{old['id']}")
        api("POST", "/api/annotations", {"time": int(now * 1000), "tags": ["hitl-sched-sim-now"], "text": "snapshot now: plan computed here"})


if __name__ == "__main__":
    main()
