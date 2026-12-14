"""The deterministic orchestrator — first vertical slice (SIGNALS §13.3).

poll -> (idempotency check) -> correlate -> triage -> act -> ledger.
No LLM in the control flow; the model lives only behind triage.triage().

  python3 orchestrator.py               # act on the live shop-staleness alert
  python3 orchestrator.py --synthetic   # drive the pipeline with a synthetic one
  python3 orchestrator.py --synthetic --no-dry-run   # (blocked: needs target repo)
"""
import argparse
import datetime
import json
import os
import sys

import actions
import config
import correlate
import sources
import triage
import recorded   # flotilla runtime/, on the path once triage is imported

SYNTHETIC = {
    "fingerprint": "grafana:synthetic-shop-stale",
    "occurrence_id": "grafana:synthetic-shop-stale@2026-07-24T00:00:00Z",
    "source": "grafana",
    "alertname": "Shop launch data stale (no refresh in 7h)",
    "labels": {"alertname": "Shop launch data stale"},
    "summary": "synthetic — shop data refresh alarm; verify against evidence",
    "startsAt": "2026-07-24T00:00:00Z", "raw": {},
}


def _spent(disps):
    return sum((d.get("_meta", {}).get("cost_usd") or 0) for d in disps)


def run_once(use_synthetic=False, dry_run=True):
    sig = SYNTHETIC if use_synthetic else sources.staleness_alert()
    if sig is None:
        print("no shop-staleness alert firing — nothing to do.")
        return []

    prior = actions.already_done(sig["occurrence_id"])
    if prior:
        print(f"idempotent: occurrence {sig['occurrence_id']} already -> {prior}; skipping.")
        return []

    print(f"signal: {sig['alertname']} | fp: {sig['fingerprint']}")
    disp = _triage_or_defer(sig)   # investigation self-probes (§7.3)
    if disp is None:
        return []
    actions.act(sig, disp, dry_run=dry_run)
    m = disp.get("_meta", {})
    print(f"=> {disp['disposition']} (gates {m.get('gates')} · probes {m.get('n_probes')} · "
          f"certainty {m.get('certainty')})")
    return [disp]


def run_grafana(limit=5, dry_run=True):
    """Generalized Grafana-alert pass (2026-08-05, delivery forcing function):
    EVERY firing non-meta, non-plumbing alert is fleet food — default-in,
    opt-out via meta="true" (substrate boundary). Same spine as the GlitchTip
    pass: occurrence idempotency + fingerprint recurrence with a RETRIAGE_HOURS
    window. kind= stays a probe hint for the triager, never a routing gate."""
    alerts = sources.firing_alerts()
    print(f"grafana firing (non-meta): {len(alerts)}")
    disps = []
    # to_signals: a host-wide OOM alert becomes one signal per killed container
    for sig in (s for a in alerts[:limit] for s in sources.to_signals(a)):
        prior_occ = actions.already_done(sig["occurrence_id"])
        if prior_occ:
            print(f"  idempotent: {sig['occurrence_id']} -> {prior_occ}; skip")
            continue
        base = actions.last_for_fingerprint(sig["fingerprint"])
        if base and _hours_since(base["ts"]) < config.RETRIAGE_HOURS:
            # same alert, new firing, inside the window: recurrence row, no re-triage
            actions.record_recurrence(sig, base)
            continue
        print(f"--- {sig['alertname'][:60]} (fp {sig['fingerprint']}) ---")
        disp = _triage_or_defer(sig)   # investigation self-probes (§7.3)
        if disp is None:
            continue
        actions.act(sig, disp, dry_run=dry_run)
        disps.append(disp)
        m = disp.get("_meta", {})
        print(f"  => {disp['disposition']} (gates {m.get('gates')} · probes {m.get('n_probes')})")
    return disps


