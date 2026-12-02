"""python3 ops/replay_metric_monitor.py FILE [FILE...] [options]: replay metric-monitor@2 and @3 on recorded history (AGENTS.md rule 3,
RFC-0018 §9 step 1). It never queries anything: the input is the saved answer of VictoriaMetrics's /api/v1/query_range for the available
and the size bytes, for instance

  curl -s "$VM_URL/api/v1/query_range" --data-urlencode 'query=node_filesystem_avail_bytes{fstype!~"tmpfs|overlay"}' \\
       -d start=<30 days ago> -d end=<now> -d step=600 > avail.json            (and the same for node_filesystem_size_bytes)

A series is told apart by its __name__ label; a file of series without one is named with --avail-file or --size-file. Both versions read
the same history, one reading per --step, and print per group the transitions of the case each would have had:

  open    the group is reported (flotillad would open the case); v3 says which trigger fired
  clear   it is no longer reported
  unknown (v3) no reading at the step, or too few points to fit: nothing opens or clears there
  known   (v3) the group reads again

v2 opens below --threshold (the registry action's free_ratio_below, default 0.15) and clears after --clear-after clear readings; a series
that vanishes reads as clear to it. v3 uses --window, --horizon, --floor, --open-after, --clear-factor, --floor-clear and the same
--clear-after (default 2, the spec's). The summary counts each version's flaps: cases that opened and closed within 2h.

v3's numbers are the live monitor's numbers. The replay uses the monitor's own functions (metric_monitor_v3.group_points, and
disk_trend.readings and fold), on the grid the live monitor uses (multiples of the step), and the case printed at a time T is the fold of
the readings from T - --hold (default 7d) to T, which is what a live run at T computes. It differs from a live run in these ways:
  - the data: the live monitor's two queries are emulated from the saved answer. A sample answers the steps within 10m after it, as
    last_over_time[10m] does; the smallest free and the largest size across the series of a group are taken per step. A saved answer on
    a step coarser than --step repeats its samples, and one on a finer step is thinned
  - `exclude` is not applied (the saved queries must already leave those series out), and neither are the live monitor's caps: 50
    detections a run, and a group whose labels cannot make a case target
  - the config bound on window, hold and step (metric_monitor_v3.MAX_COST) is not enforced here
  - the flotillad side: a case is open here while the monitor reports the group, as flotillad opens and closes it, with no operator action
v2 is not the live monitor's code path: it is metric_monitor.run() fed one reading at a time, with the last --clear-after readings as
its history, which is how v2's live run reads them. Python stdlib only.
"""
import argparse
import json
import os
import sys
import time

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import disk_trend  # noqa: E402
import free_ratio  # noqa: E402
import metric_monitor as v2  # noqa: E402
import metric_monitor_v3 as v3  # noqa: E402

FLAP_HOURS = 2      # a case that opens and closes within this is a flap
LOOKBACK = 600     # a sample answers the steps within 10m after it, as free_ratio.WINDOW does live


def load(path):
    """[(labels, [(t, v)])] of a saved query_range answer; NaN and infinite points are dropped."""
    with open(path) as f:
        doc = json.load(f)
    if doc.get("status", "success") != "success":
        raise SystemExit(f"{path}: status {doc.get('status')!r}")
    out = []
    for s in (doc.get("data") or doc)["result"]:
        pts = [(float(t), float(v)) for t, v in s.get("values", [])]
        out.append((s["metric"], sorted((t, v) for t, v in pts if v == v and abs(v) != float("inf"))))
    return out


def resample(pts, grid):
    """{t: value} of each grid time: the newest sample at or before it, within LOOKBACK."""
    out, j, cur = {}, 0, None
    for t in grid:
        while j < len(pts) and pts[j][0] <= t:
            cur = pts[j]
            j += 1
        if cur is not None and t - cur[0] < LOOKBACK:
            out[t] = cur[1]
    return out


