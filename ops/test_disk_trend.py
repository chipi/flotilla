"""python3 ops/test_disk_trend.py: metric-monitor@3 (RFC-0018 §6 step 1): the rate trigger, the floor, unknown on no data or too few points,
hysteresis, the monitor's report, and the replay script on a synthetic history."""
import contextlib
import io
import json
import os
import random
import shutil
import sys
import tempfile
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
sys.path.insert(0, os.path.join(os.path.dirname(HERE), "runtime"))
import common  # noqa: E402
import disk_trend  # noqa: E402
import metric_monitor_v3 as mm  # noqa: E402
import replay_metric_monitor as replay  # noqa: E402

GB = 10 ** 9
SIZE = 1000 * GB
STEP = 600
HOUR = 3600
DAY = 86400
ENV = {"MONITOR_METRIC": "node_filesystem_avail_bytes", "MONITOR_SIZE_METRIC": "node_filesystem_size_bytes",
       "MONITOR_GROUP_BY": "instance,mountpoint", "MONITOR_EXCLUDE": '{"fstype":"tmpfs|overlay"}', "MONITOR_STEP": "10m"}
P = disk_trend.Params(window=DAY, horizon=72 * HOUR, floor=0.10, clear_after=2, step=STEP)


def labels(instance="host-a", mountpoint="/"):
    return {"instance": instance, "mountpoint": mountpoint}


def series(hours, free_at, end=0, step=STEP):
    """[(t, free, size)] for the `hours` before `end`, one per step, free_at(hours since the start) in GB."""
    n = int(hours * HOUR / step)
    return [(end - (n - i) * step, free_at(i * step / HOUR) * GB, SIZE) for i in range(1, n + 1)]


def steps_to(end, hours=24):
    return [end - i * STEP for i in range(int(hours * HOUR / STEP), -1, -1)]


def last(points, p=P, end=0, hours=24):
    return disk_trend.replay(points, steps_to(end, hours), p)[-1]


class Rate(unittest.TestCase):
    def test_a_steady_shrink_opens_on_the_rate_with_the_time_to_full(self):
        # 600 GB free losing 10 GB an hour: full in 60h, under the 72h horizon, and 60% free so the floor is not it
        c = last(series(24, lambda h: 800 - 10 * h))
        r = c.reading
        self.assertEqual((c.reported, r.status, r.trigger), (True, "trigger", "rate"))
        self.assertAlmostEqual(r.rate_per_day, -240 * GB, delta=GB)
        self.assertAlmostEqual(r.ttf_hours, 56, delta=0.5)      # 560 GB left at the end of the 24h
        self.assertAlmostEqual(r.ratio, 0.56, places=3)
        self.assertEqual((r.free, r.size), (560 * GB, SIZE))

    def test_a_shrink_slower_than_the_horizon_does_not_open_but_carries_its_time_to_full(self):
        r = last(series(24, lambda h: 800 - 5 * h)).reading     # 680 GB at 5 GB/h: 136h
        self.assertEqual(r.status, "clear")
        self.assertAlmostEqual(r.ttf_hours, 136, delta=1)

    def test_flat_and_growing_have_no_time_to_full(self):
        for name, f in (("flat", lambda h: 500), ("growing", lambda h: 400 + 5 * h)):
            c = last(series(24, f))
            self.assertEqual((c.reported, c.reading.status, c.reading.ttf_hours), (False, "clear", None), name)
        self.assertGreater(last(series(24, lambda h: 400 + 5 * h)).reading.rate_per_day, 0)

    def test_the_floor_opens_whatever_the_trend(self):
        for name, f in (("flat", lambda h: 80), ("growing", lambda h: 60 + h)):
            r = last(series(24, f)).reading
            self.assertEqual((r.status, r.trigger), ("trigger", "floor"), name)
        r = last(series(24, lambda h: 400 - 10 * h)).reading     # also shrinking, but not below 10%
        self.assertEqual(r.trigger, "rate")

    def test_exactly_the_floor_is_not_below_it(self):
        self.assertEqual(last(series(24, lambda h: 100)).reading.status, "clear")

    def test_the_floor_needs_no_fit(self):
        pts = series(1, lambda h: 50)                             # 6 points, a tenth of a window: no fit, but a low reading is a reading
        self.assertEqual(last(pts).reading.trigger, "floor")

    def test_noise_does_not_open_a_flat_disk_and_does_not_hide_a_shrinking_one(self):
        rnd = random.Random(7)
        noise = [rnd.uniform(-20, 20) for _ in range(200)]
        flat = last(series(24, lambda h: 500 + noise[int(h * 6)]))
        self.assertFalse(flat.reported, flat.reading)
        shrink = last(series(24, lambda h: 800 - 10 * h + noise[int(h * 6)]))
        self.assertEqual(shrink.reading.trigger, "rate")
        self.assertAlmostEqual(shrink.reading.rate_per_day, -240 * GB, delta=15 * GB)

    def test_a_cleanup_that_frees_space_ends_the_case(self):
        pts = series(24, lambda h: 400 - 10 * h) + [(t + 24 * HOUR, 700 * GB, SIZE) for t, _, _ in series(24, lambda h: 0)]
        cases = disk_trend.replay(pts, steps_to(24 * HOUR, 48), P)
        self.assertTrue(any(c.reported for c in cases))
        self.assertFalse(cases[-1].reported)