# #11 (2026-10-01): a transient triager failure defers the signal to the next cycle
# instead of escalating it. Two guards keep that from hiding anything:
#   - a signal deferred DEFER_LIMIT cycles in a row escalates as before (persistent);
#   - a cycle where every triage call deferred (>= 2, none succeeded) is an outage,
#     handled by the fail-closed aggregate path like TriagerDown (run_poll).
DEFER_LIMIT = int(config.env("SF_DEFER_LIMIT", "6"))            # ~1 h at 10-min cycles
DEFER_STATE = config.env("SF_DEFER_STATE", os.path.expanduser("~/signal-fleet/results/.deferred.json"))
_cycle = {"deferred": 0, "triaged": 0, "last_error": ""}


def _defer_counts():
    try:
        with open(DEFER_STATE) as f:
            return json.load(f)
    except (OSError, ValueError):
        return {}


def _save_defer_counts(d):
    try:
        with open(DEFER_STATE, "w") as f:
            json.dump(d, f)
    except OSError as e:
        print("  defer state write failed:", e)


def _tracked(sig):
    """A file decision for a signal an open issue already tracks (filing.tracked_open_issue), so filing comments the
    recurrence on that issue; None otherwise, and when the lookup fails: then the model decides, as before."""
    import filing
    try:
        prior = filing.tracked_open_issue(sig)
    except Exception as e:  # noqa: BLE001 -- the check only saves a model call; the model is the fallback
        print(f"  tracked-issue check failed, the model decides: {type(e).__name__}: {e}")
        return None
    if not prior:
        return None
    ref, dim = f"{prior['repo']}#{prior['issue']}", prior.get("_dim", "")
    print(f"  tracked: open {ref} (matched on {dim}); a recurrence, no model")
    return {"disposition": "file",
            "reason": f"tracked: a recurrence of open {ref} (matched on {dim}); decided without the model",
            "certainty": "high",
            "file": {"work_type": "bug", "title": prior.get("_title") or sig.get("alertname", ""),
                     "symptom": f"a recurrence of {ref}", "area": "",
                     "evidence": [f"ledger match on {dim}: {sig.get('fingerprint', '')} -> {ref}"], "acceptance": []},
            "_meta": {"model": "none(tracked)", "prompt_ver": config.TRIAGE_PROMPT_VER, "prompt_sha": triage.PROMPT_SHA,
                      "gates": f"tracked:{dim}", "probes": [], "n_probes": 0, "table_miss": 0, "cost_usd": 0.0,
                      "certainty": "high", "turns": 0, "quirks": "", "cap_hits": 0, "usage": {}}}


def _triage_or_defer(sig):
    """triage.triage(), except a transient failure returns None (retry next cycle)
    until the same occurrence has deferred DEFER_LIMIT times in a row. A signal an
    open issue already tracks is that issue's recurrence before any model runs."""
    tracked = _tracked(sig)
    if tracked:
        return tracked
    counts = _defer_counts()
    key = sig.get("occurrence_id") or sig.get("fingerprint", "")
    try:
        disp = triage.triage(sig)
    except triage.TriageDeferred as e:
        counts[key] = counts.get(key, 0) + 1
        _cycle["deferred"] += 1
        _cycle["last_error"] = str(e)
        if counts[key] < DEFER_LIMIT:
            _save_defer_counts(counts)
            print(f"  deferred ({counts[key]}/{DEFER_LIMIT}): {e}")
            return None
        counts.pop(key, None)
        _save_defer_counts(counts)
        return {"disposition": "escalate",
                "reason": f"{e} — failed {DEFER_LIMIT} cycles in a row",
                "question": "the triager keeps failing on this one signal — look at it directly?"}
    _cycle["triaged"] += 1
    if counts.pop(key, None) is not None:
        _save_defer_counts(counts)
    return disp


def _hours_since(ts_iso):
    try:
        t = datetime.datetime.fromisoformat(ts_iso.replace("Z", "+00:00"))
        return (datetime.datetime.now(datetime.timezone.utc) - t).total_seconds() / 3600
    except ValueError:
        return 1e9


