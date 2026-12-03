# ADR-0020 — Routine versions, stations and harnesses

**Status:** Accepted (2026-11-18). Steps 1 to 4 are built (below); steps 5 to 7 are decided here
and built
in order. The full design, with every section's reasoning, is
[Routine versions, stations and harnesses](../wip/v2-design.md); this ADR is its decision record
and the two stay in step. Builds on [ADR-0007](ADR-0007-routine.md) (the routine),
[ADR-0008](ADR-0008-autonomy.md) (autonomy),
[ADR-0004](ADR-0004-job-runtime.md) (the runtime) and [ADR-0018](ADR-0018-harness-parts.md)
(harness parts).

## Context

The operator, 2026-11-18: changing a business process means shipping a new version of its routine.
Until now a routine was one spec file, and changing it was editing that file and deploying: there
was no way to run a candidate beside the live routine with no effect on the system, compare them,
go live on the operator's word, or go back. Triage's `cycle-shadow` was a second routine with its
own namespace, built for one comparison. The model-driven part of a routine was a `harness:` block
whose texts and limits lived partly in the spec and partly in the routine's code, and every
harness (pi, then others) was wired into a single routine.

## Decision

A routine has **versions**; each version is worked by its **stations**, one per model step; the
**harnesses** that run a station are the platform's, not a routine's. The sections below say what is
decided; step 1 is built and described as built.

### 1. A routine is a folder, and a version is a folder in it (built)

```text
fleets/<fleet>/<routine>/routine.yaml       the routine: identity, shared by every version
fleets/<fleet>/<routine>/v<n>/spec.yaml     a version
fleets/<fleet>/<routine>/v<n>/<texts>       the texts a version declares; paths stay inside v<n>/
```

- **`routine.yaml`** holds what a routine is whichever version runs: name, description, worker,
  trigger, the case kinds it detects, enabled, autonomy and `max_autonomy`, budget, freshness,
  resume, brief section, chain, and `acceptance`. Its identity, controls, ledger namespace, cases,
  freshness alert and metrics are the routine's; every version shares them.
- **`v<n>/spec.yaml`** holds what a version does: its `run:`, explanations and steps, and (until
  stations arrive) its skills, harness, prompts and models. `routine.yaml` and `spec.yaml` each
  refuse the other's fields. A version number is `v1`, `v2`, ... and unique in the routine.
- **A flat `fleets/<fleet>/<routine>.yaml` still loads**, as a routine with one synthesised version
  `v1` (legacy), so no installation has to move. One layout per routine: both for the same routine
  is a load error. A legacy v1 is exempt from the station rules (step 3) until it is retired.
- A version may change code: its `run:` names the code it runs. The worker image carries the code
  of every version that is not retired; new code ships beside the old, never edited under a version
  that uses it.

### 2. Four states, and the operator's word moves them (built)

A version is **live** (the one that acts; exactly one per enabled routine), **shadow** (a candidate;
any number), **previous** (the version that was live before; the rollback target) or **retired**
(history only). The word shadow belongs to versions only (section 5).

- **A routine's first version goes live when it is deployed**, its hash recorded. A later version
  arrives with a fleets deploy as a shadow. In step 1 a shadow is loaded, validated, hashed and
listed; with `shadows.enabled` (step 2) it also runs beside the live one, with no effect (section
8).
- **Promote** makes a shadow live (the live one becomes previous, the old previous retired). The
  operator chooses the routine's autonomy for it, pre-filled with the current level and never
  inherited in silence; raising it needs a reason, and the routine's `max_autonomy` caps it. It is
  refused for a disabled routine, one whose worker flotillad does not know, a version whose folder
  does not load, or a version whose hash is not the one recorded. A run in flight finishes as the
  version it started with; the routine is bound to the new version for the next run.
- **Roll back** makes the previous version live at once, with the autonomy and a reason confirmed
  again. The rolled-back version is retired, marked "rolled back at T by X: why"; there is no
  previous until the next promote. Its run in flight is cancelled as a STOP cancels it. Its plans
  awaiting approval are marked rolled back and cannot be approved or rejected (409, "plan from a
  rolled-back version"), and their cases go `awaiting_approval` to `handed_over` (a transition only
  the operator may make; the event is `case.rolled_back`, the target lock is released) so the live
  version plans them again. The previous version's plans stay approvable: it was live when it made
  them. A fix ships as a new number.