class Unknown(unittest.TestCase):
    def test_no_data_now_never_opens_a_case(self):
        pts = series(24, lambda h: 400 - 1 * h)                  # a healthy disk that stops reporting
        end = 6 * HOUR
        cases = disk_trend.replay(pts, steps_to(end, 6), P)
        self.assertEqual(cases[-1].reading.status, "unknown")
        self.assertFalse(any(c.reported for c in cases))

    def test_an_open_case_stays_open_when_the_series_vanishes(self):
        pts = series(24, lambda h: 800 - 10 * h)
        cases = disk_trend.replay(pts, steps_to(12 * HOUR, 36), P)
        self.assertTrue(cases[23 * 6].reported)                  # open while it reported
        for c in cases[-70:]:                                    # 12 hours dark, far more than clear_after readings
            self.assertEqual(c.reading.status, "unknown")
            self.assertTrue(c.reported)
        # and what it carries is the last reading, not a guess
        self.assertEqual(cases[-1].last.trigger, "rate")
        self.assertEqual(cases[-1].last.t, 0)

    def test_unknown_is_never_clear_not_even_after_many_steps(self):
        pts = series(24, lambda h: 800 - 10 * h)
        cases = disk_trend.replay(pts, steps_to(3 * DAY, 96), P)
        self.assertTrue(cases[-1].reported)
        self.assertEqual(cases[-1].clear_run, 0)

    def test_too_few_points_is_unknown_and_states_the_minimum(self):
        # a disk new to the monitor: 11 readings, one short of the minimum
        pts = series(11 * STEP / HOUR, lambda h: 800 - 10 * h)
        r = last(pts, hours=2).reading
        self.assertEqual(len(pts), 11)
        self.assertEqual(r.status, "unknown")
        self.assertIn(str(disk_trend.MIN_POINTS), r.why)

    def test_enough_points_but_not_half_the_window_is_unknown(self):
        step = 60                                                # 60 points in a quarter hour: a burst, not a trend
        pts = series(1, lambda h: 800 - 10 * h, step=step)
        steps = [pts[-1][0]]
        self.assertEqual(disk_trend.replay(pts, steps, P)[-1].reading.status, "unknown")

    def test_half_a_window_of_points_is_enough_to_fit(self):
        pts = series(24, lambda h: 800 - 10 * h)[-(12 * 6 + 1):]
        self.assertEqual(last(pts).reading.status, "trigger")

    def test_too_few_points_leaves_an_open_case_open(self):
        pts = series(24, lambda h: 800 - 10 * h)
        # the series returns after 25h with a single reading: the window then holds one point, too few to fit
        cases = disk_trend.replay(pts + [(25 * HOUR, 300 * GB, SIZE)], steps_to(25 * HOUR, 26), P)
        self.assertTrue(cases[6].reported)
        self.assertEqual(cases[-1].reading.status, "unknown")
        self.assertTrue(cases[-1].reported)

    def test_unknown_breaks_the_run_of_clear_readings(self):
        # 15 low readings, then healthy ones with the 17th missing: clear, unknown, clear is not two in a row
        times = [i * 300 for i in range(25)]
        pts = [(t, (50 if i < 15 else 500) * GB, SIZE) for i, t in enumerate(times) if i != 16]
        p = disk_trend.Params(window=2 * HOUR, horizon=72 * HOUR, floor=0.10, clear_after=2, step=300)
        cases = disk_trend.replay(pts, times, p)
        self.assertEqual(cases[16].reading.status, "unknown")
        self.assertEqual([c.reported for c in cases[15:20]], [True, True, True, False, False])