def _promote_now(sig, base):
    """A recurrence that should not wait out RETRIAGE_HOURS: the fleet already decided
    to FILE this fingerprint, the low-signal gate folded it into a rollup, and it has
    recurred, so it is past that gate (a recurrence has count >= 2). Re-triage at once so file_or_update promotes it to its own
    issue; otherwise it stayed a rollup line for good (2026-10-17: 6 fingerprints, 12
    count changes, incl. the fatal PLAYER-1I on #2000)."""
    if (base or {}).get("disposition") != "file":
        return False
    import filing
    row = filing.ledger_lookup(sig["fingerprint"], first_seen=sig.get("startsAt", ""))
    return bool(row) and str(row.get("group_key", "")).startswith(filing.ROLLUP_PREFIX)


def _overturn_now(sig, base):
    """A dismissed error that recurred is re-triaged at once, not after RETRIAGE_HOURS: before
    2026-11-07, 49 of 64 dismissals that came back were overturned at their re-triage (none of the
    issues they filed closed as not planned), a median of 85 hours later (the installation's research repo
    projects/signal-fleet-retriage). Once per dismissal: a dismissal that was itself an early
    re-triage of a dismissal waits out the window, so an error the model keeps dismissing costs
    one extra triage, not one per count change."""
    if (base or {}).get("disposition") != "dismiss":
        return False
    rows = actions.decisions_for_fingerprint(sig["fingerprint"])
    if len(rows) >= 2 and rows[-2]["disposition"] == "dismiss" and rows[-1]["ts"] == base["ts"]:
        try:
            gap = (_parse_ts(rows[-1]["ts"]) - _parse_ts(rows[-2]["ts"])).total_seconds() / 3600
        except ValueError:
            return False
        if gap < config.RETRIAGE_HOURS:
            return False
    return True


def _parse_ts(ts_iso):
    return datetime.datetime.fromisoformat(ts_iso.replace("Z", "+00:00"))


# How many unresolved GlitchTip issues a cycle reads (one API page). `limit` caps the triages (model calls) a cycle
# makes, not the issues it reads: reading only the `limit` most recently seen left a burst's older issues undecided
# until they happened to recur (37 new errors on 2026-11-11, ROADMAP T0.2). Decided issues cost nothing to skip.
POLL_WIDTH = 100


def run_glitchtip(limit=5, dry_run=True):
    """Phase B: process unresolved GlitchTip errors through the same spine.

    Reads up to POLL_WIDTH issues and triages at most `limit` of them: first those never decided, oldest first seen
    first, so a backlog drains even while new errors keep arriving; then re-triages that are due. The rest wait for
    the next cycle, when the ones triaged now are skipped as decided. A triage that defers (the model timed out)
    uses its slot; deferral is bounded per signal (_triage_or_defer), so it cannot hold a slot for good.

    Recurrence handling (R5-4 follow-up + R2-2): a fingerprint that already has
    a disposition and shows NEW events is a `recurrence` ledger row (the
    implicit-overturn signal), not a fresh full-cost triage — unless the last
    triage is older than RETRIAGE_HOURS, in which case one re-triage is due."""
    issues = sources.glitchtip_unresolved(max(limit, POLL_WIDTH))
    print(f"glitchtip unresolved: {len(issues)}")
    new, due = [], []
    for issue in issues:
        sig = sources.to_error_signal(issue)
        prior_occ = actions.already_done(sig["occurrence_id"])
        base = actions.last_for_fingerprint(sig["fingerprint"])
        cur_count = int(sig.get("labels", {}).get("count") or 0)
        if prior_occ:
            if base and cur_count > base["count"] > 0:
                if (_hours_since(base["ts"]) < config.RETRIAGE_HOURS and not _promote_now(sig, base)
                        and not _overturn_now(sig, base)):
                    # one row per count CHANGE, not per cycle: the count stays above the
                    # baseline until re-triage, which wrote ~140 identical rows per bump
                    # (10,764 of 11,700 GlitchTip recurrence rows by 2026-10-01)
                    if cur_count > base.get("latest_count", 0):
                        actions.record_recurrence(sig, base)
                    continue
                print(f"  re-triage due (recurred, last look {base['ts']})")
                due.append(sig)
            else:
                print(f"  idempotent: {sig['occurrence_id']} -> {prior_occ}; skip")
            continue
        new.append(sig)
    far = datetime.datetime.max.replace(tzinfo=datetime.timezone.utc)   # a missing or unparsable firstSeen goes last
    new.sort(key=lambda s: actions.parse_utc((s.get("raw") or {}).get("firstSeen") or s.get("startsAt")) or far)
    order = new + due
    waiting = max(0, len(order) - limit)
    disps = []
    for sig in order[:limit]:
        print(f"--- {sig['alertname'][:60]} (fp {sig['fingerprint']}) ---")
        sources.attach_backend(sig)    # LiteLLM only: which backend failed (assistant failover)
        disp = _triage_or_defer(sig)   # investigation self-probes (§7.3)
        if disp is None:
            continue
        actions.act(sig, disp, dry_run=dry_run)
        disps.append(disp)
        m = disp.get("_meta", {})
        print(f"  => {disp['disposition']} (gates {m.get('gates')} · probes {m.get('n_probes')})")
    if waiting:
        print(f"glitchtip: triage cap {limit} reached; {waiting} wait for the next cycle")
    return disps