def collect(files, avail_name, size_name, avail_file, size_file, group_by):
    """({group key: {"labels", "series": [(avail {t: v}, size {t: v})]}}, grid) from the files' series."""
    series = {}
    for path in files + ([avail_file] if avail_file else []) + ([size_file] if size_file else []):
        forced = "avail" if path == avail_file else "size" if path == size_file else None
        for lab, pts in load(path):
            name = lab.get("__name__")
            kind = forced or ("avail" if name == avail_name else "size" if name == size_name else None)
            if kind is None:
                continue
            ident = tuple(sorted((k, v) for k, v in lab.items() if k != "__name__"))
            series.setdefault(ident, {"labels": dict(ident)})[kind] = pts
    times = [t for s in series.values() for k in ("avail", "size") for t, _ in s.get(k, [])]
    if not times:
        raise SystemExit("no series of the available or the size metric in the input")
    return series, times


def replay(series, times, args):
    # the live monitor's grid: multiples of the step, as query_range answers
    start, end = int(min(times)) // args.step * args.step, int(max(times)) // args.step * args.step
    grid = list(range(start, end + 1, args.step))
    groups = {}
    for s in series.values():
        if "avail" not in s or "size" not in s:
            continue
        key = tuple(s["labels"].get(g, "") for g in args.group_by)
        g = groups.setdefault(key, {"labels": {k: s["labels"].get(k, "") for k in args.group_by}, "series": []})
        g["series"].append((resample(s["avail"], grid), resample(s["size"], grid)))
    p = disk_trend.Params(window=args.window, horizon=args.horizon, floor=args.floor, clear_after=args.clear_after, step=args.step,
                          open_after=args.open_after, clear_factor=args.clear_factor, floor_clear=args.floor_clear)
    # v3 as the live monitor decides it: the rows are what its two queries return (the group's smallest free, largest size, per step),
    # grouped and read by the monitor's own functions. The fits are independent of where a fold starts, so each step's reading is taken
    # once; the case at a time T is the fold of the readings from T - hold to T, which is what the live run at T computes
    cfg3 = v3.Config(kind="disk_low", metric="a", size_metric="s", group_by=args.group_by, trend=p, hold=args.hold)
    free_rows, size_rows = [], []
    for g in groups.values():
        free_rows.append((g["labels"], [(t, min(a[t] for a, _ in g["series"] if t in a)) for t in grid if any(t in a for a, _ in g["series"])]))
        size_rows.append((g["labels"], [(t, max(s[t] for _, s in g["series"] if t in s)) for t in grid if any(t in s for _, s in g["series"])]))
    points = v3.group_points(cfg3, free_rows, size_rows)
    groups = {key: g for key, g in groups.items() if key in points}
    hold_steps = args.hold // args.step
    cases = {}
    for key in groups:
        rs = disk_trend.readings(points[key]["points"], grid, p)
        cases[key] = [disk_trend.fold(rs[max(0, i - hold_steps):i + 1], p, last_only=True) for i in range(len(grid))]
    # v2 step by step, as the live monitor reads: the newest ratio of each group now, and the last clear_after readings
    cfg2 = v2.Config(kind="disk_low", action="replay", metric="a", size_metric="s", group_by=args.group_by,
                     clear_after=args.clear_after, step=args.step)
    ratios = {}
    for key, g in groups.items():
        r = {}
        for t in grid:
            vals = [a[t] / s[t] for a, s in g["series"] if t in a and t in s and s[t] > 0]
            if vals:
                r[t] = min(vals)
        ratios[key] = r
    reported2 = {key: [] for key in groups}
    for i, t in enumerate(grid):
        now_rows, hist_rows = [], []
        for key, g in groups.items():
            if t in ratios[key]:
                now_rows.append((g["labels"], ratios[key][t]))
            if args.clear_after > 1:
                recent = grid[max(0, i - args.clear_after + 1):i + 1]
                hist_rows.append((g["labels"], [(x, ratios[key][x]) for x in recent if x in ratios[key]]))
        found, _ = v2.run(cfg2, args.threshold, now_rows, hist_rows)
        targets = {d["target"] for d in found}
        for key, g in groups.items():
            reported2[key].append(free_ratio.encode_target(g["labels"]) in targets)
    return groups, grid, cases, reported2, ratios