class Hysteresis(unittest.TestCase):
    def test_clear_after_clear_readings_in_a_row_close_the_case(self):
        # an hour of 5-minute readings holds the 12 a fit needs: 15 low readings, then 15 healthy ones
        times = [i * 300 for i in range(30)]
        pts = [(t, (50 if i < 15 else 500) * GB, SIZE) for i, t in enumerate(times)]
        p = disk_trend.Params(window=HOUR, horizon=72 * HOUR, floor=0.10, clear_after=3, step=300)
        cases = disk_trend.replay(pts, times, p)
        self.assertEqual([c.reported for c in cases[14:19]], [True, True, True, False, False])
        self.assertEqual([c.held for c in cases[15:18]], [True, True, False])


def piecewise(start_gb, legs, step=300):
    """[(t, free, size)] of legs [(hours, gb_per_hour)] (negative shrinks) from start_gb, one point per step."""
    pts, free, t = [], start_gb, 0
    for hours, rate in legs:
        for _ in range(int(hours * HOUR / step)):
            t += step
            free += rate * step / HOUR
            pts.append((t, free * GB, SIZE))
    return pts


def trend(**over):
    base = dict(window=HOUR, horizon=10 * HOUR, floor=0.10, clear_after=2, step=300)
    return disk_trend.Params(**dict(base, **over))


def run_pts(pts, p):
    return disk_trend.replay(pts, [x[0] for x in pts], p)