def _file_triager_down(reason, dry_run):
    """Fail-closed handler (#2): the triager is persistently down, so file/update
    ONE aggregate 'triager unavailable' issue on the ops repo — deduped by a fixed
    fingerprint — instead of escalating every signal. Turns an auth outage into one
    ticket, not ~90 (the 2026-08 flood)."""
    sig = {
        "fingerprint": "grafana:fleet-triager-down",
        "occurrence_id": "grafana:fleet-triager-down",
        "source": "grafana",
        "alertname": "signal-fleet triager unavailable",
        "labels": {"meta": "true"},
        "summary": reason,
    }
    issue = {
        "title": "[fleet] triager unavailable — signals unclassified (fail-closed)",
        "labels": ["triage-fleet/substrate"],
        "body": "\n".join([
            "The signal-fleet triager LLM call is failing persistently:", "",
            f"`{reason}`", "",
            "The fleet is failing **CLOSED** — ONE issue for the whole outage, not one "
            "escalation per signal (the 2026-08-13→19 flood was ~90 of those). Signals "
            "this cycle go unclassified until the triager is restored.", "",
            "**Fix:** recreate the litellm virtual key — see `infra/litellm/README.md` "
            "→ *Recreate after a DB wipe*. The fleet then resumes automatically.", "",
            "_signal-fleet fail-closed._"]),
    }
    if dry_run:
        print(f"[TRIAGER-DOWN dry-run] would file/update ONE ops issue: {reason[:120]}")
        return
    import filing
    print(f"[TRIAGER-DOWN fail-closed] {filing.file_or_update(sig, issue, 'substrate')}")


