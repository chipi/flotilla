# Homelab carry-over backlog

Open fleet and flotilla items moved here from agentic-ai-homelab `docs/wip/fleet-items.md` and
`docs/wip/flotilla-items.md` on 2026-12-12 (both last edited 2026-11-17, after the fleets left the
homelab on 2026-11-16). The originals, at homelab commit eee237a:
[fleet-items.md](https://github.com/chipi/agentic-ai-homelab/blob/eee237af66f7e9cb8fc525fe68b8700f266b4074/docs/wip/fleet-items.md)
and
[flotilla-items.md](https://github.com/chipi/agentic-ai-homelab/blob/eee237af66f7e9cb8fc525fe68b8700f266b4074/docs/wip/flotilla-items.md).

Wording, dates and links are the originals'. Paths such as `signal-fleet/`, `bugfix-fleet/` and
`fleetd/` exist in this repo at the same place unless marked "(path as in the homelab, 2026-11)".
`~/signal-fleet/` paths are the mini's retired fleet checkout. Items marked "Operator" are the
operator's decisions. Done and superseded items, and the homelab's own items (X3 assistant, DGX, the
Langfuse judge), were not moved. Strike an item when it is done, don't delete it.

## Triage fleet (Fleet 2)

Where each fleet stands: [fleet architecture, Rollout
status](https://github.com/chipi/flotilla/blob/main/docs/history/homelab/fleet-architecture.md#rollout-status).

- [ ] **Client-side corroboration probe** (Umami) for front-end signals.
- [ ] **No CI covers `signal-fleet/`.** No workflow's paths include it; 6a59983 (the open-only
      count) got 0 checks. Its only gates are `deploy.sh`'s on the mini. *(2026-12-12:
      `.github/workflows/ci-fast.yml` now lists `signal-fleet/mvp/` in its images filter; whether
      tests run on it is not checked.)*
- [ ] **`muted-class` label** for bugs whose fingerprint keeps changing (guide, Known gaps; now
      `docs/operations/triage.md` "No way to mute a fragmenting bug").
- [ ] **Seeded-defect fixtures**: `signal-fleet/EVAL.md` calls them "still the thin spot".
- [ ] **Ground-truth labels for STAGING-2/3/4**
      (`signal-fleet/reference/glitchtip-ORRERY-STAGING-*.json`, `ground_truth.disposition` is null)
      (path as in the homelab, 2026-11).
- [ ] **Escalations with no issue filed:** 3 of the 9 escalations of 2026-10-28..11-04 (LiteLLM key
      errors, 2026-11-01 15:13, 15:23, 16:33 UTC) have no row in `filed.tsv`. Why the fleet
      escalated without filing is not known. check: `grep -c "" ~/signal-fleet/results/filed.tsv`
      against the escalate rows' fingerprints.
- [ ] **(fleet session) See the shipped brief change live.** Prompt `219b34bf` (a failed dynamic
      import or service-worker load is filed, not dismissed) deployed 2026-11-04 16:30 UTC
      (`8213775`); no decision used it in its first hour. check: `awk -F'\t' '$11=="219b34bf"'
      ~/signal-fleet/results/dispositions.tsv | wc -l`, then the escalation share of the week after
      against the week before. Measured effect: `signal-fleet/EVAL-LESSONS-0.6.0.md` section 7.
      *2026-11-17: the brief has changed since (prompt `d99c9ab6`, flotilla 3859d3c), and decisions
      are on flotilla's ledger; the live counts are ROADMAP T0.4's decision-mix report, the
      confirmation M4.*
- [ ] **(fleet session) A held-out set.** Every r4 change was designed and measured on the same 65
      labelled decisions. The decisions captured exactly since 2026-10-29
      (`~/signal-fleet/results/probes/`, 75 on 2026-11-04, about 15 of them Orrery) need labels
      (outcome rules first, the operator on disagreements) before the next change is confirmed on
      them. *2026-11-17: split fixed, D = 2026-11-07T00:00Z (fleet-eval-data
      `projects/triage-heldout/SPLIT.md`); outcome labels mature from about 2026-11-20; the
      confirmation is ROADMAP M4.*
- [ ] **(fleet session) Parked: the client-noise gate** (`01226ca`, branch `fleet/noise-gate`, not
      pushed; the branch was a homelab branch). The gate's marker works; the brief around it made 4
      real problems cleanup/dismiss in 1 of 3 passes. A smaller version (the gate, extension and
      old-browser classes, no mirrored-bundle sentence) is to be confirmed on the held-out set, not
      on the 65 it was designed from.
- [ ] **(fleet session) Parked: a stale-client rule in filing** (an event from a build older than
      the fix's close is not a reopen). 3 of the fleet's 63 real reopens/regressions are that case;
      GlitchTip's releases cannot tell which build was live (it records a release on its first
      event), so it needs deploy history. Corpus freezer: `freeze_stale_client.py`, in the private
      repo chipi/fleet-eval-data `projects/stale-client-rule/` (moved 2026-11-05).
- [ ] **(fleet session) The eval-harness feedback log's open entries** ([eval-harness feedback
      (fleet)](https://github.com/chipi/agentic-ai-homelab/blob/eee237af66f7e9cb8fc525fe68b8700f266b4074/docs/wip/eval-harness-feedback-fleet.md)):
      each marked open or recorded there is followed up with the eval harness session, the 0.8 beta
      included.
- [ ] **Operator: cleanup autonomy** (track A3): cleanup still waits for the operator.
- [ ] **Operator: one label to check, ORRERY-PROD-S** (`TypeError: Failed to fetch`, labelled real
      because its issue closed as fixed). Two other `Failed to fetch` decisions are labelled noise:
      a real fix, or an umbrella close?

## Bug-fix fleet (Fleet 1)

Paused by the operator after one real batch.

- [ ] **Resume B1/B2** (shadow on the real backlog, then PR mode), and **B3**: add podcast_scraper
      next to orrery in `fleetd/deploy/chain.json` (path as in the homelab, 2026-11; no
      `fleetd/deploy/` here on 2026-12-12).
- [ ] **Per-vertical OpenRouter keys** (pi / opencode / fleet). Intended since 2026-07-26, never
      done: only 2 OpenRouter keys exist (2fb91ee; `openrouter-spend.sh`).
- [ ] **Langfuse span emission is a stub** (`bugfix-fleet/src/observability/langfuse.ts:22`
      `TODO(langfuse)`). Gateway-side traces exist since e4e396f; the chain's own spans don't.
- [ ] **Structured-output retry policy for flash workers** (`BAKEOFF.md:603`): about 1 in 11
      structured outputs flake; a flash fleet collects silent `stuck` chains without it.
- [ ] **Flash worker under the kick-back/advisor path is unmeasured** (`BAKEOFF.md:891`).
- [ ] **A test for `fleet/dispatch.ts`.** The vitest suite exists since 98420f6; dispatch routing is
      the named target still without a test.
- [ ] **pi/opencode worker adapters are skeletons** (`piAdapter.ts`, `opencodeAdapter.ts`): real
      harness integration is its own work item.
- [ ] **Split advisor consultation** (redirect to glm, confirm to flash), deferred on 2026-07-26;
      `fleetd/chain.go` still has one advisor.

## From the agent platform evaluation (2026-11-08), input for the next cycle

The evaluation that chose flotilla (closed 2026-11-17; kept here as [history
0000](https://chipi.github.io/flotilla/history/0000-origin-evaluation/)). These are what flotilla's
RFCs, ADRs and routines did not cover, as checked on 2026-11-17. Already covered:

- A1-A3 and most of A4 (seo/search-console, seo/site-check);
- A6 and A7 (RFC-0012, seo/traffic's referrers);
- B1 (triage) and the B2 post-incident review (ADR-0016);
- the runtime choice (ADR-0001: no Hermes, no OpenClaw, for now);
- per-routine model policy (RFC-0002 §3);
- Google access (a service account);
- where findings live (the ledger).

- [ ] **Search Console's BigQuery bulk export is not started.** It has no backfill: Search Console
      keeps 16 months, then the data is gone. Neither flotilla nor homelab mentions it.
      *(2026-12-12: still only in `docs/history/0000-origin-evaluation.md` N14.)*
- [ ] **Operator: Bing Webmaster data** (clicks, impressions, position by API key). site-check only
      checks that Bingbot may crawl; whether to add Bing was never decided.
- [ ] **A4, the rest of a crawl audit:** broken links and redirect chains across the site.
      site-check covers fixed pages and one sampled page per prefix.
- [ ] **A5 content and refresh proposals** (what a page should add, which new page is worth
      writing). Not in RFC-0012.
- [ ] **Phase 4 of RFC-0001 §9 is not built:** `ops/daily-brief` (the Hub briefing job still runs
      from homelab) and `ops/postgres-review` (still a scheduled prompt). There are no routines for
      either.
- [ ] **B3, investigating a slowdown or an incident** (traces, logs, metrics). Only the
      after-the-fact review exists (ADR-0016).
- [ ] **B4, capacity and cost watch** (mini memory and disk, spend per key) as routines with
      proposals. Today spend shows in the UI and the alerts, and capacity has no routine.
- [ ] **C3 a cross-domain weekly digest** (sites, infra, home, spend), **C2 home**, and **D product
      insight** (Umami funnels and feature use, interpreted). None is planned.
- [ ] **When to revisit an agent runtime:** the evaluation's Phase 0 (OpenClaw first, Hermes as the
      challenger, beside a plain routine on the same candidates, for A5 and B3 work). ADR-0001
      rejected both "for now" and names no trigger to look again.