class Bands(unittest.TestCase):
    """The hysteresis: the rate trigger opens after open_after readings and clears only past clear_factor x horizon, and the floor
    clears only at floor_clear, so a series on the boundary is one case and not a flap."""

    def test_the_rate_trigger_waits_for_open_after_readings_in_a_row(self):
        pts = piecewise(400, [(3, -50)])                         # 8h to full from the start: under the 10h horizon
        for n in (1, 3, 5):
            cases = run_pts(pts, trend(open_after=n))
            first = next(i for i, c in enumerate(cases) if c.reading.status == "trigger")
            opened = next(i for i, c in enumerate(cases) if c.reported)
            self.assertEqual(opened - first, n - 1, n)

    def test_a_dip_under_the_horizon_shorter_than_open_after_never_opens(self):
        # a burst of steep shrink inside an otherwise gentle trend: the fit reads under the horizon for a few readings, then recovers
        pts = piecewise(600, [(3, -2), (0.5, -150), (3, -2)])
        p = trend(window=3 * HOUR, horizon=24 * HOUR, open_after=1)
        raw = [c.reading.status == "trigger" for c in run_pts(pts, p)]
        longest = max(len(s) for s in "".join("x" if r else " " for r in raw).split(" "))
        self.assertGreater(longest, 0)
        p = trend(window=3 * HOUR, horizon=24 * HOUR, open_after=longest + 1)
        self.assertFalse(any(c.reported for c in run_pts(pts, p)))

    def test_the_floor_opens_at_once_whatever_open_after(self):
        pts = piecewise(90, [(2, 0)])
        cases = run_pts(pts, trend(open_after=50))
        self.assertTrue(cases[0].reported)

    def test_a_reading_between_the_horizon_and_the_clear_factor_keeps_the_case_open(self):
        # 400 GB at 50 GB an hour (8h), then 20 GB an hour from 300 GB (about 13.8h: past the 10h horizon, short of 15h), then 5 an hour
        pts = piecewise(400, [(2, -50), (1.2, -20), (1.5, -5)])
        band_end = int((2 + 1.2) * 12) - 1
        for factor, want in ((1.5, True), (1.0, False)):
            cases = run_pts(pts, trend(clear_factor=factor, open_after=3))
            self.assertTrue(any(c.reported for c in cases[:24]), factor)
            self.assertEqual(cases[band_end].reading.status, "clear")
            self.assertEqual(cases[band_end].reported, want, factor)
        cases = run_pts(pts, trend())
        self.assertTrue(cases[band_end].held)
        self.assertFalse(cases[-1].reported)                     # at 5 an hour the time to full is far past 15h

    def test_a_series_that_stops_shrinking_clears_whatever_the_factor(self):
        pts = piecewise(400, [(2, -50), (3, 0)])
        self.assertFalse(run_pts(pts, trend(clear_factor=10))[-1].reported)

    def test_the_floor_clears_only_at_floor_clear(self):
        pts = [(i * 300, f * GB, SIZE) for i, f in enumerate([90] * 15 + [110] * 15 + [130] * 15)]
        p = trend(floor_clear=0.12)
        cases = run_pts(pts, p)
        self.assertTrue(cases[0].reported)
        self.assertTrue(cases[29].reported)                      # 11%: above the floor, under floor_clear
        self.assertTrue(cases[29].held)
        self.assertFalse(cases[-1].reported)                     # 13%

    def test_floor_clear_defaults_to_two_points_above_the_floor(self):
        self.assertAlmostEqual(trend().floor_clear, 0.12)
        self.assertAlmostEqual(trend(floor=0.5).floor_clear, 0.52)

    def test_a_flap_on_the_boundary_is_one_case(self):
        # a shrink that alternates 12 and 9 GB an hour: the time to full wobbles across the 28h horizon
        pts = piecewise(400, [(1, -12), (1, -9)] * 6)

        def transitions(**over):
            r = [c.reported for c in run_pts(pts, trend(horizon=28 * HOUR, window=HOUR, **over))]
            return sum(1 for a, b in zip(r, r[1:]) if a != b)
        self.assertEqual(transitions(), 1)                                   # opens once and stays open
        self.assertGreater(transitions(open_after=1, clear_factor=1.0), 2)   # v3 without the bands flaps


class Merge(unittest.TestCase):
    def test_size_is_carried_forward_and_a_point_without_one_is_dropped(self):
        got = disk_trend.merge_series([(0, 5), (10, 4), (20, 3)], [(5, 100), (15, 200)])
        self.assertEqual(got, [(10, 4, 100), (20, 3, 200)])

    def test_a_size_of_zero_is_no_reading(self):
        self.assertEqual(disk_trend.merge_series([(0, 5)], [(0, 0)]), [])


