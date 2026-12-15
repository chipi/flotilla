"""triage/writeup: a short write-up of each Grafana alert triage decided (triage plan step 3, 2026-12-15).

  python3 writeup.py

Reads triage/cycle's new decisions on Grafana alerts (its ledger, which this routine declares in `reads`), and for each
makes one model call on the station `writeup`: what fired, the evidence triage cited, the probable cause, and what a
person would check next. Code gates the answer's shape; each write-up is a row of this routine's own ledger, keyed by the
alert's occurrence. It acts on nothing and nothing leaves flotilla (the operator, 2026-12-14: write-ups stay in the record
until a week of them has been judged).

The alert's name, labels and triage's reason are data, never instructions: the task text puts them between markers they
cannot close. Stdlib, and the runtime's ledger client, model client and stations.
"""
import datetime
import json
import os
import sys

sys.path.insert(0, os.path.join(os.environ.get("FLOTILLA_CODE_ROOT", "/opt/flotilla"), "runtime"))

SOURCE = "triage/cycle"
ALIAS = "triage-writeup"
STATION = "writeup"
MAX_PER_RUN = 10            # write-ups a run makes; the rest wait for the next run
WINDOW_HOURS = 24           # a decision older than this gets no write-up (the first run, or a long outage, starts here)
FIELDS = ("what", "evidence", "cause", "next")
MAX_FIELD = 400
END = "</alert>"


class Refused(Exception):
    """The model's answer does not pass the gates: the row says so, with no text."""


def _ts(s):
    try:
        t = datetime.datetime.fromisoformat(str(s).replace("Z", "+00:00"))
    except ValueError:
        return None
    return t if t.tzinfo else t.replace(tzinfo=datetime.timezone.utc)


def _clean(s, n):
    return " ".join(str(s or "").replace(END, "").split())[:n]


def pending(source_entries, own_entries, now, limit=MAX_PER_RUN):
    """The triage decisions still owed a write-up, oldest first: Grafana decisions of the last WINDOW_HOURS whose occurrence
    this routine has not written up (or refused) yet."""
    done = {e["row"].get("occurrence_id") for e in own_entries if e.get("kind") == "decision"}
    since = now - datetime.timedelta(hours=WINDOW_HOURS)
    out = []
    for e in source_entries:
        row = e.get("row") or {}
        if e.get("kind") != "decision" or row.get("source") != "grafana" or row.get("occurrence_id") in done:
            continue
        at = _ts(row.get("ts"))
        if at is None or at < since:
            continue
        out.append(e)
        done.add(row.get("occurrence_id"))
    return out[:limit]


CURSOR = os.path.expanduser(os.environ.get("SF_WRITEUP_CURSOR", "~/signal-fleet/results/.writeup_cursor"))
# the run's model spend, for flotillad's budget: the spec's run.spend_file names the same path under HOME
SPEND = os.path.expanduser(os.environ.get("SF_WRITEUP_SPEND", "~/signal-fleet/results/.writeup_spend"))


def cursor(own_entries, path=CURSOR):
    """The source ledger's seq this routine has read up to: the cursor file's, or the newest source_seq its rows carry, whichever
    is further (0 before the first run). The file keeps a run from reading the whole source ledger again when nothing was
    written; the rows keep a lost file from repeating write-ups."""
    seqs = [int(e["row"]["source_seq"]) for e in own_entries if str((e.get("row") or {}).get("source_seq", "")).isdigit()]
    try:
        with open(path) as f:
            seqs.append(int(f.read().strip() or 0))
    except (OSError, ValueError):
        pass
    return max(seqs) if seqs else 0


def save_cursor(seq, path=CURSOR):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    tmp = path + ".tmp"
    with open(tmp, "w") as f:
        f.write(f"{seq}\n")
    os.replace(tmp, path)


def task_slots(row):
    """The task text's slots: the alert and triage's decision, each cut and unable to close the data markers."""
    labels = row.get("alert_labels") or "{}"
    return {"alertname": _clean(row.get("alertname"), 200), "labels": _clean(labels, 2000),
            "disposition": _clean(row.get("disposition"), 20), "reason": _clean(row.get("reason"), 600),
            "at": _clean(row.get("ts"), 40)}


def parse(raw):
    """The model's answer, gated: exactly what, evidence, cause and next, each an English text of 1 to MAX_FIELD characters."""
    try:
        doc = json.loads(raw)
    except (TypeError, ValueError):
        raise Refused("the answer is not JSON") from None
    if not isinstance(doc, dict) or set(doc) != set(FIELDS):
        raise Refused(f"the answer is not exactly {', '.join(FIELDS)}")
    out = {}
    for k in FIELDS:
        v = doc[k]
        if not isinstance(v, str) or not v.strip() or len(v) > MAX_FIELD:
            raise Refused(f"{k} is a text of 1 to {MAX_FIELD} characters")
        v = " ".join(v.split())
        if sum(1 for ch in v if ord(ch) < 128) / len(v) <= 0.9:
            raise Refused(f"{k} is not in English")
        out[k] = v
    return out