- **Retire** stops a shadow. A live or previous version is moved by promote or roll back, never
  retired, unless its routine has no spec any more (renamed or removed from the fleets; amended
  2026-12-03): then any of its versions may be retired (`retired_kind` `removed`), and once all are,
  flotillad's start no longer notes "recorded versions and no spec" for it. Its rows stay as its history.
- Every state change is one store transaction with its `events` row (`version.deploy`, `update`,
  `promote`, `rollback`, `retire`, `rerecord`; subject `<routine>@v<n>`; who, via, why). Only an
  operator or an admin may ask (`ActVersion`): never an agent, never a worker, never the MCP server
  (its `Never` list names promote, rollback, retire and rerecord, and a test asserts none is
  registered).
- Every record says which version made it: runs, model calls, what a run loaded, plans and ledger
  rows take their run's version; a case event takes the acting routine's live version, and 0 for an
  operator's or policy's.

### 3. Live and previous are frozen (built)

A version has a hash, recorded when it goes live: the sha256 over the sorted (path, sha256) of every
file under `v<n>/` for the folder layout; for a legacy v1, over each version-owned key's own YAML
(decoded and re-encoded with sorted keys, never the Go structs, so a change to flotilla's own types
cannot move a recorded hash) and the prompt and skill files it reads in place. The routine's own
`Hash` (what `runs.spec_hash` records and a deploy's before and after proof diffs) is unchanged for
every flat spec; a pinned test holds each shipped one.

- At load, the live and the previous version's folder must hash as recorded. A changed, missing or
  renumbered one fails the load and the deploy, as an invalid spec does: `flotillad` exits 2 and
  names the files (`versions: <routine> v<n> is live and its folder changed (recorded A, found B):
  spec.yaml (changed)`). The only way to change a live version is a new number. A shadow may
  change, and its hash follows; a retired version may be gone or broken.
- `flotillad -check` runs the same comparison read-only (`mode=ro`, and it says so when there is
  no store or one older than schema 26). `deploy/server/deploy_fleets.sh` runs it before it pauses
  anything or switches the symlink, ends `FLEETS DEPLOY FAIL: versions ...` when it refuses, and
  prints every version whose state or hash changed (a new version of a routine is one new shadow
  line).
- **A legacy (flat) v1 is not frozen.** A flat routine's playbooks and settings change in the
  ordinary way, so a changed legacy live or previous v1 is an update at the start: the new hash and
  manifest are recorded with a `version.update` event (actor flotillad, the old and new hash, the
  changed manifest keys), `-check` prints a line such as `versions: triage/cycle v1 (flat)
  re-recorded: prompt-file:playbooks/triage.md (changed)`, and `deploy_fleets.sh` repeats it as a
  proof line. A folder version stays frozen, and the refusal for it says the way out (ship the
  change as v<n+1>, or `flotilla versions rerecord` if this change is deliberate).
- **A flat v1 that moves to the folder layout, and loads to the same thing, is re-recorded at the
  start the same way** (amended 2026-11-20). Before, a move changed the recipe and so the
  hash, and a deploy could not carry it: `rerecord` reads only the folder flotillad has mounted,
  and the deploy that mounts the new fleets folder was the one the refusal stopped. The proof is
  the recorded legacy manifest, key by key (`spec.ProveMoved`):
  - each version-owned key (`run`, `explain`, `steps`, `skills`, `harness`, `models`) has the sha256
    of its YAML in `v1/spec.yaml` equal to the recorded one;
  - each prompt file is matched to the recorded `prompt-file:` entry with the same bytes (its path
    changes with the move), and the recorded `prompts` sha must equal the hash of the role-to-old-path
    map so rebuilt, so a role that points at another file is caught;
  - each `skill-file:` entry is equal;
  - a v1 with stations or limits has no flat counterpart and is refused.

  `-check` prints `versions: R v1 moved to the folder layout, unchanged (run,
  prompt-file:playbooks/x.md -> v1/x.md, prompts): re-recorded`; the start records it with a
  `version.update` event carrying the same list; `deploy_fleets.sh` prints the line under
  "re-recorded at the start". Anything unequal is refused as before, naming the key or file
  (`... not the same as the recorded flat spec: prompt-file:v1/x.md (changed: ...)`).
- **The routine's own fields are outside the freeze,** for every routine, flat or folder:
  `routine.yaml`'s budget, trigger, worker, autonomy and the rest are in no version's hash, and a
  normal fleets deploy changes them. The recorded manifest does not hold them, so a move cannot be
  refused for them. They are a **record** instead (schema step 33, `routine_snapshots`: per routine,
  the fields as canonical JSON with a hash, `spec.Routine.RoutineFields`):
  - every start compares each routine's loaded fields with its snapshot; a routine with none gets
    one and no event; a changed one gets the new snapshot and one `routine.update` event (actor
    flotillad, via deploy) listing each field that moved with old and new value; an unchanged start
    writes nothing;
  - `-check` reads the snapshots read-only and prints the same per-field diff
    (`routine R: budget {"day_usd":1} -> {"day_usd":2}`), or `routine fields: no snapshot yet` on the
    first deploy after the step; `deploy_fleets.sh` prints them under "routine fields";
  - for a flat v1 that moved, -check adds `versions: R v1 routine fields: identical to the stored
    snapshot` or `changed since the stored snapshot: ...`, with "information only, not a gate":
    nothing is refused for a field, and the operator's go decides. The snapshot is what the running
    flat spec had at its last start, so no second folder is needed;
  - the routine page lists the latest field changes in a short "Changed" card.
- **`flotilla versions rerecord ROUTINE vN --reason R`** (API `POST .../versions/{n}/rerecord`,
  `ActVersion`: an operator or an admin) records the folder as flotillad's fleets folder holds it
  now as the live or previous version's hash and manifest, in one transaction with a
  `version.rerecord` event (old and new hash, the manifest diff, who, why). It is for a deliberate
  change to a frozen version: a routine removed and added again, or a moved flat routine that is not
  provably the same (a provably unchanged move is re-recorded at the start, above). A shadow
  follows its folder by itself and a retired version is history, so both are refused.
  A new store (the e2e's, a first deploy) records the folder recipe from the start:
  `platform/heartbeat` is the first routine shipped in the folder layout, its v1 identical to the
  flat spec it replaces, and its runs' `spec_hash` changes once.

### 4. Acceptance names its evidence (built)

`routine.yaml` (or a flat spec) may declare `acceptance:`, a list from `pairs`, `replay`,
`scenario_eval`; `[pairs]` when absent; every listed kind is required. A promote takes the evidence
given: pair counts (the store's own: the subjects both versions decided on the same input), gate
results (`{name, result: pass|fail,
ref}`; a `replay` kind needs one) and eval-harness run ids with verdicts (`{run_id, verdict:
pass|fail}`; a `scenario_eval` kind needs one). It records the acceptance in force and the evidence
on the `routine_versions` row and in the `version.promote` event, and it refuses a promote that lacks
a declared kind, or whose given evidence holds a failed gate or verdict, unless the operator gives a
reason; the reason is the acknowledgement (`without_pairs` is only recorded). flotilla stores the
verdict. It never computes one: datasets, scoring and decisions stay in eval-harness (RFC-0002
item 9). The CLI takes `--gate name=pass|fail[@ref]` and `--eval run_id=pass|fail`, repeated.

### 5. The lowest autonomy level is `record` (built)

The lowest level, which records the plan and acts on nothing, was called `shadow`; it is now `record`.
Policy's outcome is `record`, a case that closes on a recorded plan resolves `plan_recorded`, and
the stored values moved in one migration (schema step 28; the events log and the case timeline's
text are history and stay as written). **The value routines read does not change:** `FLEETD_STAGE`
stays `shadow` for autonomy `record` (`spec.FleetdStage` maps it, a test pins all three levels),
because triage's dry-run guarantee and the ops routines test that string; only a new version of a
routine may read the new name. A spec may still say `autonomy: shadow`, read as `record` (the
alias); `-check` prints a deprecation note, and the alias goes at step 6. Triage's own dispositions
keep their `stage: shadow`, which the decisions tab labels as v1's word for record.

### 6. A version's stations (step 3)

A station is one model step. A version declares any number of stations with any names; flotilla
gives a name no meaning. A station has a `harness` (an adopted one, or `flotilla`, our in-process
loop), a `model` alias, `prompts` (every text the model reads, each a file inside `v<n>/`, used as
templates whose rendered text is recorded with each call), `tools` (`all`, `read` or `none`) and
`limits`; `models:` is derived from the stations. A check before anything runs (`-check` and at
load) against `fleets/harnesses.json`, the harnesses' capabilities, refuses what a harness cannot
serve. A run receives `FLOTILLA_STATIONS`; `flotillad -stations` prints what a version's run gets,
offline. No model, text or limit belongs in a version's code or its command's flags.

#### Amended 2026-11-20 (step 6): the bugfix chain's stations

The bugfix fix routine is the first to write its v2 on stations. The decisions, for
`fleets/bugfix/fix/v2`:

- **Scope.** Five stations on `harness: pi`: `verdict`, `fix`, `repro`, `advisor` and `review`,
  every pi call of the chain, so that any of them can be moved to another harness by the spec.
  `verdict` and `advisor` have tools `read`; the verdict's model is one of the fix, review and
  advisor stations' (`pi_config` writes the catalog entries of those three).
- **New code beside the old.** `bugfix/fix2.py` is `fix.py`'s chain for a version with stations:
  its models, rules texts, the reproducer's agent text, limits (`timeout`, `max_turns`,
  `max_output_tokens`) and the version's flow limits (`kickback_max`, `review_kickback_max`,
  `test_timeout`, `setup_timeout`) all come from `FLOTILLA_STATIONS`, and a flag that says one is
  refused. `fix.py`, `pi_review.py` and v1's spec are unchanged, so v1's behaviour is byte for byte
  what it was. The spec hash does not cover code, so a version's code is never edited under it.
- **The calls.** The three stations run through `runtime/adapter.py` on `runtime/harness_pi.py`
  with no override (`--no-context-files` only where the station declares `rules`, as v1 did): the
  prompt on stdin, the station's `rules` text as the system text (a review with no tools is not
  given it, as in v1), `--session` for a resume, `NODE_OPTIONS=--max-old-space-size=4096` kept (the
  leaves exported it; the adapter does not).