class Config(unittest.TestCase):
    def cfg(self, **over):
        return mm.parse_config(dict(ENV, **over), kind="disk_low")

    def test_defaults_are_24h_72h_and_ten_percent(self):
        p = self.cfg().trend
        self.assertEqual((p.window, p.horizon, p.floor, p.clear_after, p.step), (DAY, 72 * HOUR, 0.10, 1, STEP))
        self.assertEqual(self.cfg().hold, 7 * DAY)
        self.assertEqual((p.open_after, p.clear_factor), (3, 1.5))
        self.assertAlmostEqual(p.floor_clear, 0.12)
        c = self.cfg(MONITOR_OPEN_AFTER="5", MONITOR_CLEAR_FACTOR="2", MONITOR_FLOOR_CLEAR="0.15").trend
        self.assertEqual((c.open_after, c.clear_factor, c.floor_clear), (5, 2.0, 0.15))

    def test_a_bad_value_is_a_config_error_never_a_query(self):
        for name, over in {"floor 1": {"MONITOR_FLOOR": "1"}, "floor text": {"MONITOR_FLOOR": "low"}, "floor zero": {"MONITOR_FLOOR": "0"},
                           "window text": {"MONITOR_WINDOW": "a day"}, "window seconds": {"MONITOR_WINDOW": "90s"},
                           "window too long": {"MONITOR_WINDOW": "30d"}, "horizon zero": {"MONITOR_HORIZON": "0h"},
                           "hold under the window": {"MONITOR_HOLD": "2h"}, "step too coarse": {"MONITOR_STEP": "30m", "MONITOR_WINDOW": "2h"},
                           "step too fine for the hold": {"MONITOR_STEP": "1m", "MONITOR_HOLD": "30d"},
                           "open_after 0": {"MONITOR_OPEN_AFTER": "0"}, "clear_factor under 1": {"MONITOR_CLEAR_FACTOR": "0.5"},
                           "clear_factor text": {"MONITOR_CLEAR_FACTOR": "big"}, "floor_clear under the floor": {"MONITOR_FLOOR_CLEAR": "0.05"},
                           "floor_clear 1": {"MONITOR_FLOOR_CLEAR": "1"},
                           "group_by without instance": {"MONITOR_GROUP_BY": "mountpoint"}, "clear_after 0": {"MONITOR_CLEAR_AFTER": "0"},
                           "exclude a quote": {"MONITOR_EXCLUDE": '{"fstype": "a\\"b"}'}}.items():
            with self.assertRaises(common.ConfigError, msg=name):
                self.cfg(**over)
        with self.assertRaises(common.ConfigError):
            mm.parse_config(ENV, kind="not a kind")
        with self.assertRaises(common.ConfigError):
            mm.parse_config({k: v for k, v in ENV.items() if k != "MONITOR_METRIC"}, kind="disk_low")


def rows(group_points):
    """(free_rows, size_rows) for [(labels, [(t, free_gb)])]."""
    return ([(lab, [(t, f * GB) for t, f in pts]) for lab, pts in group_points],
            [(lab, [(t, SIZE) for t, _ in pts]) for lab, pts in group_points])


