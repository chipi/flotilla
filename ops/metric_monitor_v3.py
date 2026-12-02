"""ops/metric-monitor-v3 (block metric-monitor@3, RFC-0018 §6 step 1): the code-only monitor of a filesystem's free bytes. It reports one
detection for each group of labels that is filling or nearly full, and plans nothing and reaches nothing. flotillad opens the case (keyed
by kind and target) and clears it when a run no longer reports the group.

  rate     free bytes fitted linearly over `window`; the group is reported when free / -slope, the projected time to full, is under
           `horizon`. A series that is flat or growing has no time to full
  floor    the group is also reported when its free ratio is below `floor`, whatever the trend
  unknown  a group with no data at a step, or too few points to fit (disk_trend.MIN_POINTS spanning half the window), is neither
           opened nor cleared there: an open case stays open, and a group that went dark stays reported until `hold` has passed since
           its last trigger. Unknown is never read as clear (v2 reads a vanished series as clear)
  step     a one-off drop in free bytes (a large file written in one step) reads as a steep trend until it leaves the window: it opens a
           rate case, and the case closes about a window later. Its trigger is rate and its numbers are the fit's, so the case says rate
           and not floor; nothing in the numbers tells it from a disk filling steadily at that pace
  bands    a series riding the boundary is one case, not a flap. The rate trigger opens after `open_after` readings in a row under the
           horizon (the floor opens at once), and an open case clears only on readings that are not shrinking or whose time to full is
           over clear_factor x horizon, and whose free ratio is at least floor_clear (default floor + 0.02). A reading in between keeps
           the case open and breaks the run of clear ones
  clear_after  as v2: this many such clear readings in a row before a case clears, and an unknown reading breaks the run

The monitor keeps no state: it replays the group's history (window + hold, one reading per step) and reports where the replay ends.
The case carries free_bytes, size_bytes, free_ratio, rate_bytes_per_day (signed), time_to_full_hours (null when not shrinking) and
trigger (rate | floor); while the group is dark they are its last reading's, with last_reading_at.

Environment (the block's params, set on the run's command by the generator):
  MONITOR_METRIC, MONITOR_SIZE_METRIC, MONITOR_GROUP_BY (a, b), MONITOR_EXCLUDE (a JSON object, validated here), MONITOR_CLEAR_AFTER
  (default 1), MONITOR_STEP (default 10m: the step's `every`), MONITOR_WINDOW (default 24h), MONITOR_HORIZON (default 72h),
  MONITOR_FLOOR (default 0.10), MONITOR_OPEN_AFTER (default 3), MONITOR_CLEAR_FACTOR (default 1.5), MONITOR_FLOOR_CLEAR
  (default floor + 0.02), MONITOR_HOLD (default 7d), VM_URL, FLOTILLA_PLAN_FILE. --kind is the flow's case kind.
"""
import json
import os
import re
import sys
import time
from dataclasses import dataclass, field

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import common  # noqa: E402
import disk_trend  # noqa: E402
import free_ratio  # noqa: E402
import metric_monitor as v2  # noqa: E402

DURATION_RE = re.compile(r"^([1-9][0-9]{0,3})([mhd])\Z")
UNITS = {"m": 60, "h": 3600, "d": 86400}
NUMBER_RE = re.compile(r"[0-9]{1,2}(\.[0-9]{1,3})?")      # matched with fullmatch: a `$` would let a trailing newline through
# The bound on cost_of(), set from a measurement (2026-12-02, one core of the dev machine, Python 3.14, 50 groups with a full history, so the
# evaluation alone; the two range queries and the JSON they come back in take more on top, and the block's timeout is 1m):
#   step window hold     cost     seconds
#   10m  24h    7d     165888      1.2    (the defaults)
#   10m  24h   30d     642816      4.9
#   5m   24h   14d    1244160      8.4
#   10m  7d     7d    2032128      7.5
#   5m   3d     7d    2488320     10.8
#   1m   24h    2d    6220800     25.8
#   10m  7d    30d    5370624     29.8
# about 5.5 to 7 microseconds a unit, linear. 2,000,000 is about 12s here: room for a worker twice as slow, and for the queries.
MAX_COST = 2_000_000
MAX_STEPS = 5000  # a replay of hold / step readings per group


@dataclass
class Config:
    kind: str
    metric: str
    size_metric: str
    group_by: list
    exclude: dict = field(default_factory=dict)
    trend: disk_trend.Params = None
    hold: int = 7 * 86400


