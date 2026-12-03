# Deployment

**Status:** the control plane in Docker is accepted in [ADR-0002](../adr/ADR-0002-run-in-docker.md)
(2026-11-08); workers per role in [ADR-0005](../adr/ADR-0005-agent-pipeline.md); host agents are
in [ADR-0006](../adr/ADR-0006-node-agent.md) (2026-11-09).

A flotilla installation has two parts:

- **the control plane:** flotillad, the workers and the egress proxy, as one Compose stack on one
  host;
- **host agents:** `flotilla-host` on each host flotilla may change, installed by the operator with
  `deploy/host/install.sh` over SSH.

```mermaid
flowchart TB
    subgraph CPH["Control plane host (Docker)"]
        F[flotillad<br/>volume: state<br/>no fleet secrets, no Docker socket]
        subgraph Internal["internal network, no route out"]
            WT[worker-triage]
            WR[worker-ops-read]
            WA[worker-ops-act-host]
            WO[workers for other roles]
        end
        E[egress proxy<br/>allowlist per worker]
    end
    subgraph H1["Host A"]
        NA[flotilla-host<br/>actions + connector<br/>dedicated user, SQLite store]
    end
    subgraph H2["Host B"]
        NB[flotilla-host<br/>actions]
    end
    Op([Operator workstation<br/>CLI, root CA offline])
    F -- start runs --> WT & WR & WA & WO
    WT & WR & WA & WO --> E
    E --> Out[(model endpoint, sources)]
    NA & NB -- outbound mTLS --> F
    Op -- deploy/host/install.sh, over SSH --> NA & NB
    NA --> Slack[(Slack, Socket Mode)]
```

## Workers per role

One worker per **role**, not per fleet: a role is a set of credentials, a toolchain, and the writes
its routines may plan.

| Role | Credentials | Runs |
| --- | --- | --- |
| `triage` | alerting and error tracking read, issue filing, the triage model key | the triage fleet |
| `ops-read` | read-only metrics, logs, traces; read-only database queries | Ops diagnosis, briefs, reviews |
| `ops-act-host` | none for hosts: the only role whose routines may plan host writes; flotillad signs them, host agents execute (ADR-0006) | Ops remediation routines |
| `ops-act-repo` (later) | a GitHub App limited to config repos | config changes as PRs |
| `marketing` | the sites it checks (its own proxy, `egress-seo`); later Search Console and Umami read | the seo fleet (RFC-0012) |
| `bugfix`, `bugfix-fix`, `bugfix-fix-api` | `bugfix` (intake, PR check) no model key; each fix routine's worker only its own LiteLLM key; git, Node, Python and pi; no GitHub write; their own egress proxy (GitHub, the npm and Python registries, LiteLLM). They run on another machine as remote workers ([RFC-0011](../rfc/RFC-0011-remote-workers.md)) | the bugfix fleet's intake, fix and PR check ([RFC-0010](../rfc/RFC-0010-bugfix-on-the-platform.md)) |
| `bugfix-act` | the bugfix GitHub App's key; no model key, runs no repo code | the bugfix fleet's `open-pr`, after a person approved a PR |
| `knowledge-refresh` (later) | read access to knowledge sources | refreshing and indexing knowledge |

- **No Docker socket in any container.** The host agent reaches its host's Docker through the
  engine's own user (ADR-0006 §6). Workers are long-running; each run is a process in its role's
  worker.
- **Each worker has its own memory and CPU limits** and its own egress allowlist.

## The shadow worker

Shadow versions run on a worker of their own (`worker-triage-shadow`, compose profile `shadow`),
declared `shadow: true` in `flotillad.yaml`. It holds its own worker token and the read
environment only, mounts the live worker's snapshots read-only and keeps its own state, has less
CPU and memory than the live worker and a low CPU weight, and reaches the network only through its
own proxy (`egress-shadow`), so its requests are in a log apart from the live proxy's. See
`deploy/compose/README.md`.

## Host agents

- **Installed by the operator:** `deploy/host/install.sh install <ssh-target>` over SSH with the
  operator's key. It
  copies the binary for the host's platform (v1: built by the operator from a tagged commit; signed
  CI releases before the second host), creates the dedicated user, writes the service unit (systemd
  or launchd) and the host's allowlist, generates the sudoers file (checked with `visudo -c`), and
  enrols the agent with a one-time token.
