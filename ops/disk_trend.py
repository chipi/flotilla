"""ops/disk-trend: the decision of metric-monitor@3 (RFC-0018 §6 step 1), with no I/O so the live monitor and the replay run the same code.

A group's reading at a step is one of three, never two:
  trigger  free ratio below the floor ("floor"), or free bytes fitted linearly over the window shrink to nothing sooner than the
           horizon ("rate"). The floor wins when both hold
  clear    a reading was taken and neither holds
  unknown  no point within one step of the step, or too few points in the window to fit (MIN_POINTS, and a span of at least half the
           window)

Unknown is not clear: it never opens a case, never counts toward clear_after (it breaks the run of clear readings), and an open case
stays open through it. The monitor keeps no state: the case is the fold of the group's own history, one reading per step, so a group
that went dark stays reported until `hold` has passed since its last trigger. Python stdlib only.
"""
from bisect import bisect_left, bisect_right
from dataclasses import dataclass

MIN_POINTS = 12         # a fit through fewer points is a guess; 12 is two hours at the default 10m step
MIN_SPAN = 0.5          # and they must cover half the window, or a burst of points at one end reads as a trend
DAY = 86400.0


@dataclass
class Params:
    window: int        # seconds the fit looks back
    horizon: int       # seconds: a case opens when the projected time to full is under this
    floor: float       # a free ratio below this opens a case whatever the trend
    clear_after: int   # clear readings in a row before an open case clears
    step: int          # seconds between readings
    # the bands: a series riding the boundary is one case, not a flap
    open_after: int = 3          # readings in a row under the horizon before the rate trigger opens (the floor opens at once)
    clear_factor: float = 1.5    # an open case clears on the rate only when the time to full is over this x horizon, or not shrinking
    floor_clear: float = None    # and on the floor only at this free ratio (default floor + 0.02)

    def __post_init__(self):
        if self.floor_clear is None:
            self.floor_clear = min(self.floor + 0.02, 0.99)


@dataclass
class Reading:
    t: float                      # the step
    status: str                   # trigger | clear | unknown: trigger is a raw reading under the horizon or the floor, before the bands
    cleared: bool = False         # a clear reading that is also past the bands: the only kind that counts toward clear_after
    trigger: str = ""             # rate | floor, when status is trigger
    at: float = None              # the time of the point the reading was taken from (the step's, or up to one step earlier)
    free: float = None
    size: float = None
    ratio: float = None
    rate_per_day: float = None    # signed bytes per day, None when no fit was possible
    ttf_hours: float = None       # None when the fit is not shrinking, or none was possible
    why: str = ""                 # for unknown: what was missing


def merge_series(free_pts, size_pts):
    """[(t, free, size)] from a group's two series. The size is the newest one at or before the point (it changes only on a resize), and
    a point with no size yet is dropped, as is one of no size: a ratio of nothing is no reading."""
    sizes = sorted(size_pts)
    out, j, size = [], 0, None
    for t, f in sorted(free_pts):
        while j < len(sizes) and sizes[j][0] <= t:
            size = sizes[j][1]
            j += 1
        if size is not None and size > 0:
            out.append((t, f, size))
    return out


def fit_slope(pts):
    """Least-squares slope of free bytes per second over [(t, free, size)], or None for fewer than two distinct times."""
    n = len(pts)
    t0 = pts[0][0]
    mx = sum(p[0] - t0 for p in pts) / n
    my = sum(p[1] for p in pts) / n
    sxx = sxy = 0.0
    for p in pts:
        dx = p[0] - t0 - mx
        sxx += dx * dx
        sxy += dx * (p[1] - my)
    return None if sxx == 0 else sxy / sxx


def read(points, times, t, p):
    """The Reading of one group at step t. points is [(t, free, size)] sorted, times their times (for bisect). The point is the newest at
    or before t and no more than one step older (query_range answers on multiples of the step, and a scrape or two may be missing); the
    window runs from t - window, that point included."""
    hi = bisect_right(times, t)
    if hi == 0 or t - times[hi - 1] > p.step:
        return Reading(t, "unknown", why="no data at this step")
    at, free, size = points[hi - 1]
    ratio = free / size
    win = points[bisect_left(times, t - p.window):hi]
    slope = None
    if len(win) >= MIN_POINTS and win[-1][0] - win[0][0] >= MIN_SPAN * p.window:
        slope = fit_slope(win)
    rate = None if slope is None else slope * DAY
    ttf = None
    if slope is not None and slope < 0:
        ttf = free / -slope / 3600
    r = Reading(t, "clear", at=at, free=free, size=size, ratio=ratio, rate_per_day=rate, ttf_hours=ttf)
    if ratio < p.floor:
        r.status, r.trigger = "trigger", "floor"
    elif ttf is not None and ttf * 3600 < p.horizon:
        r.status, r.trigger = "trigger", "rate"
    elif slope is None:
        r.status = "unknown"
        r.why = f"{len(win)} points in the window, a fit needs {MIN_POINTS} spanning half of it"
    if r.status == "clear":
        r.cleared = ratio >= p.floor_clear and (ttf is None or ttf * 3600 > p.clear_factor * p.horizon)
    return r


@dataclass
class Case:
    t: float
    reported: bool        # whether the monitor reports the group at this step (flotillad keeps the case open while it does)
    reading: Reading
    last: Reading         # the newest reading that was not unknown: what the case carries while the group is dark
    held: bool            # reported though this step is clear, until clear_after readings in a row
    clear_run: int


def readings(points, steps, p):
    """[Reading] of one group, one per step. The fits are independent of where a fold starts, so a replay computes them once."""
    times = [x[0] for x in points]
    return [read(points, times, t, p) for t in steps]


def fold(rs, p, last_only=False):
    """[Case] over the readings, oldest first: the state machine, which starts closed at the first reading. With last_only, the last Case."""
    opened, run, under, last, out = False, 0, 0, None, []
    n = len(rs)
    for i, r in enumerate(rs):
        if r.status == "trigger":
            run = 0
            if r.trigger == "floor":
                opened, under = True, 0
            else:
                under += 1
                opened = opened or under >= p.open_after
        elif r.status == "clear":
            under = 0
            # a reading between the open and the clear levels neither closes the case nor counts toward closing it
            run = run + 1 if r.cleared else 0
            if opened and run >= p.clear_after:
                opened = False
        else:
            run, under = 0, 0
        if r.status != "unknown":
            last = r
        if not last_only or i == n - 1:
            out.append(Case(r.t, opened, r, last, opened and r.status == "clear", run))
    return out[-1] if last_only and out else out


def replay(points, steps, p):
    """[Case] of one group, one per step in order."""
    return fold(readings(points, steps, p), p)
