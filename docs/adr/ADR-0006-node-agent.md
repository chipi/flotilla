# ADR-0006 — The flotilla node agent: host actions and connectors, on any host

**Status:** Accepted (operator, 2026-11-09), after its open questions were answered and an advisor
review's changes applied the same day. *Amended 2026-12-02: the read class and `read_ceiling`
(below). Amended 2026-12-03: the agent updates itself from signed releases (below).*
**Date:** 2026-11-09 **Builds on:** [ADR-0005](ADR-0005-agent-pipeline.md) (writes run through an
actuator, designed in its own ADR), [ADR-0002](ADR-0002-run-in-docker.md) (deploys over SSH).

## Context

ADR-0005 needs host writes (restart a container, rerun a backup job) to run through a privileged
component on each host, decided by policy in flotillad and executed under strict limits. The operator,
2026-11-09: think beyond this installation. How anyone deploys host agents and communication connectors
should follow one standard, for deployment and for security, and be able to meet compliance needs.
The host, the model host and the production VPS are three installations of that standard.

What the standard needs from a host: an account with sudo for the operator, reached over SSH.

Facts on the first host (checked 2026-11-09): the operator account has passwordless sudo,
and root LaunchDaemons are installed by `infra/host-setup.sh`; a dedicated account with exactly
listed sudo commands already exists (`_dockerdev`, checked with `visudo -c`); the production Docker
engine is driven as `_dockerhost`. The backup job (`com.example.db-backup`) is a root LaunchDaemon,
so `launchctl kickstart system/…` needs sudo. The agent connects out, so whether containers can
reach a listener on the Mac does not matter.

## Decision

### 1. One agent, `flotilla-node`, in Go

A single static binary per platform (macOS and Linux, amd64 and arm64), sharing its protocol and
signing code with flotillad. Roles, enabled by the host's config:

- **actuator:** runs the host's allowed writes;
- **connector:** talks to a communication provider (Slack first) on flotillad's behalf, with that
  provider's credentials, so flotillad holds none (decided 4: on the host, the same instance as the
  actuator).

### 2. It connects out

The agent dials flotillad and keeps one long-lived connection; flotillad sends work down it. No host
opens an inbound port, so the Docker VM on the host, a VPS firewall and the model host's network
make no difference. flotillad exposes one endpoint for agents and **terminates the mutual TLS
itself**; a proxy in front may only pass TCP through. How the endpoint is reached is the
installation's choice (decided 1). A lost connection means no executions: flotillad marks the host
unreachable, and an execution in flight becomes `unknown` (ADR-0005).

The agent opens exactly two outbound connections: flotillad, and the provider when it is the
connector.

### 3. Identity

- **Enrolment:** `flotilla node install` mints an enrolment token through flotillad's API with the
  operator's token: bound to the node name, single use, valid for 15 minutes, carried to the host
  only inside the SSH session. The agent generates its key pair on the host and sends a certificate
  request; flotillad's intermediate CA issues a client certificate for that node name (30 days),
  renewed over the connection. The private key never leaves the host.
- **The node id** is the name in the agent's certificate. Executions name it (§4).
- **Revocation needs no access to the host:** `flotilla node revoke <host>` marks the certificate
  revoked in flotillad, which checks every connecting certificate against its node table (it is the
  only verifier, so no CRL or OCSP). `remove` is revoke plus uninstall over SSH. An agent down past
  its certificate's expiry is enrolled again.
- The agent pins the **root** CA (so the intermediate can rotate); flotillad's server certificate
  comes from the same CA. The agent's config lists the accepted execution-signing public keys: one,
  or two during a rotation (§11).

### 4. Signed executions

flotillad signs every execution with an Ed25519 key only it holds. The envelope carries: execution
id, case id, node id, capability, parameters, the plan's hash, how it was approved (`auto` or the
operator), `signed_at` and `expires_at`. **What is signed is the exact bytes sent:** the agent
verifies the signature over the bytes it received, then decodes them; there is no canonicalization
on either side.

flotillad signs after the approval, so the expiry is short: 10 minutes from `signed_at` by default.
The agent runs an execution only if:

- the signature verifies against an accepted key;
- it is not expired and not signed more than 10 minutes in the future;
- the node id is this agent's;
- the capability is in **this host's allowlist** (§5), and the parameters pass its checks;
- `auto` executions are within **this host's autonomy ceiling**, and the capability is within its
  **rate limit on this host** (§5).

**An execution id seen before:** if the envelope is byte-identical to the one recorded, the agent
returns the recorded result and runs nothing (a resend after a lost result); if it differs, the agent
refuses it and logs a forgery attempt.

The agent reports its clock in every heartbeat; `flotilla node list` shows the offset, and a skew
above 30 seconds alerts.

A compromised flotillad still cannot make an agent run anything its host does not list, nor more
often than the host allows.

### 5. The host's allowlist, ceiling and limits

Each host has a reviewed config in git (the installation's private config), installed with the agent
and changed only by a reviewed deploy:

- the capabilities this host allows, each mapped to an **exact command template** with typed,
  validated parameters, and its own **rate limit** (at most N executions per hour on this host),
  enforced by the agent;
- the sudoers lines, generated from the same file and checked with `visudo -c` before install. **A
  parameter that reaches a privileged command is an enum:** the generator writes one sudoers line per
  allowed value, with absolute paths and no wildcards. Patterns are allowed only for parameters the
  agent checks itself and passes to an unprivileged command;
- the highest autonomy this host accepts (a new host: propose).

The agent never runs a shell, never builds a command from free text, and refuses anything not in the
file. Model-written commands (ADR-0005: decided later) would arrive, if ever, as one more allowlisted
capability with its own rules.

### 6. Least privilege

- A dedicated user (`_flotilla` on macOS, `flotilla` on Linux), no login, no shell.
- `sudo` without a password only for the exact lines in §5; Docker through the engine's own user
  (on the host: `sudo -u _dockerhost docker …`), never membership of a Docker group.
- **The binary, the allowlist, the sudoers file and the service unit are root-owned** and not
  writable by the agent's user, so a compromised agent cannot widen its own allowlist. The private
  key, the certificate and the store are owned by the agent's user, mode 600.

### 7. Execution

- **Idempotent by execution id:** the agent commits `started` for the id before it runs the command,
  and the result after. On restart, a `started` row with no result is reported `unknown` and never
  run again.
- **Preconditions are local only:** files (the newest backup's age in the backup directory),
  `launchctl print`, `systemctl is-active`, `docker inspect`. When they no longer hold, the result is
  `precondition_false` (ADR-0005: resolved itself). Checks that read metrics are the acting worker's.
- **Limits:** a timeout per capability (past it: `unknown`, the target held); output captured and
  size-capped.

### 8. Audit

- A local append-only log (JSONL in a root-owned directory), each entry hash-chained to the previous,
  collected off the host by the host's log collector (on the host: Alloy into VictoriaLogs). No
  shipping code in the agent.
- Every result the agent sends carries its log's current chain head; flotillad stores the head per
  node. A log that no longer leads to the stored head has been rewritten.
- Every entry: who approved, what ran (the resolved command), when, the result, the output's hash.
- **Before the first write at propose:** `flotilla node audit <host>` compares the host's log with
  flotillad's record of the case; a mismatch alerts.

### 9. Release and install

- **v1:** the operator builds the binary from a tagged commit and installs it over SSH; SSH gives the
  integrity, and the builder is the person with root on the host.
- **Before the second host:** releases built by CI for each platform and signed with a key kept only
  in CI's secret store (anyone with admin on the repository can reach it; keyless signing with the CI
  identity is the alternative when images get signed). The release public key is pinned in the CLI
  and the agent; the installer verifies before anything runs.
- **Install, upgrade, revoke, remove** from one place: `flotilla node install|upgrade|revoke|remove
  <host>`, run by the operator over SSH. Install copies the binary, creates the user, installs the
  service (launchd or systemd) and the sudoers lines, writes the host's config and enrols it.
- **Upgrades are pushed** this way: explicit, one host at a time. Self-update comes later, when there
  are more hosts, and only with signed releases.

### 10. Inventory and health

- `flotilla node list`: each host's version, last contact, clock offset, allowlist hash, autonomy
  ceiling, and certificate expiry.
- Alerts: an agent not connected for N minutes; a certificate close to expiry; clock skew.
- **Drift** (later, before the second host): the CLI records the installed allowlist hash in `nodes`
  at install and upgrade; the agent reports its hash on connect; a difference alerts.

### 11. Keys and rotation

- The root CA offline with the operator; the intermediate CA and the execution-signing key in
  flotillad's secrets volume (decided 2).
- **Execution-key rotation:** add the new public key to each host's config by a reviewed deploy,
  switch the signer, remove the old key.
- The written procedures for this, for the intermediate CA and for a host's certificate come
  **before the first write at propose**.

### 12. v1 scope

v1 is one host, one write (`backup.rerun_observability`), in shadow: flotillad records the
plan and sends nothing to the host. v1 builds §1 to §7, the log and chain head of §8, the operator
build of §9, `node list` and the disconnected alert of §10. The connector is **outbound only**
(notifications); relaying approvals comes with the first promotion to propose, since v1 approves by
CLI.

### 13. What this gives for compliance

- **Audit trail** per action, on the host and in flotillad, tamper-evident once the chain head is
  anchored in flotillad.
- **Separation of duties:** agents plan, policy decides, the operator approves where required, the host
  executes, each with its own identity and key.
- **Least privilege** per host and per action, with a per-host rate limit.
- **Change control:** a host's allowlist changes only through a reviewed deploy.
- **Key management:** per-host keys generated on the host; short-lived certificates; revocation;
  release signing separate from execution signing.

## Consequences

**Positive:**

- One way to add a host: install the agent, write its allowlist. The same on the host, the model
  host and the VPS, and for anyone else running flotilla.
- No inbound ports on hosts; the reachability problems of each network disappear.
- A compromised control plane is limited to each host's allowlist and rate limits.

**Negative:**

- New code with the most privilege in the system; it needs its own tests, review and a security-minded
  e2e before its first write.
- New moving parts: a certificate authority, two signing keys, an agent endpoint on flotillad.
- New dependencies, approved when built (ADR-0003): a websocket library for Go if the node protocol
  uses one (a TLS stream with length-prefixed frames would not); Slack's Socket Mode needs one, and
  the Socket Mode client moves from Python (ADR-0003, pending) to Go.

**Neutral:**

- ADR-0002's actuator exception is no longer needed: nothing holds the Docker socket.
- **Amends ADR-0005** (decision 4; RFC-0004 §2, §3.6, §3.8, §4, §7, §12 row 9 and §14):
  - workers execute repo writes; flotillad sends signed host writes to host agents, not the acting
    worker. The acting worker plans and runs the check; `ops-act-host` holds no host key;
  - the connector, not flotillad, holds the provider's credentials;
  - flotillad still holds no fleet credential: the execution-signing key is flotilla's own, and what
    it can do is bounded by every host's allowlist and rate limit.

## Alternatives considered

- **An inbound service on each host** (flotillad or a worker calls it): each network needs its own
  route in (the Docker VM's gateway, VPS firewalls, the model host), and every host exposes a port.
  Rejected.
- **SSH forced commands:** no idempotency, no local audit, no signed requests without extra work, and
  flotilla's workers would hold SSH keys to every host. Rejected (RFC-0004 §12, decision 12).
- **Configuration management** (Ansible, Salt) for both install and execution: a second control plane
  beside flotillad, and no per-action policy. Rejected for execution; possible later for installing
  at scale.
- **Rust or Python for the agent:** Rust adds a second language and shares nothing with flotillad;
  Python needs an interpreter and packages on every host, in the most privileged component. Go chosen
  (operator, 2026-11-09).
- **Self-update from v1:** convenient, but only safe with release signing fully separate; pushed upgrades
  first.

## Decided (operator, 2026-11-09)

1. **The agent endpoint is generic:** flotillad listens on one configurable port and requires mutual
   TLS from every agent. How agents reach it is the installation's choice (a tailnet, a VPN, a private
   network, the internet): mutual TLS is the protection, so nothing assumes Tailscale. This installation
   publishes it on its tailnet only.
2. **Keys split by duty:** the CA's root offline with the operator (as the backup decryption key is),
   an intermediate CA in flotillad's secrets volume; the execution-signing key in flotillad's secrets
   volume; the release-signing key only in CI (from the second host, §9).
3. **Signing:** Ed25519 from Go's standard library, over the exact bytes sent (§4), in our own small
   envelope shared by flotillad and the agent, and tested hard (no dependency).
4. **The Slack connector is a role of the host agent on the host, one instance with both roles.**
   Accepted trade-off: a breach of that process exposes the host's writes, the Slack tokens, and,
   once the connector relays approvals, the ability to forge approvals for any write Slack may
   approve, on any host. The low and medium risk limit, the daily cap and switching to CLI-only
   approvals bound it. Only the node configured as the provider's connector may relay approvals;
   flotillad refuses relayed approvals from any other node. A second instance under its own user
   remains the fix, decided again at the first promotion to propose.
5. **The local store is SQLite,** with the pure-Go driver flotillad already uses; `started` is
   recorded before the command runs (§7).

## Amendment (2026-12-02): the read class and `read_ceiling`

[RFC-0018](../rfc/RFC-0018-hosts-observe-diagnose-act.md) §4 gives a host's allowlist (§5) a second
kind of action, so an investigation can look at its own host without a plan. §4 to §7 stand for
every write; this adds a class beside them.

**The class.** Each action in a host's config has a `class`: `write` (the default, and every action
today) or `read`. A read is an exact argv like any other, with these refusals **at config load**:

- **an explicit allowlist of read tools and of each tool's options, in code, not a denylist.** The
  command is an absolute path that is already clean and written in `/usr/bin`, `/bin`, `/usr/sbin`
  or `/sbin`, and its lowercased basename must be one of the tools below, called as the table
  says. It may be a link, because hosts ship coreutils that way (Debian's `gnudf`, the uutils
  multi-call binary): it is resolved one component at a time, every directory on the way and the
  file it ends at must be owned by root and not writable by group or others, and the file's name
  must be the tool's, its `gnu`-prefixed name or `coreutils`. Homebrew's directories are not
  allowed: an admin, not only root, can write them. An option not in the table is refused,
  whatever it does; a long option is matched whole, so an abbreviation is refused, and a short
  option may sit in a cluster of listed letters. Everything else is
  refused for a read, including `timeout`, `nice`, `nohup`, `stdbuf`, `flock`, `sort`, `sed` and
  `tee`, which run another command or write a file. The base name of every argument and every enum
  value is also checked: none is a shell, an interpreter (`python*`, `perl*`, `ruby*`, `node*`,
  `php*`, `lua*`), `env`, `xargs`, `find`, a launcher (`nsenter`, `systemd-run`, `machinectl`,
  `chroot`, `setpriv`, `gosu`, `ssh`, `busybox`, `toybox`), an escalator (`sudo`, `sudo-rs`, `doas`,
  `su`, `pkexec`, `runuser`, `run0`) or an engine. A path that does not resolve is refused. No
  element is `-exec`, `--exec`, `-execdir` or `-ok`, and every literal is made of letters, digits
  and `. _ / @ % + = , -`. Each enum value is checked in the position it fills, so a value cannot
  become a verb or an option the table refuses. A read never gets more reach than the agent's own
  user has.

  | Tool | May be called with |
  | --- | --- |
  | `df` | `-h -H -k -m -T -a -l -i -P`, `-x`/`-t` fstype, `-B` size, `--output` with fixed columns; paths |
  | `du` | `-h -s -x -a -c -k -m -b`, `-d N` or `--max-depth N`; paths; never `--files0-from` |
  | `ls`, `stat` | `-l -a -A -h -d -t -r -S -1 -i -s -R`; `-L -f -t`; paths |
  | `findmnt`, `lsblk` | `-l -n -D -J -r`, `-t`, `-o` with fixed columns; `-f -a -b -d -p`; paths |
  | `free`, `uptime` | `-h -m -g -k -b -t -w -l`; `-p -s` |
  | `ps` | `-e`, `-o` with columns from `pid ppid user uid rss vsz pcpu pmem etimes stat comm`, `--sort` on those, `--no-headers`; never `args`, `cmd`, `command`, `environ`, `e` or BSD-style options |
  | `ss` | `-t -u -l -n -p -H -s -a -4 -6` only; never `-K`, `-D`, `--kill`, `--diag` or a filter |
  | `nvidia-smi` | `-q`, `-L`, `-i`, `--query-gpu`, `--query-compute-apps`, `--format`; never a reset or a setting |
  | `cat`, `head`, `tail`, `wc` | `head` and `tail` take `-n N` and `-c N` only; `wc` takes `-l -w -c -m -L`; literal paths from the file list below, never an enum value, never `-f` or `--follow` |
  | `systemctl` | first argument `status`, `show`, `is-active`, `is-failed`, `is-enabled`, `list-units` or `list-timers`; then `--no-pager --plain --all --full -t --state -n` and unit names; `show` must name `-p` properties from `ActiveState SubState LoadState UnitFileState MainPID ExecMainStartTimestamp ExecMainStatus NRestarts MemoryCurrent CPUUsageNSec ActiveEnterTimestamp Result` (a bare `show` prints `Environment`); never `--root`, `--user`, `-H`, `-M` |
  | `journalctl` | `-u -n --since --until -p -o` (formats `short`, `short-iso`, `json`, `cat`) `--no-pager -b -k --list-boots --disk-usage`; never `--file`, `--root`, `--directory`, `--cursor-file`, `--vacuum*`, `--rotate`, `--flush`, `--sync`, `-f` |
  | `btrfs` | `filesystem` `du`, `df`, `usage` or `show`; `subvolume` `list` or `show`; `qgroup show`; `device stats` without `-z` or `--reset` |

  **Paths.** A path a read prints (`cat`, `head`, `tail`, `wc`) is a literal in the config, clean,
  with no `..`, and is under `/var/log/`, `/proc/pressure/`, `/proc/sys/fs/` or `/sys/fs/btrfs/`, is
  one of `/proc/meminfo`, `/proc/loadavg` or `/proc/mounts`, or is under the config's
  `read_files_dir` (files a root-owned timer writes; never under `/etc`, `/root`, `/home`, `/proc`,
  `/sys`, `/dev`, `/var/db` or `/var/log`, and never holding a Slack token file). No path is
  `/proc/<pid>/`, `/proc/self/`, a Slack token file, or the agent's own files: its state
  directory, key and audit log (and the audit log's directory, and its rotations) as the agent's
  `-state` and `-audit` flags place them, which the agent hands to the config check at load, and
  as a second layer any path naming `flotilla-host`. A link that resolves elsewhere is checked
  again at its target. The paths of `du`, `ls`, `stat`, `df`, `findmnt` and `lsblk` get the same
  `/proc`, agent-file and token refusals but no prefix list: they print sizes and names, not
  content.

  **Values.** A value (an enum value or a literal after an option such as `-u`, `-i`, `-x`)
  starts with a letter or a digit, so it cannot be an option in disguise; a leading `-` is kept
  only where it is the documented value (`--since -1h`, `--sort -rss`).

  **At run time.** Before each read the agent resolves the command and every path argument again
  and applies the directory, tool, option and path rules to what is on the disk then. A link
  swapped in since the config loaded makes the read refused, and the refusal is in the audit log.

- no container engine: no `docker`, `podman`, `nerdctl`, `ctr`, `crictl`, and no argument naming an
  engine's socket (`docker.sock`, `containerd.sock`, `podman.sock`, `crio.sock`), in any case. An
  engine's socket, and so membership of its group, is root on the host, so the agent never reads
  through one. Engine facts come to a read as a file a root-owned timer writes, which the read prints;
- no parameter but an `enum` the config lists (no pattern, and no free text: nothing in a read's
  argv comes from a caller that the host did not write). An enum value is plain, does not start
  with `-`, and passes the same name checks as a literal, so a value cannot become a command or an
  option;
- a rate limit, a timeout of at most a minute and a capped output, as for a write.

**`read_ceiling`.** The config's `read_ceiling` is `auto` or `off`, and `off` when absent: a new host
runs no reads. It is separate from `ceiling` (§5), which stays about writes and plans: a host at
`ceiling: record` can run reads, and a host at `auto` for writes runs none until its `read_ceiling`
says so.

**Execution.** flotillad signs a read as it signs any execution (§4), with `approved` set to
`read`. The agent decides the class from **its own config, never the envelope's word**: an action
the config calls a read runs only with `approved: read`, and an action it calls a write is refused
under `approved: read`. So a compromised flotillad cannot pass a write off as a read, or run a read
as an approved write. A read is refused at `read_ceiling: off`, and it counts against its action's
hourly limit like a write and against the host's `reads_per_hour` (default 30) across all its reads.
It is logged in the audit log (§8) as `started` and `result` with its output's hash. Its output is
capped at 16 KiB: the agent keeps the last 16 KiB and a hash of the whole stream in bounded memory,
and a descendant that keeps the pipe open past the command's exit is cut off after two seconds, so
it cannot hang the executor. It has no plan and no approval, and policy's autonomy ladder never
sees it.

**Why a read runs at ceiling record when `read_ceiling` is `auto`.** Reads are not on the write
ladder (§5): the ladder rates a plan's risk and an actor's autonomy, and a read has neither. The
only things that gate a read are the host's own `read_ceiling` and its allowlist, so a host whose
write `ceiling` is `record` (no write runs without a person) still runs its listed reads once its
`read_ceiling` is `auto`. That is deliberate: a read changes nothing, the host listed it, and the
one thing a read can leak, its output, is why a host lists no read of an environment or a config
file. The unapproved part is bounded by the allowlist shape above, not by autonomy.

**Root-equivalent agent users.** An agent whose `read_ceiling` is `auto` refuses every read unless,
at the moment of the read, its effective user id is not 0, its process user is the config's `user`,
and none of its groups (`os.Getgroups()` and its effective group) is root-equivalent: on Linux
`docker`, `wheel`, `sudo`, `lxd`, `incus-admin`, `libvirt`, `kvm`, `disk` or `root`, on macOS
`admin` or `wheel`. A group that cannot be named, or an OS the list does not cover, refuses too.
The check runs before each read and the agent also warns at start. A process's groups are fixed when
it starts, so a group change takes effect at the agent's next restart, not at the next read; the
per-read check guards the process's identity (a different user, or root). Writes are
not affected: they are approved plans whose commands the config fixes. This is the stricter of the
two choices, because a read is the one thing that runs unapproved.

**The path.** A routine reaches a read only through flotillad's worker listener
(`POST /v1/cases/{id}/host-read`), with its run's own token (a worker-wide token is refused), for
**its case's own host** and only while the case is open. The run must be of the routine that acts
on the case's kind and stage and be of the case's own fleet (a run token names its routine and
cannot hold a case, so that is the binding), the action must be one that routine declares
(`HOST_READS`), and the read is refused while the installation is frozen, the routine's fleet is
STOPped or it is paused, or its autonomy is `record`. It is not an operator, agent or MCP route
(`host_read` is among the tools the MCP server must never offer), a shadow run may not call it,
a case has at most 20 reads (counted and recorded in one transaction, so concurrent reads cannot
pass the bound), and the registry's write actions are refused on it. Each read is recorded as a
`host.read` event on the case, with the routine as its actor, beside flotillad's record of the
execution; a read whose event cannot be written is reported as an error, not as done. A routine
shows the model a read's output inside `<<<DATA ...>>>` markers, with `<<<` in the output escaped,
as it does the case's own text.

**What a compromised flotillad gains** is the listed reads of each host, at each host's hourly
rate, for any case host it names, and the output of those reads. It gains no write, no read the
host does not list, and no read on a host whose `read_ceiling` is `off`. A read's output could
hold a secret, so a host lists no read of an environment or a config file.

## Amendment (2026-12-03): the agent updates itself, with no root by hand

§9 pushed every upgrade over SSH under the operator's sudo. On 2026-12-03 that put the operator's
password in front of every release on two of three hosts, and the operator rejected it: installing
software must not need root each time. §9 already named the way out, self-update with signed
releases; this is it. §6 stands: the binary, the config, the sudoers file and the service stay
root's, and the agent's user still cannot run anything of its choosing as root.

**Signed releases.** An Ed25519 release key, made once and put straight into the repository's
Actions secrets (`FLOTILLA_RELEASE_KEY`); it was never written to disk. Its public half is pinned
in the agent (`internal/release.Key`). The flotillad image's CI build cross-builds the agent for
Linux and macOS on amd64 and arm64 and signs a manifest for each: version, platform, the binary's
sha256, and `built`, the time CI signed it, which orders releases. A commit cannot set it. A build
without the secret (local, or the e2e's, which signs with a key of its own) carries none.

**Delivery.** flotillad's welcome names its version. An agent at another version asks for its
platform's build, and flotillad sends the manifest, the signature and the binary in chunks over
the agent's connection. The agent checks the manifest before it takes the binary: the pinned key,
the version it asked for, its own platform, and newer than itself. This is not the security
boundary; it only means a build the updater would refuse is neither downloaded nor asked for twice.
It stages the build in its own state directory and runs its one updater line:

```text
_flotilla ALL=(root) NOPASSWD: /usr/local/libexec/flotilla-host/flotilla-host update
```

`flotilla-host sudoers` always writes this line, beside the actions' lines, with exactly the
argument `update`. No flag can follow it, so every path is the install's.

**The updater** is the installed, root-owned binary, run as root. It reads the stage inside it
only (`os.Root`), regular files only, with sizes capped, and never writes there. It verifies the
manifest with its pinned key, and checks the sha256 of the copy it read, the platform and `built`
newer than its own (no rollback, not even to an older signed build). It then installs that copy
beside the binary and renames it into place, root's and 755. It writes the new build's sudoers
lines, checked with `visudo -cf` first, and the old ones stay if they do not check. The agent then
exits, and its service manager starts the new build (systemd `Restart=always`, launchd
`KeepAlive`). The new build clears the stage.

**Upgrading every host once.** Agents from before this cannot update themselves. One
`install.sh upgrade` per host, run as before, installs a build that can, together with the
updater line: `remote-install.sh upgrade` now writes the sudoers lines every time. After that,
deploying flotillad is the only step: each agent follows the version it runs. Config changes (the
allowlist) still go in by `install.sh upgrade --config`, under root, by design (§6): a host's
allowlist is never widened from flotillad.

**What it trusts.** Root on a host now follows the release key, which only CI holds, and every
build of main is signed. A commit on main reaches a host's root only when flotillad runs it, so the
operator's go for a deploy gates it as it gates flotillad itself. Two things widen it: a
compromised flotillad could hand a host any signed build of main newer than the host's, and
anyone with admin on the repository can reach the secret (§9 accepted that). A required reviewer
on a GitHub environment for the signing job would close the first, at one click per release. It
is not set up: the deploy go is the gate today.

**Not covered.** Remote worker links run in containers and follow `FLOTILLA_TAG` in their
machine's remote stack (deploy/remote/README.md), not this. A darwin build cross-compiled on Linux
runs under launchd as root with Go's ad-hoc signature, which the macOS hosts already run today;
the e2e proves the update on Linux only. The self-update path on macOS has not run in production
yet: no macOS host has updated itself from a flotillad's signed build, so the launchd restart and
the wait for the old agent to unload are untested outside the deploy script's own tests. Until one
has, `version_behind` (RFC-0018 §10) is how a macOS agent left behind shows up.

## References

- [ADR-0005](ADR-0005-agent-pipeline.md) and [RFC-0004](../rfc/RFC-0004-agent-pipeline.md): the
  pipeline this agent executes for.
- [ADR-0002](ADR-0002-run-in-docker.md): deploys over SSH; [ADR-0003](ADR-0003-dependencies-and-images.md):
  dependencies.
- [Security](../security.md) T13 to T17; [Deployment](../architecture/deployment.md).