- **The verdict and the advisor.** `triage_run.sh` and `advisor_run.sh` did more than call pi:
  they built the prompt, read the answer out of the stream, checked its shape, rendered the triaged
  manifest the fix is given and wrote ledgers. `bugfix/triage2.py` does those steps and leaves the
  pi call to the station (the scripts stay, v1 runs them). The text is the scripts' byte for byte:
  the same bash quirks are reproduced on purpose (`read` trims the findings' leading newline, so
  they are glued to the task before them; no touched file is `"\nnone"`), and what the scripts did
  with jq, grep, cut, paste and sed is still run by those tools with the scripts' own text.
  `bugfix/differential.py` runs the real scripts and the port over every scenario, including kick-backs
  with the advisor's findings, the acceptance gap, a verdict that is bare, two-blocked, not JSON,
  or shape-failing, and an advisor that cannot locate; it compares the prompts, the argv and the files
  written (triage.json, shape.txt, advisor.json, the manifests, the ledger, harness.json and the
  arguments of the langfuse push). The allow-list did not grow. Not the same, and stated: pi's
  stdout and stderr arrive as one stream, so `harness.json` holds its lines that are JSON objects
  (split at newlines only, as the scripts' files are) and `harness.err` the rest; the wall cap is
  the station's `timeout` (15m and 10m, the scripts' 900 s and 600 s;
  `TRIAGE_MAX_WALL` and `ADVISOR_MAX_WALL` are no longer read) and a cut is made by the runner,
  not a 5 s poll; the seconds in what the script prints are the port's own; a failure of the extractor's
  python prints one line, not a traceback; `langfuse.env` is sourced for the push only, not for pi.