def cost_of(window, hold, step):
    """The points one group's evaluation touches: a fit over window / step points at each of hold / step steps, and the history read
    is (window + hold) / step points. The product is the measure the bound below is set on."""
    return (window // step) * ((window + hold) // step)


def cost(cfg):
    return cost_of(cfg.trend.window, cfg.hold, cfg.trend.step)


def duration(environ, name, default, lo, hi):
    raw = (environ.get(name) or default).strip()
    m = DURATION_RE.match(raw)
    if not m:
        raise common.ConfigError(f"{name} is a duration such as 24h (m, h or d), not {raw[:20]!r}")
    secs = int(m.group(1)) * UNITS[m.group(2)]
    if not lo <= secs <= hi:
        raise common.ConfigError(f"{name} is from {lo // 3600}h to {hi // 86400}d, not {raw}")
    return secs


def parse_config(environ, kind):
    """The run's configuration from its environment, or ConfigError: nothing here ever reaches a query unchecked."""
    def need(name):
        v = (environ.get(name) or "").strip()
        if not v:
            raise common.ConfigError(f"{name} is not set")
        return v
    if not v2.KIND_RE.fullmatch(kind or ""):
        raise common.ConfigError(f"--kind {str(kind)[:40]!r} is not a case kind")
    metrics = []
    for n in ("MONITOR_METRIC", "MONITOR_SIZE_METRIC"):
        v = need(n)
        if not free_ratio.METRIC_RE.match(v):
            raise common.ConfigError(f"{n} {v[:40]!r} is not a metric name")
        metrics.append(v)
    group_by = [g.strip() for g in need("MONITOR_GROUP_BY").split(",")]
    if not all(free_ratio.LABEL_RE.match(g) for g in group_by) or group_by[0] != "instance" or len(set(group_by)) != len(group_by):
        raise common.ConfigError("MONITOR_GROUP_BY is distinct label names, instance first (the case's host)")
    exclude = {}
    if (environ.get("MONITOR_EXCLUDE") or "").strip():
        try:
            exclude = json.loads(environ["MONITOR_EXCLUDE"])
        except ValueError as e:
            raise common.ConfigError(f"MONITOR_EXCLUDE is not JSON: {e}")
        free_ratio.check_exclude(exclude)
    clear_after = (environ.get("MONITOR_CLEAR_AFTER") or "1").strip()
    if not clear_after.isdigit() or not 1 <= int(clear_after) <= v2.MAX_CLEAR_AFTER:
        raise common.ConfigError(f"MONITOR_CLEAR_AFTER is a count from 1 to {v2.MAX_CLEAR_AFTER}, not {clear_after[:20]!r}")
    m = v2.STEP_RE.match((environ.get("MONITOR_STEP") or "10m").strip())
    if not m:
        raise common.ConfigError("MONITOR_STEP is seconds or minutes such as 10m")
    step = int(m.group(1)) * {"s": 1, "m": 60}[m.group(2)]
    floor = (environ.get("MONITOR_FLOOR") or "0.10").strip()
    if not free_ratio.FRACTION_RE.match(floor) or not 0 < float(floor) < 1:
        raise common.ConfigError(f"MONITOR_FLOOR is a fraction above 0 and below 1, such as 0.10, not {floor[:20]!r}")
    open_after = (environ.get("MONITOR_OPEN_AFTER") or "3").strip()
    if not open_after.isdigit() or not 1 <= int(open_after) <= v2.MAX_CLEAR_AFTER:
        raise common.ConfigError(f"MONITOR_OPEN_AFTER is a count from 1 to {v2.MAX_CLEAR_AFTER}, not {open_after[:20]!r}")
    factor = (environ.get("MONITOR_CLEAR_FACTOR") or "1.5").strip()
    if not NUMBER_RE.fullmatch(factor) or not 1 <= float(factor) <= 10:
        raise common.ConfigError(f"MONITOR_CLEAR_FACTOR is a number from 1 to 10, such as 1.5, not {factor[:20]!r}")
    floor_clear = (environ.get("MONITOR_FLOOR_CLEAR") or "").strip()
    if floor_clear and (not free_ratio.FRACTION_RE.match(floor_clear) or not float(floor) <= float(floor_clear) < 1):
        raise common.ConfigError(f"MONITOR_FLOOR_CLEAR is a fraction from the floor up to 1, such as 0.12, not {floor_clear[:20]!r}")
    window = duration(environ, "MONITOR_WINDOW", "24h", 3600, 7 * 86400)
    horizon = duration(environ, "MONITOR_HORIZON", "72h", 3600, 30 * 86400)
    hold = duration(environ, "MONITOR_HOLD", "7d", window, 30 * 86400)
    if hold // step > MAX_STEPS or window // step < disk_trend.MIN_POINTS:
        raise common.ConfigError(f"MONITOR_STEP {step}s fits fewer than {disk_trend.MIN_POINTS} readings in the window or more than "
                                 f"{MAX_STEPS} in the hold")
    if cost_of(window, hold, step) > MAX_COST:
        raise common.ConfigError(f"MONITOR_WINDOW {window // 3600}h, MONITOR_HOLD {hold // 3600}h at a {step}s step is too much to evaluate "
                                 f"for 50 groups inside the run's timeout (cost {cost_of(window, hold, step)}, at most {MAX_COST}): "
                                 f"widen the step or shorten the window or the hold")
    return Config(kind=kind, metric=metrics[0], size_metric=metrics[1], group_by=group_by, exclude=exclude, hold=hold,
                  trend=disk_trend.Params(window=window, horizon=horizon, floor=float(floor), clear_after=int(clear_after), step=step,
                                         open_after=int(open_after), clear_factor=float(factor),
                                         floor_clear=float(floor_clear) if floor_clear else None))


def group_key(cfg, labels):
    return tuple(labels.get(g, "") for g in cfg.group_by)


def size_text(n):
    n = abs(n)
    for unit in ("B", "KiB", "MiB", "GiB", "TiB"):
        if n < 1024 or unit == "TiB":
            return f"{n:.0f} {unit}" if unit == "B" else f"{n:.1f} {unit}"
        n /= 1024


def duration_text(hours):
    return f"{hours:.0f}h" if hours < 72 else f"{hours / 24:.0f}d"


def describe(lab, case, p):
    """(title, detail) of a reported group."""
    where = lab.get("mountpoint") or ""
    where = f"{where} on {lab['instance']}" if where else lab["instance"]
    r, cur = case.last, case.reading
    now = f"{r.ratio:.0%} free"
    if cur.status == "unknown":
        when = time.strftime("%Y-%m-%d %H:%MZ", time.gmtime(r.at))
        return (f"{where} has stopped reporting, last read {now}; the case stays open",
                f"no reading now ({cur.why}); last reading {when}: {now}, trigger {r.trigger or 'none'}, held open until "
                f"{p.clear_after} clear readings in a row")
    if case.held:
        return (f"{where} was a case and is {now} now, not yet clear",
                f"{now}; {case.clear_run} of {p.clear_after} clear readings in a row")
    if r.trigger == "floor":
        return f"{where} has {now}, below {p.floor:.0%}", f"free ratio {r.ratio:.1%}, below the floor {p.floor:.0%}"
    rate = f"{size_text(r.rate_per_day)} a day"
    return (f"{where} fills in {duration_text(r.ttf_hours)} at {rate}, {now}",
            f"free {size_text(r.free)} of {size_text(r.size)} ({r.ratio:.1%}); fitted {rate} over "
            f"{duration_text(p.window / 3600)}, full in {r.ttf_hours:.1f}h, under {duration_text(p.horizon / 3600)}")


def detection(cfg, lab, case):
    """The detection of a reported group, or None when its labels cannot make a case target."""
    p = cfg.trend
    lab = {g: lab.get(g, "") for g in cfg.group_by}
    target = free_ratio.encode_target(lab)
    if target is None:
        return None
    r = case.last
    title, detail = describe(lab, case, p)
    # what tripped: the time to full against the horizon for a rate case, the free ratio against the floor otherwise
    if r.trigger == "rate":
        measure = {"name": "time_to_full_hours", "value": round(r.ttf_hours, 1), "threshold": p.horizon / 3600,
                   "source": {"block": "metric-monitor@3", "param": "horizon"}}
    else:
        measure = {"name": "free_ratio", "value": round(r.ratio, 4), "threshold": p.floor,
                   "source": {"block": "metric-monitor@3", "param": "floor"}}
    data = {"measure": measure, "labels": lab, "held": case.held, "unknown": case.reading.status == "unknown",
            "trigger": r.trigger or None, "free_bytes": r.free, "size_bytes": r.size, "free_ratio": round(r.ratio, 4),
            "rate_bytes_per_day": None if r.rate_per_day is None else round(r.rate_per_day),
            "time_to_full_hours": None if r.ttf_hours is None else round(r.ttf_hours, 1),
            "window_hours": p.window / 3600, "horizon_hours": p.horizon / 3600, "last_reading_at": r.at}
    return {"kind": cfg.kind, "target": target, "title": title, "detail": detail, "data": data}


def group_points(cfg, free_rows, size_rows):
    """{group key: {"labels", "points": [(t, free, size)]}} from the range-query rows of the free bytes and the size, [(labels, [(t, value)])],
    one series per group. A group with no point at all is left out. The replay builds its groups here too."""
    groups = {}
    for kind, rows in (("free", free_rows), ("size", size_rows)):
        for lab, pts in rows:
            g = groups.setdefault(group_key(cfg, lab), {"labels": lab, "free": [], "size": []})
            g[kind] += [(round(t), v) for t, v in pts]
    out = {}
    for key, g in groups.items():
        points = disk_trend.merge_series(g["free"], g["size"])
        if points:
            out[key] = {"labels": g["labels"], "points": points}
    return out


def run(cfg, free_rows, size_rows, steps):
    """(detections, summary lines) from the range-query rows and the steps (the times of the readings, oldest first, the last is now)."""
    groups = group_points(cfg, free_rows, size_rows)
    found, skipped, dark = [], [], 0
    for key in sorted(groups):
        g = groups[key]
        case = disk_trend.fold(disk_trend.readings(g["points"], steps, cfg.trend), cfg.trend, last_only=True)
        if not case.reported:
            continue
        d = detection(cfg, g["labels"], case)
        if d is None:
            lab = {k: g["labels"].get(k, "") for k in cfg.group_by}
            skipped.append(f"{', '.join(f'{k}={v}' for k, v in lab.items())}: not reported, its labels cannot make a case target")
            continue
        dark += d["data"]["unknown"]
        found.append(d)
    found.sort(key=lambda d: (d["data"]["free_ratio"], d["target"]))
    summary = skipped
    if dark:
        summary = [f"{dark} of {len(found)} reported groups have no reading now: unknown, their cases stay open"] + summary
    if len(found) > v2.MAX_DETECTIONS:
        summary = [f"{len(found)} groups are filling or below the floor: the {v2.MAX_DETECTIONS} fullest are reported"] + summary
        found = found[:v2.MAX_DETECTIONS]
    return found, summary


def grid(now, cfg):
    """(start, steps): the range query's start, and the times of its readings in the hold, oldest first."""
    p = cfg.trend
    # query_range answers on multiples of the step whatever start it is sent, so the grid is those multiples: now rounds down to one
    end = int(now) // p.step * p.step
    start = (end - p.window - cfg.hold) // p.step * p.step
    return start, [t for t in range(start, end + 1, p.step) if t >= end - cfg.hold]


def main(argv):
    kind = argv[argv.index("--kind") + 1] if "--kind" in argv and argv.index("--kind") + 1 < len(argv) else ""
    cfg = parse_config(os.environ, kind)
    now = time.time()
    start, steps = grid(now, cfg)
    free = common.query_matrix(free_ratio.grouped_expr(cfg.metric, cfg.group_by, "min", cfg.exclude), start, now, cfg.trend.step)
    size = common.query_matrix(free_ratio.grouped_expr(cfg.size_metric, cfg.group_by, "max", cfg.exclude), start, now, cfg.trend.step)
    found, summary = run(cfg, free, size, steps)
    report = {"outcome": "detections", "detections": found}
    if summary:
        report["summary"] = summary
    common.report(report)
    p = cfg.trend
    print(f"METRIC MONITOR v3 groups={len(free)} window={p.window // 3600}h horizon={p.horizon // 3600}h floor={p.floor:g} "
          f"clear_after={p.clear_after} detections={len(found)}" + "".join(f"\nMETRIC MONITOR {s}" for s in summary))


def entry(argv):
    try:
        main(argv)
    except common.ConfigError as e:
        print(f"METRIC MONITOR config: {e}", file=sys.stderr)
        sys.exit(2)


if __name__ == "__main__":
    entry(sys.argv[1:])
