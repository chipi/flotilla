# RFC-0018 — Hosts: observe, diagnose, act

**Status:** Accepted for building (the operator, 2026-12-02: "document this approach of 3 layers
and apply it to our existing code"; build all of it for all hosts).

**Builds on:**

- [ADR-0006](../adr/ADR-0006-node-agent.md): the host agent, its allowlist, ceiling and limits;
- [RFC-0016](RFC-0016-blocks-and-flows.md): blocks and flows; the operator fleet's steps;
- [RFC-0017](RFC-0017-performance-watch.md): a watch of a ranked cost list;
- [the health contract](../wip/health-contract.md): one readiness route per system.

## 1. Why

On 2026-12-02 an alert said the X3's CI disk was under 15% free and pointed at its dev Docker
engine. The homelab session's triage found something else:

- **the trend, not the level:** 31% free on 11-27, 14% on 12-02, about 320 GB in five days. At the
  fastest day's rate the disk had about one day left. A fixed threshold fires when little time is
  left;
- **growth by directory and by date:** a snapshots folder of another project, not the engine the
  alert named;
- **the right size:** the disk is btrfs and most snapshots are reflink copies. `du` said 1,271 GB,
  `btrfs filesystem du` said 464 GB exclusive, which is what a delete would free;
- **the right output:** a finding routed to the owning project with its evidence, not a cleanup.

flotilla's disk flow had none of this: a fixed 10% threshold, a `du`-blind view, and a cleanup as
its only action. Each host also has its own ad hoc access: an ssh wrapper for the DGX's GPU mode,
GitHub workflows for prod's chores, a host agent only on the mini. This RFC sets one model for
every host.

## 2. The three layers

| Layer | What | How | Trust | Owner |
| --- | --- | --- | --- | --- |
| **Observe** | what every host reports, all the time | the installation's collectors into its metrics and logs | read; no approval | the observability stack (the homelab session) |
| **Diagnose** | what a case needs to know now and is not worth collecting all the time | a host agent's **read** actions, run by an investigate step | read; runs without approval, within the host's limits | flotilla, with each host's allowlist in the private fleets |
| **Act** | a change on a host | a host agent's **write** actions, from a plan | held at propose; earns auto per action per host (ADR-0008) | flotilla, with the operator's approval |

Rules that follow:

1. **Detection never needs an agent.** Monitors read only layer 1. A host with no agent is still
   watched.
2. **A trend is a layer 1 query**, so the collectors carry what trends need (§3).
3. **A read cannot change anything.** It is an exact argv the host lists, unprivileged, with fixed
   or enum arguments, a timeout, a rate limit and capped output. Only that makes it safe to run
   without approval.
4. **A write is a plan.** Nothing about acting changes: the registry, policy, the plan's hash, the
   host's own precondition check at execution, the verify step.
5. **One host agent, deployed the same way everywhere** (the operator, 2026-12-02): one binary and
   one installer for every host; a host differs only in its config (its reads, its writes, its
   ceilings), kept per host in the private fleets. Ssh wrappers and one-off workflows become
   allowlisted actions over time.
6. **Sizes that predict a delete are exclusive bytes.** On btrfs or ZFS that is the filesystem's
   own accounting (`btrfs filesystem du`), never `du`. Even that is an upper bound where the
   filesystem keeps snapshots: on the X3 (2026-12-02) deletes of 405 GB exclusive freed 94 GB,
   the rest pinned by the root's snapper snapshots. A finding says so whenever snapshots exist.

## 3. Observe: what the collectors carry

Already there on every host this installation watches: filesystem free and size
(`node_filesystem_*`; on the X3 its own whole-filesystem series), GPU mode and processes on the
DGX, service checks, CI runner metrics, and **container engine usage** per engine (images, build
cache, volumes, from `docker system df`: `docker_engine_*{box, engine}`, on the mini and hourly for
the X3's dev engine; the CI runners' engines per runner).

One addition, the observability stack's (the homelab session, 2026-12-02: it does not exist yet):

- **disk usage by directory:** the top directories two levels under fixed roots (`/home`, `/work`,
  `/var/lib/docker`, a host's data paths), capped to the top N per root so the series stay
  bounded; exclusive bytes where the filesystem shares extents. Hourly with a timeout, or a cheap
  first pass, not every 15 minutes: one `btrfs filesystem du -s` of a single snapshots folder on
  the X3 took several minutes.

Live on one btrfs host since 2026-12-02 (the homelab session, with the operator's go):
`host_dir_bytes{box, root, dir, kind}` (`kind` `total` or `exclusive`, the top 20 per root by each),
with `host_dir_scan_complete`, `_seconds` and `_timestamp` per root. One sample an hour, so a reader
uses `last_over_time(...[2h])`; a scan that hit its cap reads `complete` 0 and its sizes are partial.
It calls `btrfs` only, so other filesystems, and roots that need root, are not covered yet.

flotilla's monitors use them as they use any series, and an investigate step reads them with its
existing `series` probe: where the growth is needs no host agent.

## 4. Diagnose: a read class on the host agent

A host's allowlist (ADR-0006 §5) gains a class per action: `read` or `write` (the default, today's
behaviour). A `read` action:

- runs no `sudo`; its argv takes no parameter, or an enum the host lists;
- is called by an investigate step as a probe (`host_read`), next to today's `metric` and `series`,
  on the case's own host only;
- is signed and logged like any execution, with its own rate limit, timeout and output cap;
- goes through no plan and no approval: the host's `read_ceiling` (`auto` or `off`, a new host:
  `off`) decides whether reads run at all.

What a compromised flotillad gains is the listed reads, at the listed rate. Reads whose output
could carry a secret (an environment, a config file) are not listed.

"No `sudo`" is not enough on its own (the infra session, 2026-12-02): membership of the `docker`
group is root-equivalent, and `docker system df` needs it. The agent's user is in no group that
grants root (`docker`, `wheel`, `sudo`, `lxd`, `disk`), and a read never calls a container engine
or its socket. Anything that needs one is written by a root-owned timer to a file the read
returns (on prod, the engine's usage as `docker system df --format json`).

ADR-0006 is amended for the class and `read_ceiling` when the first read ships.

## 5. Act: unchanged

Write actions are today's. What changes is that more of them get a host to run on: the X3 (cleanup
only through a matched SOP), the DGX (the GPU mode, replacing the ssh wrapper), prod (the chores the
infra session listed, at propose permanently for anything irreversible).

## 6. A disk case, end to end

1. **Observe:** `metric-monitor@3` fits free bytes over 24 hours and opens a case when the
   projected time to full is under 72 hours, or free is below the floor (10%). A host with no data
   is unknown: its case stays open.
2. **Diagnose:** the investigate step reads the directory series for where the growth is, then the
   host's read actions for what is inside (exclusive sizes, ages, the engine's usage).