def stamp(t):
    return time.strftime("%Y-%m-%dT%H:%MZ", time.gmtime(t))


def bytes_text(n):
    return v3.size_text(n)


def events(groups, grid, cases, reported2, ratios, args):
    """{key: [(t, version, text)]} the transitions of both versions, and {key: summary dict}."""
    out, summ = {}, {}
    for key, g in groups.items():
        ev = []
        was2 = False
        eps2, eps3 = [], []
        for t, rep in zip(grid, reported2[key]):
            if rep and not was2:
                ev.append((t, "v2", f"open   free {ratios[key].get(t, float('nan')):.1%} < {args.threshold:.0%}"))
                eps2.append(t)
            elif was2 and not rep:
                ev.append((t, "v2", "clear"))
            was2 = rep
        was, unk = False, False
        for c in cases[key]:
            r = c.reading
            if r.status == "unknown" and not unk:
                ev.append((c.t, "v3", f"unknown ({r.why}); case {'stays open' if c.reported else 'not open'}"))
            elif r.status != "unknown" and unk:
                ev.append((c.t, "v3", "known again"))
            if c.reported and not was:
                ev.append((c.t, "v3", open_text(r)))
                eps3.append(c.t)
            elif was and not c.reported:
                ev.append((c.t, "v3", "clear"))
            was, unk = c.reported, r.status == "unknown"
        ev.sort(key=lambda e: (e[0], e[1]))
        out[key] = ev
        hours = args.step / 3600
        summ[key] = {"v2_opens": len(eps2), "v3_opens": len(eps3), "v2_hours": sum(reported2[key]) * hours,
                     "v3_hours": sum(c.reported for c in cases[key]) * hours,
                     "v2_flaps": flaps(reported2[key], args.step), "v3_flaps": flaps([c.reported for c in cases[key]], args.step),
                     "leads": [lead(t, cases[key], grid) for t in eps2]}
    return out, summ


def flaps(reported, step):
    """How many cases opened and closed within FLAP_HOURS: a run of reported steps shorter than that, ended inside the data."""
    n, run = 0, 0
    for rep in reported:
        if rep:
            run += 1
        else:
            n += run > 0 and run * step < FLAP_HOURS * 3600
            run = 0
    return n


def open_text(r):
    if r.status == "trigger" and r.trigger == "rate":
        return f"open   rate: full in {r.ttf_hours:.1f}h at {bytes_text(r.rate_per_day)}/day, free {r.ratio:.1%}"
    if r.status == "trigger":
        return f"open   floor: free {r.ratio:.1%}"
    return "open"


def lead(t2, cases, grid):
    """Hours v3's case had been open when v2's opened at t2 (the episode of v3 that covers t2), or None when v3 was not open then."""
    i = grid.index(t2)
    if not cases[i].reported:
        return None
    j = i
    while j > 0 and cases[j - 1].reported:
        j -= 1
    return (grid[i] - grid[j]) / 3600