- **Upgrades follow flotillad** (ADR-0006, amended 2026-12-03): an agent at another version than
  flotillad's fetches flotillad's build for its platform over its connection, signed in CI with the
  release key, and installs it through its one updater sudoers line (`flotilla-host update`, which
  checks the signature, the platform and that the build is newer); it then restarts. Deploying
  flotillad is the only step, with no root by hand. `install.sh upgrade` is for a config change,
  and once for each agent from before this. A machine's remote workers follow too: a link
  refused for its version writes flotillad's tag, and the machine's `follow.sh` (user units, no
  root) checks out that commit and restarts the stack (`deploy/remote/README.md`). `flotilla host
  list` shows each agent's version, last contact, clock offset, certificate expiry and allowlist
  hash. `flotilla host revoke` cuts an agent off in flotillad alone; `install.sh remove --force` also
  uninstalls (without `--force`, remove refuses an enrolled agent: use `upgrade` for a new binary
  or config).
- **Checked per layer:** `flotilla host check [NAME]` and the Hosts page give each host a verdict
  for observe, diagnose and act (pass, fail or unknown) with its evidence (RFC-0018 §10). Upgrade
  flotillad before the agents: the agent's hello reports each action's class and its `read_ceiling`,
  fields an older flotillad refuses. An operator proves the diagnose layer with a probe read
  (`flotilla host probe NAME ACTION`, or the host's Layers tab): one read action, recorded as an
  execution with no case and a `host.probe` event; its output is shown once.
- **Connects out:** the agent opens one connection to flotillad's host endpoint; nothing on the host
  listens. Which network carries it is the installation's choice (a VPN, a private
  network); mutual TLS is required on any of them.
- **The host's allowlist** (exact command templates per action, each with a rate limit, and the
  host's autonomy cap) lives in the installation's private config, is reviewed like code, and is
  installed with the agent.

## Keys and custody

| Key | Where | Used for |
| --- | --- | --- |
| Root CA | offline, with the operator | signs the intermediate; never on a host |
| Intermediate CA | flotillad's secrets volume | issues short-lived certificates to host agents |
| Execution signing key (Ed25519) | flotillad's secrets volume | signs every execution; host agents hold the public key |
| Release signing key | CI's secret store, from the second host (v1: the operator builds from a tagged commit) | signs `flotilla-host` releases |
| Host agent certificate | each host agent | its identity to flotillad; short-lived, renewed |
| Provider credentials (Slack) | the host agent with the connector role | Socket Mode connection |
| Fleet credentials | each role's worker, mode-600 files | that role's reads and repo writes |