3. **Route:** a known path maps to its owner (knowledge in the private fleets). The case carries the
   finding: time to full, the growing paths with their exclusive bytes, the owner.
4. **Act:** a matched SOP plans a cleanup, held at propose. Otherwise the finding goes to the owner;
   how that meets the triage fleet's filing is §8's open question.

## 7. Applied to today's code

| Today | Layer | Change |
| --- | --- | --- |
| `metric-monitor@2` (disk, fixed threshold, no data reads as clear) | observe | `metric-monitor@3`: rate trigger, floor, unknown on no data, time to full in the case |
| `service-monitor@1`, `ranked-watch@1`, `health-probe@1`, the backup monitor | observe | none |
| `sop-investigate@4` probes `metric`, `series` | diagnose | a `host_read` probe, after the read class exists |
| `disk.cleanup_known` (record) | act | stays; planned only when an SOP matches |
| `dgx.gpu_mode_prod`, `dgx.wait_for_holder` (record) | act | a DGX host agent runs the mode switch, replacing the ssh wrapper |
| the mini's agent (`backup.rerun`) | act | none; its config gains `read_ceiling: off` |
| none on the X3, DGX, prod | all | an agent each; the X3's first |

## 8. Open questions

- **Routing to an owner and the triage fleet.** The triage fleet turns alerts and errors into
  issues in a project's repo. An operator case's finding with an owner is close to the same thing.
  Whether a routed finding goes through triage's filing (its gates, its dedup) or a filing step of
  its own is the next decision, after the read class.
