"""Unit tests for the schedsim policies on tiny hand-made traces.

Run: python3 -m unittest tools/schedsim/test_sim.py  (stdlib only)
"""

import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(__file__))

import sim  # noqa: E402
import trace as trace_mod  # noqa: E402


def unit(name, host, caps=(), domain=None):
    return {"name": name, "host": host, "type": "esp32c6", "caps": ["flash", *caps], "domains": [domain or f"ap:{host}"]}


FLEET = {
    "domains": {"ap:a": {"kind": "rf"}, "ap:b": {"kind": "rf"}},
    "units": [unit("a1", "a"), unit("a2", "a"), unit("a3", "a", ["logic-analyzer-led-strip"]), unit("b1", "b"), unit("b2", "b")],
}


def job(i, t, work, n=1, caps=(), owner=None, prio="pr-ci"):
    return {"id": f"j{i}", "owner": owner or f"o{i}", "prio": prio, "arrival": float(t), "n": n, "type": "esp32c6",
            "caps": list(caps), "pins": [], "coloc": "rig" if n > 1 else "any", "work": float(work), "dead_lease": False,
            "obs": {"wait": 0, "idle_held": 0, "attempts": 1, "start": float(t)}}


def run(jobs, policy, **kw):
    attrs = kw.pop("attrs", {})
    s = sim.Sim({"t0": 0.0, "t1": 1e6, "jobs": jobs}, FLEET, policy, **kw)
    s.live = {}
    for k, v in attrs.items():
        setattr(s, k, v)
    s.run()
    return s, {j["id"]: j for j in s.jobs}


class GangTests(unittest.TestCase):
    def stream(self):
        # A 3-unit gang arrives while single jobs keep arriving every 50 s, each
        # holding a board for 120 s: there are never 3 free boards on rig a at once
        # unless someone holds them back.
        jobs = [job(0, 0, 120), job(1, 0, 120), job(2, 0, 120), job(3, 10, 300, n=3, owner="mesh")]
        jobs += [job(10 + k, 20 + 50 * k, 120) for k in range(60)]
        return jobs

    def test_atomic_never_idles_but_greedy_starves_the_gang(self):
        s, js = run(self.stream(), "atomic")
        self.assertEqual(sum(b - a for (_, a, b, _, k) in s.intervals if k == "idle"), 0)
        self.assertGreater(js["j3"]["start"] - js["j3"]["arrival"], 1500)

    def test_plan_bounds_the_gang_wait(self):
        s, js = run(self.stream(), "plan")
        self.assertLess(js["j3"]["start"] - js["j3"]["arrival"], 400)
        units = js["j3"]["units"]
        self.assertEqual(len(set(units)), 3)
        self.assertEqual({u[0] for u in units}, {"a"}, "a gang stays inside one colocation domain")

    def test_today_holds_boards_idle_while_gathering(self):
        s, js = run(self.stream(), "today")
        self.assertGreater(sum(b - a for (_, a, b, _, k) in s.intervals if k == "idle"), 0)

    def test_gang_too_big_for_any_domain_never_starts(self):
        s, js = run([job(0, 0, 60, n=4)], "plan")
        self.assertIsNone(js["j0"]["start"])


class UnservableTests(unittest.TestCase):
    def test_unservable_jobs_never_queue_and_the_run_ends(self):
        # A pin to a board that left the fleet (caprec, 12-14: c6-cb1264) used to
        # loop plan-fed forever: the job stayed queued and "migrate" re-pushed itself.
        gone = dict(job(1, 5, 60), pins=["c6-gone"])
        big = job(2, 6, 60, n=4)  # no AP domain has 4 boards
        for policy in ("today", "atomic", "plan", "plan-fed"):
            with self.subTest(policy=policy):
                s, js = run([job(0, 0, 60), gone, big, job(3, 10, 60)], policy)
                self.assertTrue(js["j1"].get("unservable") and js["j2"].get("unservable"))
                self.assertIsNone(js["j1"]["start"])
                self.assertIsNotNone(js["j3"]["start"], "servable work still runs")
                m = s.metrics(0.0)
                self.assertEqual((m["unservable"], m["unstarted"], m["jobs"]), (2, 0, 2))


class ScarceTests(unittest.TestCase):
    def test_scarce_first_keeps_the_analyzer_for_analyzer_work(self):
        # Every board but the analyzer one (a3) is busy when a plain job and an
        # analyzer job arrive together, the plain one first. The daemon sees the
        # plain reserve alone; with scarce_always it still waits for b (free at
        # t=100, inside the 300 s penalty) instead of taking a3.
        jobs = [job(0, 0, 1000), job(1, 0, 1000), job(2, 0, 100), job(3, 0, 100)]
        jobs += [job(4, 5, 600), job(5, 5, 300, caps=["logic-analyzer-led-strip"])]
        s, js = run(jobs, "plan", oracle=True, attrs={"scarce_first": True, "scarce_always": True})
        self.assertEqual(js["j5"]["start"], 5.0)
        self.assertEqual(js["j5"]["units"], ["a3"])
        self.assertEqual(js["j4"]["start"], 100.0)

    def test_without_scarce_always_the_first_arrival_takes_the_analyzer(self):
        jobs = [job(0, 0, 1000), job(1, 0, 1000), job(2, 0, 100), job(3, 0, 100)]
        jobs += [job(4, 5, 600), job(5, 5, 300, caps=["logic-analyzer-led-strip"])]
        s, js = run(jobs, "plan", oracle=True, attrs={"scarce_first": True})
        self.assertEqual(js["j4"]["units"], ["a3"])
        self.assertEqual(js["j5"]["start"], 605.0)


class EstimatorTests(unittest.TestCase):
    def test_p75_per_key_then_shape(self):
        e = sim.Estimator()
        j = job(0, 0, 100, owner="x")
        self.assertEqual(e.est(j), sim.DEFAULT_EST)
        for w in (100, 200, 300, 400):
            jj = dict(j, work=w)
            e.done(jj)
        self.assertAlmostEqual(e.est(j), 325.0)
        other = job(1, 0, 5, owner="y")  # same shape, new owner: shape history
        self.assertAlmostEqual(e.est(other), 325.0)


class TraceTests(unittest.TestCase):
    def test_gang_attempts_chain_into_one_job(self):
        r = lambda i, t, a, rel, reason="released by holder", wa=True: {  # noqa: E731
            "id": f"{i:016x}", "host": "h", "owner": "mesh_x", "cls": "pr-ci", "caps": "", "type": "esp32c6", "unitreq": "",
            "reserve": t, "active": a, "unit": f"u{i}", "release": rel, "reason": reason, "wasActive": wa}
        resv = [
            # attempt 1: one member active, the other never: abandoned after 900 s
            r(1, 0, 10, 910, "cancelled by holder"), {**r(2, 0, None, 910, "cancelled by holder", False), "active": None},
            # attempt 2 after back-off: both active, work 100-400
            r(3, 1000, 1050, 400 + 1000), r(4, 1000, 1100, 405 + 1000),
        ]
        out = trace_mod.build(resv)
        g = [j for j in out["jobs"] if j["n"] == 2]
        self.assertEqual(len(g), 1)
        self.assertEqual(g[0]["arrival"], 0)
        self.assertEqual(g[0]["work"], 1400 - 1100)
        self.assertEqual(g[0]["obs"]["attempts"], 2)
        self.assertEqual(g[0]["obs"]["idle_held"], 900 + 50)


if __name__ == "__main__":
    unittest.main()