def parse(argv):
    ap = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    ap.add_argument("files", nargs="*", help="query_range answers; series are told apart by __name__")
    ap.add_argument("--avail-file")
    ap.add_argument("--size-file")
    ap.add_argument("--avail-metric", default=free_ratio.AVAIL_METRIC)
    ap.add_argument("--size-metric", default=free_ratio.SIZE_METRIC)
    ap.add_argument("--group-by", default="instance,mountpoint")
    ap.add_argument("--step", default="10m")
    ap.add_argument("--window", default="24h")
    ap.add_argument("--horizon", default="72h")
    ap.add_argument("--floor", type=float, default=0.10)
    ap.add_argument("--threshold", type=float, default=0.15, help="v2's free_ratio_below")
    ap.add_argument("--clear-after", type=int, default=2, help="the spec's: clear readings in a row, both versions")
    ap.add_argument("--open-after", type=int, default=3, help="v3: readings under the horizon in a row before the rate trigger opens")
    ap.add_argument("--clear-factor", type=float, default=1.5, help="v3: clears on the rate only past this x the horizon")
    ap.add_argument("--floor-clear", type=float, default=None, help="v3: clears on the floor only at this ratio (default floor + 0.02)")
    ap.add_argument("--hold", default="7d", help="v3: how long a group that went dark stays reported (the live monitor's hold)")
    args = ap.parse_args(argv)
    args.group_by = args.group_by.split(",")
    args.step = v2.STEP_RE.match(args.step) and int(args.step[:-1]) * {"s": 1, "m": 60}[args.step[-1]]
    env = {"MONITOR_WINDOW": args.window, "MONITOR_HORIZON": args.horizon, "MONITOR_HOLD": args.hold}
    try:
        args.window = v3.duration(env, "MONITOR_WINDOW", "24h", 3600, 7 * 86400)
        args.horizon = v3.duration(env, "MONITOR_HORIZON", "72h", 3600, 30 * 86400)
        args.hold = v3.duration(env, "MONITOR_HOLD", "7d", args.window, 30 * 86400)
    except Exception as e:
        raise SystemExit(str(e))
    if not args.step or not (args.files or args.avail_file) or not 0 < args.floor < 1 or not 0 < args.threshold < 1 or args.clear_after < 1 \
            or args.open_after < 1 or args.clear_factor < 1:
        raise SystemExit("need input files, a --step such as 10m, a floor and a threshold between 0 and 1, --clear-after and --open-after "
                         "of 1 or more, and a --clear-factor of 1 or more")
    if args.floor_clear is not None and not args.floor <= args.floor_clear < 1:
        raise SystemExit("--floor-clear is from the floor up to 1")
    return args


def main(argv):
    args = parse(argv)
    series, times = collect(args.files, args.avail_metric, args.size_metric, args.avail_file, args.size_file, args.group_by)
    groups, grid, cases, reported2, ratios = replay(series, times, args)
    ev, summ = events(groups, grid, cases, reported2, ratios, args)
    print(f"REPLAY {stamp(grid[0])} to {stamp(grid[-1])}, step {args.step}s, {len(groups)} groups; v2 threshold {args.threshold:g}; "
          f"v3 window {args.window // 3600}h horizon {args.horizon // 3600}h floor {args.floor:g}; open_after {args.open_after} clear_factor {args.clear_factor:g}; "
          f"clear_after {args.clear_after}")
    for key in sorted(groups):
        s = summ[key]
        print(f"\n{' '.join(k for k in key if k) or '(group)'}: v2 opened {s['v2_opens']}x ({s['v2_hours']:.0f}h open, {s['v2_flaps']} "
              f"under {FLAP_HOURS}h), v3 opened {s['v3_opens']}x ({s['v3_hours']:.0f}h open, {s['v3_flaps']} under {FLAP_HOURS}h)")
        for t, v, text in ev[key]:
            print(f"  {stamp(t)}  {v}  {text}")
        for l in s["leads"]:
            print("  v2 open " + ("with v3 not open" if l is None else f"after v3 had been open {l:.1f}h"))
    print(f"\nREPLAY SUMMARY v2 opens={sum(s['v2_opens'] for s in summ.values())} v3 opens={sum(s['v3_opens'] for s in summ.values())} "
          f"v2 hours={sum(s['v2_hours'] for s in summ.values()):.0f} v3 hours={sum(s['v3_hours'] for s in summ.values()):.0f} "
          f"v2 flaps={sum(s['v2_flaps'] for s in summ.values())} v3 flaps={sum(s['v3_flaps'] for s in summ.values())} (opens under {FLAP_HOURS}h)")


if __name__ == "__main__":
    main(sys.argv[1:])