- **Equal to v1 by the spec's values, not by construction.** v1 has one model for the fix and the
  reproducer, one `--episode-timeout` for both, one rules file for every pi call and one reply
  floor (`--min-output`) for every alias. v2 declares each per station. The chain on stations
  behaves as v1 only because the shipped `fleets/bugfix/fix/v2/spec.yaml` sets the same values on
  every station (and the differential runs the stations equal for what v1 cannot tell apart). Editing
  a station (a different model or timeout for `repro`, rules on one station and not another, a
  different `max_output_tokens`) changes behaviour, and that change needs its own replay before it
  ships. The run's reply floor is the largest `max_output_tokens` of the stations it calls, because
  `pi_config` writes one `models.json` for every alias.
- **The review's endpoint.** v1 sent the review with the worker's provider (`self.provider`), not
  the reviewer alias's own. fix2 sends it to the reviewer alias's endpoint (`flotilla-<endpoint>`).
  The two are the same when both aliases share an endpoint, as in the example (`fix-flash` and
  `fix-reviewer` on one gateway); a version that puts the reviewer on another endpoint changes where
  the review goes.
- **A pi that cannot be started.** The fix and the reproducer were bash leaves, which gave an exit
  code (127 for a missing pi); `run_process` raises instead. fix2 maps a missing pi to 127, a pi
  that cannot be run to 126 and a prompt the pipe cannot carry to 1, for those two calls only, so
  the chain handles them as it did. The review raised in v1 and raises in fix2. A prompt with a
  lone surrogate cannot be written to stdin: v1 crashed on U+D800 too, but passed U+DC80..U+DCFF
  through argv as raw bytes, which fix2 does not.