class Run(unittest.TestCase):
    NOW = 10 * DAY

    def go(self, group_points, **over):
        cfg = mm.parse_config(dict(ENV, **over), kind="disk_low")
        free, size = rows(group_points)
        start, steps = mm.grid(self.NOW, cfg)
        return mm.run(cfg, free, size, steps), steps

    def pts(self, f, hours=24, end=None, step=STEP):
        end = self.NOW if end is None else end
        n = int(hours * HOUR / step)
        return [(end - (n - i) * step, f(i * step / HOUR)) for i in range(1, n + 1)]

    def test_the_case_carries_the_numbers_and_the_trigger(self):
        (found, summary), _ = self.go([(labels(), self.pts(lambda h: 800 - 10 * h)), (labels("host-b"), self.pts(lambda h: 500)),
                                       (labels("host-c", "/data"), self.pts(lambda h: 60))])
        self.assertEqual([d["target"] for d in found], ["host:host-c/data", "host:host-a/"])
        c, a = found[0]["data"], found[1]["data"]
        self.assertEqual((c["trigger"], c["time_to_full_hours"], c["held"], c["unknown"]), ("floor", None, False, False))
        self.assertEqual((a["trigger"], a["free_bytes"], a["size_bytes"], a["free_ratio"]), ("rate", 560 * GB, SIZE, 0.56))
        self.assertAlmostEqual(a["rate_bytes_per_day"], -240 * GB, delta=GB)
        self.assertAlmostEqual(a["time_to_full_hours"], 56, delta=0.5)
        self.assertEqual(found[1]["kind"], "disk_low")
        self.assertIn("fills in 56h", found[1]["title"])
        self.assertIn("host-a", found[1]["title"])
        self.assertEqual(summary, [])

    def test_a_group_that_went_dark_stays_reported_as_unknown(self):
        (found, summary), _ = self.go([(labels(), self.pts(lambda h: 800 - 10 * h, end=self.NOW - 3 * HOUR))])
        self.assertEqual(len(found), 1)
        d = found[0]["data"]
        self.assertEqual((d["unknown"], d["trigger"]), (True, "rate"))
        self.assertIn("stopped reporting", found[0]["title"])
        self.assertTrue(any("unknown" in s for s in summary), summary)

    def test_a_group_with_no_data_at_all_is_not_reported(self):
        self.assertEqual(self.go([(labels(), [])])[0][0], [])
        self.assertEqual(self.go([])[0][0], [])

    def test_a_group_dark_for_longer_than_the_hold_is_forgotten(self):
        end = self.NOW - 8 * DAY
        self.assertEqual(self.go([(labels(), self.pts(lambda h: 800 - 10 * h, end=end))])[0][0], [])

    def test_no_more_than_fifty_and_the_fullest_first(self):
        (found, summary), _ = self.go([(labels("h", f"/m{i:02d}"), self.pts(lambda h, i=i: 10 + i)) for i in range(60)])
        self.assertEqual(len(found), 50)
        self.assertEqual(found[0]["target"], "host:h/m00")
        self.assertTrue(any("60" in s and "50" in s for s in summary), summary)


class Main(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.d, True)
        self.plan = os.path.join(self.d, "plan.json")
        self.queries = []

    def test_the_report_is_detections_flotillad_reads_from_two_range_queries(self):
        now = 10 * DAY
        pts = [(now - (144 - i) * STEP, (800 - 10 * (i * STEP / HOUR)) * GB) for i in range(1, 145)]

        def qm(expr, start, end, step, **kw):
            self.queries.append((expr, start, end, step))
            return [(labels(), pts)] if "avail" in expr else [(labels(), [(t, SIZE) for t, _ in pts])]
        env = dict(ENV, VM_URL="http://vm:8428", FLOTILLA_PLAN_FILE=self.plan)
        with mock.patch.dict(os.environ, env, clear=False), mock.patch.object(common, "query_matrix", qm), \
                mock.patch("time.time", return_value=float(now)), contextlib.redirect_stdout(io.StringIO()):
            mm.main(["--kind", "disk_low"])
        with open(self.plan) as f:
            rep = json.load(f)
        self.assertEqual(rep["outcome"], "detections")
        self.assertEqual([d["target"] for d in rep["detections"]], ["host:host-a/"])
        free_expr, size_expr = self.queries[0][0], self.queries[1][0]
        self.assertTrue(free_expr.startswith("min by (instance, mountpoint) (last_over_time(node_filesystem_avail_bytes{"), free_expr)
        self.assertTrue(size_expr.startswith("max by (instance, mountpoint) (last_over_time(node_filesystem_size_bytes{"), size_expr)
        self.assertIn('fstype!~"tmpfs|overlay"', free_expr)
        # window 24h plus hold 7d back, at the step
        self.assertEqual(self.queries[0][1:], (now - 8 * DAY, now, STEP))


def history(group, free_at, hours, size=SIZE, end=None):
    """A query_range answer for one metric: one series, a point per 10 minutes for `hours`."""
    pts = [[i * STEP, str(free_at(i * STEP / HOUR))] for i in range(int(hours * HOUR / STEP) + 1)]
    return {"metric": dict(group), "values": pts}


