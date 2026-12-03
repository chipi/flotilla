# 0011 — One host agent on the X3, homelab and the laptop (2026-12-02 to 03)

**Date:** 2026-12-02 to 2026-12-03
**Operator:** Marko Dragoljevic
**Agent:** Claude Code (Opus 5.5), the flotilla session, with the homelab session on the mini
**Outcome:** the same `flotilla-host` build runs on three hosts (the X3, the mini and the laptop),
each with its own config from the fleets repo, connected to flotillad at sha-5605d8c; `mini` is
revoked. The diagnose layer is not wired yet. Follows [0010](0010-operator-fleet-blocks-disk-perf.md).

## What the operator pointed at

- RFC-0018's three layers for every host: observe, diagnose, act.
- "One deployable host agent, same everywhere, just different config."
- Re-enrol the mini as `homelab`, its metrics name; start with the X3, homelab and the laptop; prod
  and the DGX later.

## What landed

- **The installer** (`deploy/host/install.sh`):
  - `local` as the target installs on the machine it runs on (f22ba49).
  - On macOS, a config with no launchd action made the label lookup fail under `set -e`, so the
    laptop's install enrolled and then ended with no service (cf5eaa7, with
    `deploy/host/test_remote_install.py`).
  - `remove` refuses an enrolled agent without `--force`; a remove by mistake on homelab had
    deleted its key and needed a new enrolment token (cf5eaa7).
- **Policy:** `HostOf` is the part before the first `/`, so a disk case on a host's root mount is
  signed for that host (af8ae1d).
- **Reads:** a read's tool is resolved through links to a root-owned binary (94ae493).
- **e2e:** the matrix drive settles before each approval round; the platform cap is 13 (5605d8c).
- **The installs** (the operator, with the homelab session): the X3, the laptop and the mini, at
  sha-5605d8c. The laptop's service was put in with `install.sh upgrade`.
- **Cleanup:**
  - `deploy_fleets.sh` tests the admin token first, in `--check` too (6cf3dac).
  - `flotilla retire` takes any version of a routine with no spec, which ends the start's note for
    the five `ops/*` routines renamed on 2026-11-27 once they are retired (656d37b).
  - The fleets repo's `hosts/README.md` records the installs (fleets b79754f).

## A correction to 0010

0010's open threads say the bugfix remote workers run "on the operator's laptop, not the X3". They
run on the X3: `docker --context dev ps` there lists the `flotilla-remote-*` containers, and
`flotilla host list` names them after the X3.

## Open threads

- **Diagnose is not wired.** The host-read step (`internal/api/hostread.go`,
  `blocks/sop-investigate/v5`, 226cffb) is not in the deployed sha-e6c5193, and no flow declares
  `HOST_READS`. It needs a flotilla deploy, then `HOST_READS` on the disk flow's investigate step,
  at record.
- **Retire the five `ops/*` versions** after that deploy: `flotilla retire ops/<name> vN --reason`
  for each live and previous version.
- **The admin token check** first runs at the next `deploy_fleets.sh --check` after the deploy.
- **The mini's backup files** from the 12-03 rotation (`*.bak-20261203-1037`, the pre-rotate token
  copy) are still there; removing them is the operator's call.
- **Testing per host and layer:** a smoke read on each host, then a synthetic case per flow at
  record.
- Later: the DGX install, prod through its own session, the DGX's root-owned timer for engine usage.