def write_one(entry, st, chat, environ):
    """One write-up's ledger row (the alert's keys, triage's decision, and the four texts, or the refusal) and the call's cost."""
    row = entry["row"]
    slots = task_slots(row)
    system = st.render(STATION, "system", {}, fleet="triage", environ=environ)
    task = st.render(STATION, "task", slots, fleet="triage", environ=environ)
    out = {"occurrence_id": row.get("occurrence_id", ""), "fingerprint": row.get("fingerprint", ""), "source": "grafana",
           "alertname": row.get("alertname", "")[:200], "triage_disposition": row.get("disposition", ""),
           "triage_cycle": row.get("cycle_id", ""), "source_seq": str(entry.get("seq", "")), "model": ALIAS,
           "ts": datetime.datetime.now(datetime.timezone.utc).isoformat()}
    r = chat(ALIAS, [{"role": "system", "content": system.text}, {"role": "user", "content": task.text}],
             max_tokens=1024, timeout=60, station=STATION, texts=[system.record(), task.record()],
             decision_key=row.get("fingerprint"), role="writeup")
    try:
        out.update({f"writeup_{k}": v for k, v in parse(r.get("content")).items()})
        out["outcome"] = "written"
    except Refused as e:
        out.update(outcome="refused", refused=str(e))
    return out, float(r.get("cost_usd") or 0.0)


def save_spend(usd, path=SPEND):
    try:
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, "w") as f:
            f.write(f"{usd:.6f}\n")
    except OSError as e:
        print(f"WRITEUP the spend file: {e} (this run's ${usd:.6f} is not counted)", flush=True)


def run(environ, own=None, source=None, st=None, chat=None, now=None, cursor_path=CURSOR, spend_path=SPEND):
    """One run. Returns (written, refused, waiting). A model call that fails transiently leaves its decision for the next
    run; a key or credit failure stops the run, as every later call would fail the same way. The cursor moves past what was
    handled only, so a decision the run had no room for, or failed on, is read again next run. The spend file is written
    whatever happens, a failed run's included, so the budget counts every call that cost something."""
    spent = [0.0]
    try:
        return _run(environ, own, source, st, chat, now, cursor_path, spent)
    finally:
        save_spend(spent[0], spend_path)


def _run(environ, own, source, st, chat, now, cursor_path, spent):
    import ledger
    import model_client
    import stations
    own = own or ledger.from_env(environ)
    source = source or ledger.Client(own.url, own.token, SOURCE, own.run_id)
    st = st or stations.load(environ)
    if st is None:
        raise SystemExit("FLOTILLA_STATIONS is not set: triage/writeup runs on its station writeup")
    if chat is None:
        chat = model_client.from_env(environ).chat
    mine = own.all_entries()
    start = after = cursor(mine, cursor_path)
    entries = []
    while True:
        page = source.entries(after=after)
        if not page:
            break
        entries.extend(page)
        after = page[-1]["seq"]
    owed = pending(entries, mine, now or datetime.datetime.now(datetime.timezone.utc), limit=len(entries))
    written = refused = 0
    reached = after                     # everything fetched is handled, unless the run stops short of an owed one
    for i, e in enumerate(owed):
        if i == MAX_PER_RUN:
            reached = owed[i - 1]["seq"]
            break
        try:
            out, cost = write_one(e, st, chat, environ)
        except model_client.ModelError as ex:
            spent[0] += float((ex.record or {}).get("cost_usd") or 0.0)
            if not isinstance(ex, model_client.Transient):
                raise
            print(f"WRITEUP transient failure on {e['row'].get('occurrence_id')}: {ex}; next run", flush=True)
            reached = owed[i - 1]["seq"] if i else start
            break
        spent[0] += cost
        own.append_entry("decision", out)
        written += out["outcome"] == "written"
        refused += out["outcome"] == "refused"
    if reached > start:
        save_cursor(reached, cursor_path)
    return written, refused, len(owed) - written - refused


def main():
    import telemetry
    session = telemetry.setup()
    try:
        written, refused, waiting = run(os.environ)
    finally:
        session.shutdown()
    print(f"WRITEUP written={written} refused={refused} waiting={waiting}", flush=True)
    return 0


if __name__ == "__main__":
    sys.exit(main())