Revocation needs no access to the host (`flotilla host revoke`). The rotation procedures (the
execution key with a two-key window, the intermediate CA, the root, a host's certificate) are in
[Host keys and certificates](../operations/host-keys.md), written before the first write at propose
(ADR-0006 §11).

## Hardening, every container

- Non-root user.
- Read-only root filesystem; writable volumes only where needed.
- All Linux capabilities dropped; `no-new-privileges`.
- Memory and CPU limits.
- Egress denied by default; see [Defaults](#defaults).
- Images:
  - built from pinned bases;
  - one image per role, built in CI and tagged `sha-<7>`;
  - pulled by digest.

## Deploy and rollback

- **Deploy:** a new image tag for each container, then `docker compose up -d`. The example fleets
  travel inside the image; an installation's own fleets are mounted over them and deployed apart
  (`deploy/server/deploy_fleets.sh <commit>`, see Fleet packs below). A changed config file
  recreates the service that reads it (a config hash in the service's environment).
- **Rollback:** the previous tag (`deploy.sh --rollback`); the previous fleets
  (`deploy_fleets.sh --rollback`). A host agent does not follow flotillad back: the updater installs
  only a newer signed build, so roll a bad agent forward with a revert commit, or `install.sh upgrade`.
- **Observability:** every deploy writes a deploy event, so deploy checks and alert stand-downs see
  it.
- **State:** the database lives on a volume and survives restarts. Schema steps run at start-up in
  order, each in a transaction; an older flotillad refuses a newer database.
- **The installation's own fleets, today:** its private repo's `fleets/`, one commit exported
  read-only and mounted over `/opt/flotilla/fleets` in flotillad and the workers that read fleet
  files (`deploy/compose/fleets.yml`); `deploy_fleets.sh` checks it with `flotillad -check`, pauses
  the triage routines, switches and compares every routine's spec hash.
- **Fleet packs** ([ADR-0013](../adr/ADR-0013-fleet-packs.md), not built, parked): an
  installation's pack folders are mounted read-only into flotillad only, never into a worker; a
  change to a pack runs
  only after the operator approves its set hash, not at the next deploy. flotillad's config gains
  `installation:`, its name, beside `environment:`. A second installation on one host needs the
  compose project's name and the container names parametrised.

## Development and tests

- **Development:** a separate Docker engine for development, never the production one.
- **End-to-end tests:** the whole stack in that engine, with a stub model endpoint and stub sources
  (see [Testing](../testing.md)).

## Defaults

Set 2026-11-08 at the operator's request ("take reasonable defaults"). Each one is changed by a
commit to this page, with the reason.

| Topic | Default |
| --- | --- |
| **Egress** | Deny by default. Workers sit on an `internal` Docker network with no route out. The only way out is one egress proxy, [Smokescreen](https://github.com/stripe/smokescreen) (MIT, approved as a dependency by the operator 2026-11-08), built from a pinned commit. Each worker has its own allowlist of `host:port`, kept in config. A denied connection is logged and counted, and any denial raises an alert. flotillad reaches only the observability stack. |
| **Reaching the UI, API and MCP** | Only on the network the installation chooses, never on a public interface. |
| **Operator identity** | flotilla's own users ([ADR-0014](../adr/ADR-0014-operator-ui.md)): roles `admin`, `operator` and `viewer`, per-user tokens, sign-in by token with a server-side session. The front proxy terminates TLS and has no part in identity. Only an operator or an admin approves. The callers-file `operator` token is for bootstrap and break-glass only (today the CLI still uses it, by `docker exec`, until users exist). Approvals also come from the operator's pinned Slack user, within ADR-0005's limits. |
| **Agent identity (MCP)** | A token per caller, minted by the operator with the CLI, scoped `read` or `read+act`. No scope can approve. |
| **Bugfix worker** | Builds and tests inside its own container, with its toolchain baked into the image. No Docker inside it, so repos whose tests need Docker are out of scope for now. Each run's worktree is on a scratch volume and deleted when the run ends. |
| **Images** | `ghcr.io/chipi/flotilla-<role>`, public (they hold no secrets or config), built in CI, tagged `sha-<7>`, deployed by digest. Signing (cosign) is added before any routine reaches `auto`. |
| **Credentials** | A GitHub App per role instead of personal tokens (installation tokens expire within an hour). A model key per role with a budget where the endpoint supports it. Other credentials are rotated every 90 days and at once on any suspicion. |
| **Resource limits** | flotillad 256 MiB and 0.5 CPU; each egress proxy 128 MiB; the triage workers 1 GiB and 1 CPU each; the ops and marketing workers 256 MiB and 0.5 CPU each; the bugfix worker 4 GiB and 2 CPUs, its pusher 512 MiB. Limits, not reservations, revised from measurements. |
| **State backup** | flotillad writes one copy of the store per day (`VACUUM INTO`) into the state volume, 7 kept. Copying it off the host, a "backup older than 26 h" alert and a tested restore are up to the installation. |

## Reference installation

| What | Where |
| --- | --- |
| Control plane | the installation's host, in its production container engine beside its other services, deployed by the operator account with `deploy/server/deploy.sh` |
| Running today | `flotillad`; `worker-triage` (triage at propose) and `worker-triage-candidate` (at record); `worker-ops-read`, `worker-ops-act-host`; `worker-marketing`; the egress proxies `egress` and `egress-seo`. The bugfix workers run on a second machine as remote workers |
| Model endpoint | the installation's LiteLLM gateway, reached through the egress proxy |
| Network | a private network; the UI, API and MCP behind a reverse proxy node of their own |
| Host agents | the host, live since 2026-11-14 (v1: `backup.rerun_observability`, at record; the Slack connector once Slack is wired), then the model host and the production VPS |
| Credentials | each one has a row in the installation's credentials table |