- **Collectors on the laptop.** The X3's run as the homelab repo's user units (a per-directory
  step fits there); the laptop has none.
- **Snapshot usage needs root.** What snapshots pin (rule 6) is not readable by an unprivileged
  read: a privileged collector, or a write-class action held at propose, would carry it.
- **Prod** (the infra session's recommendation, 2026-12-02, for the operator to decide):
  - one write action only: removing images that no compose project on the host references, by an
    exact argv (never a prune, never volumes), skipping any image built on the host, since it
    cannot be pulled again;
  - a media sweep that deletes after comparing with the cold copy stays the reviewed workflow,
    which the agent dispatches dry first; a real run is at propose;
  - pruning a migration's undo copies stays at propose permanently, and waits until a verify
    result is stored;
  - read-only workflows (a backup dry run, a capacity check, a corpus inspection without writes)
    could be dispatched; deploys, terraform, snapshots and restores stay operator-run.

## 9. Steps

1. `metric-monitor@3`, replayed on 30 days of every host before it ships (AGENTS.md rule 3).
2. The directory collector (the observability stack's; the engine collector exists).
3. The read class: hostcfg, the agent, the probe, the ADR-0006 amendment, with a review.
4. The agent on every host (the mini, the X3, the DGX, prod, the laptop): the same build and
   installer, a config per host, the reads first. Each install needs sudo on its host, so the
   operator runs it.
5. Routing, with the triage fleet (§8).
6. The host check (§10): the static checks, the CLI and the Hosts page, then the probe read, then
   the e2e.

## 10. Checking each layer of a host (amended 2026-12-03)

The operator, 2026-12-03: "we have 3 levels for agent, and we need a way to check each layer, and
somehow report on it in UI". Installing the agents on three hosts showed why: whether a host is
covered was answered by hand, one query and one tool at a time.

**One check per host, three verdicts.** flotillad computes, for each host it knows, one verdict
per layer, `pass`, `fail` or `unknown`, each with the evidence it rests on and when it was
taken. `unknown` is never shown as a pass.

| Layer | Passes when | Evidence |
| --- | --- | --- |
| Observe | the host's metrics instance (flotillad.yaml `host_metrics`) has a `node_filesystem_avail_bytes` sample newer than 5 minutes; a host with no instance, or no metrics URL, is `unknown` | the newest sample's age |
| Diagnose | the agent is connected; its certificate has more than 7 days left; its `read_ceiling` is `auto`; every read an enabled routine declares (`HOST_READS`) that this host lists is a `read` action; the host's last read (a case's, a probe's or flotillad's scheduled one) succeeded within `host_read_within` (24 hours), else `unknown` | the connection fields, each declared read against the allowlist, the last read's execution id |
| Act | every write action on the host's allowlist has no failed last execution; an action never run is listed, not failed | each write action with its last execution's status and time |

The agent's hello gains each action's class and the host's `read_ceiling` (an added field: flotillad
is deployed before the agents are upgraded). An agent that does not report them needs no upgrade
for its host to pass (amended 2026-12-03): a read that ran within 24 hours shows the host runs reads,
as `read_ceiling: auto` would, and flotillad's own registry names the writes it plans. With no such
read, `read_ceiling` stays `unknown`; an action of no reported class that the registry does not name
is listed, not judged.

- **Where it is computed:** in flotillad, from what it already holds (the hosts table, the agent's
  allowlist as reported at connection, the loaded routines, the executions) and one metrics query
  per host. It is a read: it changes nothing and plans nothing.