def run_poll(limit=10, dry_run=True):
    """One daemon cycle — every live trigger in one pass (EVAL.md (i)). Each
    source pass is isolated so one failing source never sinks the cycle.

    fleetd cycle contract (RFC-0004): honors FLEETD_STAGE (shadow/propose force
    dry-run regardless of flags — shadow takes NO actions by construction),
    FLEETD_CYCLE_ID lands on every ledger row (actions.py), and total cycle
    spend is written to SPEND_FILE for the daemon's budget guard. Returns the
    number of source passes that crashed (cycle exit code)."""
    import os
    stage = os.environ.get("FLEETD_STAGE", "shadow")
    # Stage semantics (RFC-0004, propose-readiness 2026-07-29): shadow = no
    # external writes (queue drafts only). propose = GH issues/comments ARE the
    # proposal surface (file + escalate act; cleanup stays queued — GlitchTip
    # mutation is live-only). live = everything.
    if stage == "shadow":
        dry_run = True   # hard guarantee: shadow never writes externally
    cid = os.environ.get("FLEETD_CYCLE_ID", "")
    print(f"== signal-fleet cycle {cid or '(manual)'} stage={stage} "
          f"{datetime.datetime.now(datetime.timezone.utc).isoformat()} ==")
    disps, failures = [], 0
    triager_down = None
    _cycle.update(deferred=0, triaged=0, last_error="")
    try:
        disps += run_grafana(limit=limit, dry_run=dry_run)   # ALL non-meta Grafana alerts
    except triage.TriagerDown as e:
        triager_down = str(e)
    except recorded.RecordedMiss:
        raise   # a shadow asked for a read its live run never made: the run fails, not one source pass
    except Exception as e:  # noqa: BLE001
        failures += 1
        print("  grafana pass error:", e)
    if triager_down is None:   # triager down => both passes would fail; skip the rest
        try:
            disps += run_glitchtip(limit=limit, dry_run=dry_run)   # GlitchTip errors
        except triage.TriagerDown as e:
            triager_down = str(e)
        except recorded.RecordedMiss:
            raise
        except Exception as e:  # noqa: BLE001
            failures += 1
            print("  glitchtip pass error:", e)
    if triager_down is None and _cycle["deferred"] >= 2 and _cycle["triaged"] == 0:
        # every call this cycle failed transiently: an outage, not N one-off flakes
        triager_down = (f"all {_cycle['deferred']} triage calls this cycle failed transiently "
                        f"(last: {_cycle['last_error']})")
    if triager_down:
        failures += 2   # force a non-zero cycle so the daemon's health flags it too
        _file_triager_down(triager_down, dry_run)
    # operator-inbox surfacing (queue depth, escalations, VL content) —
    # best-effort: the dashboard lagging a cycle must never fail the cycle
    try:
        import inbox
        inbox.push_inbox()
    except Exception as e:  # noqa: BLE001
        print("  inbox push error:", e)
    # #10 "looks resolved" nudge — once per UTC day; shadow logs only (dry_run)
    try:
        import stale
        print("  " + stale.run_pass(dry_run=dry_run))
    except Exception as e:  # noqa: BLE001
        print("  stale pass error:", e)
    # #100 mirror the operator's GitHub closes onto the GlitchTip issues the fleet filed.
    # Opt-in (SF_GLITCHTIP_SYNC=1); writes only when the cycle itself writes (not dry-run).
    if config.GLITCHTIP_SYNC:
        try:
            import glitchtip_sync
            glitchtip_sync.run(do_apply=not dry_run, samples=0)
        except Exception as e:  # noqa: BLE001 — a sync failure must never fail the cycle
            print("  glitchtip sync error:", e)
    spend = _spent(disps)
    try:
        with open(config.SPEND_FILE, "w") as f:
            f.write(f"{spend:.6f}\n")
    except OSError as e:
        print("  spend report failed:", e)
    print(f"== cycle done: {len(disps)} triaged, ${spend:.4f}, {failures} source failures ==")
    return failures


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("--poll", "--cycle", dest="poll", action="store_true",
                    help="one daemon cycle: grafana + glitchtip (fleetd contract)")
    ap.add_argument("--synthetic", action="store_true", help="synthetic staleness signal")
    ap.add_argument("--glitchtip", action="store_true", help="process unresolved GlitchTip errors")
    ap.add_argument("--limit", type=int, default=5,
                    help="max GlitchTip triages (model calls) per run; up to POLL_WIDTH issues are read")
    ap.add_argument("--no-dry-run", action="store_true", help="really create issues (gated)")
    args = ap.parse_args()
    import telemetry   # flotilla's runtime/, on the path once triage is imported
    telemetry.setup()  # each model call a model.chat span under the run's trace; a no-op without an OTLP URL
    if args.poll:
        sys.exit(1 if run_poll(limit=args.limit, dry_run=not args.no_dry_run) >= 2 else 0)
    elif args.glitchtip:
        run_glitchtip(limit=args.limit, dry_run=not args.no_dry_run)
    else:
        run_once(use_synthetic=args.synthetic, dry_run=not args.no_dry_run)