- **models.json.** The adapter writes `pi/models.json` for the one route of its call, over the file
  `bugfix/pi_config.py` wrote for every alias of the run. Two things follow, and both are decided
  here. The route carries the chain's catalog entry for its model in `route.meta["pi_model"]`, so
  the context window, prices and the reply-limit floor (the stations' `max_output_tokens`, v1's
  `--min-output`) survive: a test pins that the file the adapter writes is the one `pi_config`
  writes for that alias. And the run's full file is put back after every call, however it ends,
  because the verdict and advisor leaves read every alias from it. The alternative, having the
  adapter merge into the file, would change the adapter for every harness and was not taken.
- **Records.** Each call also leaves a version 2 episode file (`station`, not v1's `role`). pi's
  calls and spend have one source, its session files: the file is marked recorded when it is made
  and `spend.episode_cost` counts only the harnesses that are not pi, so nothing is counted twice.
- **Checkpoints.** A checkpoint of one chain is not continued by the other: fix2 names the adapter
  for the repro and review roles in the checkpoint's harness keys, and `fix.load_checkpoint`
  refuses the mismatch in both directions (the run starts fresh and says why).
- **Proof offline.** `bugfix/differential.py` runs the golden scenarios on the chain at the commit
  before the switch (taken from git) and on fix2 and prints every field that differs. What the
  model is sent, the system file and its hash, the tools switches, `--session`, the working
  directory, `NODE_OPTIONS` and the plans are equal; the deltas are an allow-list: the prompt on
  stdin, the provider's name, `PI_OFFLINE` and `PI_SKIP_VERSION_CHECK`, and the models.json
  rewrite. `--no-context-files` is not one: v1 passed it only with a rules file declared (and the
  tool-less review passed it alone), and so does fix2 (`Request.no_context_files` is false for a
  station that declares no `rules`, and pi then loads the repository's own AGENTS.md as before).
  `bugfix/test_seam_fix2.py` runs the seam end to end (S1 to S11) over fix2 on the
  real pi.
- **Acceptance is `[replay]`.** Promoting v2 needs a replay of the installation's recorded cases
  through both versions, with a gate result (section 4). The offline differential is the code's
  proof, not that evidence. The example does not declare it: `acceptance:` is a routine field, so
  writing it into the example's `routine.yaml` changes the routine's hash and breaks the
  move-equivalence and golden-manifest tests that pin v1 as shipped. The installation declares it
  in its own `routine.yaml` when it takes v2 (a promote then refuses without the gate result). v2
  is written, not promoted; v1 stays live and is the rollback (promote v1 back; nothing of v1 was
  edited).

### 7. Harnesses are the platform's (steps 4 and 7)

The harness layer lives in `runtime/`: one adapter per harness, the shared runner and the seams
(`runtime/HARNESS_SEAMS.md`, S1 to S11). Any routine runs any station on any adopted harness. Every
worker image carries every adopted harness. A harness is adopted when four tests pass: unit, seam
end to end (the real CLI, a fixture repository and a scripted model endpoint), a probe on the
installation, and an eval; pi first, then Claude Code, Codex, opencode, DeepSeek Harness and
mini-SWE-agent, one at a time.

### 8. A shadow has no effect on the system (step 2)

A shadow reads the frozen input the live version got and writes only to its own shadow record, in
three layers: flotillad (every row keyed `<fleet>/<routine>@v<n>`, would-be writes as
`shadow_records`, a per-run token resolving each request to the run's version and state), the
worker (no write credential in any form, its own state snapshot, its own model key, its own worker)
and the network and telemetry (reads only where the proxy can tell, `shadow=1` labels). Pairs are
matched per decision subject. An e2e proves it before and after a shadow run, and gates step 5.

As built (step 2): a shadow version runs on a worker declared `shadow: true` (`<worker>-shadow`
unless the routine names one), in the mode that gives it the read environment only, snapshots
read-only and its own state. Its token is flotillad's to call it and is no caller of the workers'
listener. Its run token resolves to the run's key `<fleet>/<routine>@v<n>`: ledger reads are the
live rows as of the live run's input plus its own, ledger writes land in its own namespace, a
decision becomes a `shadow_records` row, and a plan is recorded as "would run X (blocked: shadow)"
and never enqueued: a decision on a shadow's plan and the start of its host execution are refused
in the store. Every store reader of live rows excludes shadow rows, checked by a guard test over
the SQL. A shadow's metrics carry `shadow="1"` and never freshness or last success, its logs carry
`shadow=true`, its spans `flotilla.shadow`, its errors a GlitchTip tag and fingerprint (optionally
their own project), and its proxy is its own. The routine page lists a shadow's pairs (`flotilla
pairs`, `pairs export`). Not yet: remote workers' routines (refused when shadows are on),
per-station texts (step 3).

### 9. Evaluation is first-class (steps 2 and 3)

flotilla owns the recording, the entry point and the input format; eval-harness owns datasets,
scoring and decisions. The episode format is shared: eval-harness's transcript schema defines the
generic episode, and `runtime/episode.schema.json` (one station's recorded run) is a compatible
superset of it. flotilla vendors a pinned copy of the generic schema under `runtime/testdata/` and a
test validates every episode against both (agreed with eval-harness and its owner, 2026-11-18);
`runtime/input.schema.json` is the frozen input, also a scenario's start, optionally with recorded
tool results; `flotillad -stations` and one command run a version's own `run:` on a given input in
the shadow worker, with a models config of its own and recorded tool results standing in for tools
(a call with no recorded result fails, never sent live).

#### Amended 2026-11-27 (RFC-0016): a pinned block counts as the version's code

A routine folder may be generated from a flow's step (`flotilla flow expand`), and the generated
folder is committed. A version's hash is still the files of its folder (section 3), and nothing
about the freeze, shadows, promote or rollback changes. The one addition: a block pinned by a step
(`use: name@n`) is part of the version's code, reached through the folder's command, and it is
never edited under a pinned number. An edit would change what the pin expands to, and `flotillad
-check` refuses a committed folder that differs from the expansion.

### Build order

| Step | What | State |
| --- | --- | --- |
| 1 | routine and versions: the layout, states, controls, freeze, the version on every record, the routine page, the rename, acceptance and its evidence | **built** (the e2e covers the full lifecycle on a real stack) |
| 2 | shadows with no effect: the per-run token, the shadow record, the worker split, telemetry labels, the frozen input schema, pairs | **built** (unit, integration and the e2e: a hostile shadow changes nothing on the live side; remote workers' routines cannot be shadowed yet) |
| 3 | stations: the format, `fleets/harnesses.json`, `FLOTILLA_STATIONS`, `flotillad -stations`, the episode schema, the offline entry point | **built** (unit, integration and the e2e: a station version's texts per call, its shadow and pair, its marks, `flotillad -stations` and an offline run with recorded tool results; see [history 0005](../history/0005-v2-steps-3-4.md)). The superset relation with eval-harness's generic episode schema is pending: that schema does not exist yet, so none is pinned and the validator takes a list of schemas |
| 4 | the harness layer in `runtime/`: the adapter interface, pi's adapter, the seams | **built** (the seam end-to-end runs on the real pi 1.0.0 and, in CI, on a fake harness; pi 0.80.10, the image's version, is not tried) |
| 5 | the example fleets move to this format; the e2e covers versions, shadows, rollback, backward-readable state and the no-effect test | **built** (every example is a folder, proven equal to its flat spec; triage on a station; the examples catalogue and `run_tokens: required`, [ADR-0021](ADR-0021-examples-catalogue-and-run-tokens-default.md); the e2e's no-effect matrix over the example routines on the `ops-read` worker, run alone as the required `no-effect` check with four mutants that must go red; see [history 0006](../history/0006-v2-step-5.md)). Not in the matrix: the routines on the `bugfix` and `ops-act-host` workers (no shadow worker in the stack; a remote worker's routine cannot be shadowed), and the example's offline run is heartbeat v2, not triage's cycle |
| 6 | the installation moves its routines (each current spec its v1, live, identical: a provably unchanged move is re-recorded at the start) and writes its v2s | **in progress**: the moves are built (history 0007); the bugfix fix routine's v2 (stations `fix`, `repro`, `review` on pi, `bugfix/fix2.py`) is written and proven offline, acceptance `[replay]`, not promoted (see the amendment under section 6) |
| 7 | harnesses adopted one by one | specified |

## Consequences

Positive:

- A new version runs in shadow (from step 2) and goes live on the operator's word, with the
  evidence it declared, and a rollback is one move because the previous version's folder is frozen.
- A run, a call, a plan, a ledger row and a case event say which version made them, so a
  comparison and a rollback read from records, not from memory.
- No installation has to move to benefit: a flat spec is v1. The shipped `platform/heartbeat` and
  the e2e's `e2e/versioned` are the folder layout's first routines.
- The rename removes the collision between a version that runs in shadow and an autonomy level of
  the same name, without touching what routines read.

Negative:

- The store grows by schema steps 26 to 29 (`routine_versions` with its promote evidence, the
  version on every record, the rename, the evidence column), and the freeze makes a harmless edit
  of a live or previous folder a failed deploy; the error names the files so the fix (a new number)
  is plain.
- The deprecated alias `autonomy: shadow` lives until step 6.
- A shadow that has not run (shadows off, or no shadow run finished) has no pairs, so the default
  acceptance is missing and a promote needs the operator's reason.
- Moving an already-live routine to the folder layout changes its recipe: the start re-records it,
  with the comparison as evidence, when every recorded key and file is equal, and refuses it, naming
  the difference, when not (ship a new number, or `flotilla versions rerecord`); a flat routine's
  own edits need nothing.

Neutral:

- **Rolling the image back** past this change is not a version control: the store refuses an older
  binary on a newer schema (`errNewer`), and the undo is the pre-deploy store snapshot
  (`deploy/server/store_snapshot.py`) with the previous image. The e2e migrates an old, real-sized
  store (`deploy/e2e/old_store.py`) and checks the latest schema is reached, the rows are all
  there and no `shadow` value is left; before a deploy of a schema step the same image's `-check`
  and a migration run on a copy of the real store, read-only on the original.
- Non-goals: flotilla does not promote on its own, does not score a comparison, and never edits a
  live version or its own playbooks at runtime.

## Alternatives considered

- **A version as a field inside one spec file.** Rejected: a version changes code, texts and
  limits, which the folder hash covers and one file's hash cannot name by path; a freeze failure
  must say which file changed.
- **Freeze the live version only.** Rejected: a rollback to a previous version that changed since
  it was live is not a rollback.
- **A promote that inherits the routine's autonomy.** Rejected: it loosens in silence. The operator
  chooses the level at every promote and every rollback.
- **Keep `shadow` for both the autonomy level and the version state.** Rejected: two meanings of
  the word in one UI. The state keeps it; the level is `record`, and `FLEETD_STAGE` keeps the old
  string for the routines that test it.
- **Compute the comparison's verdict in flotilla.** Rejected: scoring belongs to eval-harness;
  flotilla records the evidence and the verdicts it is given.