- **When:** on demand (`flotilla host check [NAME]`, the Hosts page). It takes no ledger row.
- **The probe read** is the one new path. An operator (the UI, the CLI; `ActHosts`, never an
  agent, never MCP) asks a host for one of its `read` actions by name. flotillad signs it like a
  case's read (`Approved: read`), the host decides as it does for any read (its `read_ceiling`, its
  allowlist's class, its rate limit), and the result is stored as an execution with no case and an
  event `host.probe` naming the operator. Its output is shown once and only its hash is kept, as
  for a case's read. §4 said reads come only from a case's investigate step; this adds the
  operator, for a read only, with the same limits.
- **Reported:** the Hosts page shows the three verdicts per host, each linking to its evidence, and
  a probe button per read action. `flotilla host check` prints the same, one line per layer, and
  ends `HOST CHECK PASS` or `HOST CHECK FAIL` (an `unknown` is not a pass).

**Amended 2026-12-03 (scheduled reads, intermittent hosts, a gauge).** The 24-hour window above
made a host's diagnose layer `unknown` a day after the last probe, since nothing ran reads on a
clock, and made a laptop that sleeps fail for sleeping. Four changes:

- **A third read source: flotillad's scheduled read.** For each enrolled, unrevoked, connected host
  (never a remote worker's link), flotillad runs one read when the host's newest read with a result,
  from any source, is older than `host_read_interval` (default 1h; above 0 and at most
  `host_read_within`). It looks every minute and at once when a host connects, so a host that wakes
  is read promptly and never more than once per interval; a flotillad restart sends at most one per
  host. The action is the first `read` on the host's reported allowlist whose argv takes no
  parameter, `host.uptime` first; a host with none is not read and flotillad logs a WARN, once. It is
  signed as a read, like the probe (same key, same link, `read-` execution ids), and the host decides
  as it does for any read. Its actor is `flotillad`, not an operator: no API route, MCP tool or
  agent reaches it. The ledger gets a `host.read` event (actor `flotillad`) only when the outcome
  changes for a host (its first result since the start, or a move between ok and not ok), not every
  hour; every read is still an execution.
- **Configurable windows.** The 24 hours become `host_read_within` (default 24h).
- **Intermittent hosts.** A host named in `hosts_intermittent` (a laptop; a remote worker's link is
  marked `intermittent: true` on the worker instead) never raises `not_connected`, and while it is
  not connected the check judges it as of its last contact: the connection line passes as
  `offline (intermittent) since <last contact>`, the newest sample's age and the last read's age are
  measured from that contact and not from now, and a read from before the sleep still counts. Offline
  longer than `host_offline_max` (default 7d) the line fails as `offline (intermittent) for over 7d`.
  A connected intermittent host is judged like any other. The certificate is still judged as of now.
- **A gauge.** flotillad pushes `flotilla_host_check{host,layer}` every five minutes, from the same
  code as the API (layer `all`, `observe`, `diagnose` or `act`; 1 pass, 0 fail, -1 unknown; revoked
  and unenrolled hosts and worker links are not exported).

A fifth host alert goes with them (ADR-0006 §10): `version_behind`, raised at ERROR for a connected
agent that runs another version than flotillad for more than 15 minutes (counted from its connection
or flotillad's start, the later) while flotillad carries a signed agent build. flotillad does not know
an agent's platform, so any signed build counts. It clears when the versions match; an intermittent
host that is offline is not connected and not judged. `flotillad -check` names the platforms it
carries signed builds for, and `deploy.sh` refuses an image whose `-check` says it has none.

**What a pass does not prove.** Observe passing does not prove a monitor would open a case: no host
is below a threshold on the day of the check. That is proven by a drill (a recorded case at
record), not by this check. Act passing proves the allowlist and past runs, not that a planned
action would be approved or would succeed now.

**A finding from building it:** a host read is refused to a routine at `record`
(`internal/api/hostread.go`, "it reads no host"). An investigate step that declares `HOST_READS`
must run at `propose` for its reads to run; for disk that is safe, since its only action
(`disk.cleanup_known`) is record-only.

## Not covered

- Logs as a diagnose source: an investigate step reads metrics today, not logs.
- Windows or other operating systems: the agent builds for Linux and macOS.
- Hosts this installation does not run (a cloud service's own machines).