class Replay(unittest.TestCase):
    """The replay script on a synthetic history of three days: a disk that fills (10 GB an hour from 600 GB), one that is flat, and one
    that fills and then stops reporting."""

    def setUp(self):
        self.d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.d, True)
        avail, size = [], []
        for inst, f, hours in (("fills", lambda h: 600 * GB - 10 * GB * h, 70), ("flat", lambda h: 500 * GB, 70),
                               ("dark", lambda h: 600 * GB - 20 * GB * h, 24)):
            lab = {"instance": inst, "mountpoint": "/", "fstype": "ext4"}
            avail.append(history(dict(lab, __name__="node_filesystem_avail_bytes"), f, hours))
            size.append(history(dict(lab, __name__="node_filesystem_size_bytes"), lambda h: SIZE, hours))
        for name, series_ in (("avail.json", avail), ("size.json", size)):
            with open(os.path.join(self.d, name), "w") as f:
                json.dump({"status": "success", "data": {"resultType": "matrix", "result": series_}}, f)

    def run_it(self, *extra):
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            replay.main([os.path.join(self.d, "avail.json"), os.path.join(self.d, "size.json"), *extra])
        return out.getvalue()

    def section(self, out, name):
        parts = out.split("\n\n")
        return next(p for p in parts if p.startswith(f"{name} /"))

    def test_v3_opens_on_the_rate_long_before_v2_sees_the_threshold(self):
        s = self.section(self.run_it(), "fills")
        self.assertIn("v3  open   rate: full in", s)
        v2_line = next(l for l in s.splitlines() if " v2  open" in l)
        v3_line = next(l for l in s.splitlines() if " v3  open" in l)
        self.assertLess(v3_line.split()[0], v2_line.split()[0])
        self.assertRegex(s, r"v2 open after v3 had been open \d+\.\dh")

    def test_a_flat_disk_opens_nothing(self):
        s = self.section(self.run_it(), "flat")
        self.assertIn("v2 opened 0x", s)
        self.assertIn("v3 opened 0x", s)
        self.assertNotIn("  open", s)

    def test_a_group_that_stops_reporting_clears_in_v2_and_stays_open_in_v3(self):
        s = self.section(self.run_it(), "dark")
        self.assertRegex(s, r"v2  clear")
        self.assertRegex(s, r"v3  unknown \(no data at this step\); case stays open")
        self.assertNotRegex(s, r"v3  clear")

    def test_the_summary_line_counts_both(self):
        out = self.run_it()
        self.assertRegex(out, r"REPLAY SUMMARY v2 opens=\d+ v3 opens=\d+ v2 hours=\d+ v3 hours=\d+ v2 flaps=1 v3 flaps=0")   # the dark group's v2 case is 100 minutes
        self.assertIn("open_after 3 clear_factor 1.5; clear_after 2", out)

    def test_flaps_are_the_cases_that_close_within_two_hours(self):
        self.assertEqual(replay.flaps([False, True, True, False] + [True] * 13 + [False], 600), 1)
        self.assertEqual(replay.flaps([True, True, False], 3600), 0)
        self.assertEqual(replay.flaps([False, True, True], 600), 0)      # still open at the end of the data: not a flap

    def test_it_reads_a_file_by_name_when_the_series_carry_no_metric_name(self):
        for n, key in (("avail.json", "avail"), ("size.json", "size")):
            p = os.path.join(self.d, n)
            with open(p) as f:
                doc = json.load(f)
            for s in doc["data"]["result"]:
                s["metric"].pop("__name__")
            with open(p, "w") as f:
                json.dump(doc, f)
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            replay.main(["--avail-file", os.path.join(self.d, "avail.json"), "--size-file", os.path.join(self.d, "size.json")])
        self.assertIn("v3  open   rate", out.getvalue())

    def test_input_with_no_matching_series_is_refused(self):
        with self.assertRaises(SystemExit):
            self.run_it("--avail-metric", "nope", "--size-metric", "nada")


if __name__ == "__main__":
    unittest.main()
