# Contributing to flotilla

How to start work here and how work is done, for people and coding agents alike.

> **The rules are in [AGENTS.md](AGENTS.md).** This guide is the path through them and through the
> docs: what to read first, which check covers which change, and how a change gets from a plan to
> production. When the two disagree, AGENTS.md wins; fix this file.

## 1. Before you touch anything: read, in this order

| Step | Read | What it gives you |
| --- | --- | --- |
| 1 | [README.md](README.md) | what flotilla is and how it works |
| 2 | [AGENTS.md](AGENTS.md) | the project's rules: public repo with private state, an agent is never the operator, behaviour changes are replayed, gates are code |
| 3 | the newest file in [docs/history/](docs/history/README.md) | the current state: what landed last and its open threads |
| 4 | [docs/wip/README.md](docs/wip/README.md) and any handover you were pointed at | the open plans; a handover is the previous session's word, so check its claims before acting on them |
| 5 | [docs/development.md](docs/development.md) | setup, the demo, the gates and how long each takes |
| 6 | [docs/testing.md](docs/testing.md) | the test pyramid and what CI runs where |
| 7 | the ADR and RFC behind the code you will change ([ADRs](docs/adr/README.md), [RFCs](docs/rfc/README.md)) | why it is built the way it is; [ADR-0001](docs/adr/ADR-0001-platform-foundations.md) first, [ADR-0004](docs/adr/ADR-0004-job-runtime.md) before runtime or fleet work |

Skipping this is how a session ends up proposing a plan the docs already rule out, or running the
wrong check for an hour.

## 2. How a change goes

1. **Look first.** Read the code and the state you are about to change. A claim about production
   (a version, a host, a result) comes with the command that showed it.
2. **Plan, then approval.** Write a short numbered plan: what changes, who does each step, and
   what will be checked. Before sending it, list what can still break later (time windows,
   expiries, machines that sleep, paths that have never run in production) and fix or prove each
   one. Nothing runs until the operator approves it.
3. **A bug gets a failing test first,** then the fix. A change to what a fleet decides is replayed
   against recorded past cases before it ships (`make replay`, from the installation's private
   fleets repo).
4. **Run the checks that cover the change** (section 3), not the heaviest one.
5. **Ship:** rebase onto main, `make ci-fast`, push, and watch CI on that commit until it is green.
   A red check after your push is yours to fix.
6. **Deploy** is the installation's: its operator, or the session the operator runs deploys from,
   with the operator's go (`deploy/server/deploy.sh`, which refuses a commit whose checks are not
   green). Verify after: the new version is what runs, and its logs, metrics and traces still arrive.
7. **Write it down:** a history entry for an arc of work (section 6), and the docs your change made
   wrong, in the same change.

## 3. Which check covers which change

| You changed | While you work | Before you push |
| --- | --- | --- |
| Go code in one package | `go test -race ./internal/<pkg>/` (seconds) | `make ci-fast` (~1 min) |
| Python in the worker, runtime or a fleet | that folder's `test_*.py` | `make ci-fast` |
| a deploy script (`deploy/server`, `deploy/host`, `deploy/remote`) | its `test_*.py` beside it | `make ci-fast` (it runs them) |
| what a fleet decides (playbook, gate, detector, spec) | its unit tests | `make ci-fast`, then `make replay` |
| docs | | `make docs-validate` (~30 s); `make llms-txt` when a doc is added or renamed |
| a workflow under `.github/` | run the changed step locally under bash with its inputs set | `make ci-fast` |

No Go installed: `scripts/go.sh test -race ./internal/<pkg>/`, or
`make ci-fast GO=scripts/go.sh GOFMT="scripts/go.sh gofmt"`.

**The end-to-end stack (`make test-e2e`) is CI's check, not a local habit.** It brings the whole
platform up in containers (every image, every example fleet, the stand-ins, the UI in Chromium, a
host agent, a remote worker) and runs about 450 checks over 36 sections. `e2e.yml` runs it on
GitHub's runners on every push to main and on every PR that touches more than docs, in about
20 minutes. On a workstation that also does other work it takes much longer and holds the machine.
Run it locally only to reproduce a failure CI found, or when the operator asks; otherwise push and
let CI run it.

## 4. Public repo, private state

- No secrets, ledger, findings, fleet data or production payloads in git.
- No installation facts in code, tests or docs: host names, tailnet names and addresses, home
  paths, real repos. Use placeholders (`web1`, `laptop1`, `example.org`). `make lint` fails on them
  (`scripts/installation_facts.py`).
- An installation's fleets, facts and real-data corpora live in its private fleets repo and host
  config, mounted over the examples (`fleets/README.md`).
- Run a secrets scan before every push.

## 5. Working with coding agents

flotilla is built mostly by coding agents under one operator. What keeps that working:

- **Every session starts with section 1.** A handover tells you where the last session stopped, not
  how the project works.
- **One lead, accountable.** When a lead agent delegates to sub-agents, the lead owns the plan,
  writes each sub-agent's brief from the docs (including which checks cover the change, from
  section 3), and accepts the work itself: it reads the diff and re-runs the checks before anything
  is committed or pushed.
- **Sub-agents report as they go.** A sub-agent's brief tells it to send a short status when it
  starts, after each finished item and before any long run: what is done, the test results so far,
  what it is on, anything blocked or changed from the plan.
- **Nothing blocks for long.** A command that may run more than a few minutes runs in the
  background with a log ending in an exit line, and the agent watches the log, so it can still read
  messages, act on the first failure, and answer a question.
- **Know where things stand.** When the operator asks for status, answer from evidence (the
  agent's last report, the branch, the log) in a few lines, without first having to go looking.
- **An agent is never the operator.** Approving an outward action (an issue, a PR, a push to a
  host, a published change) is the operator's alone; agents prepare it and the operator approves.

## 6. Writing it down

- **History:** an arc of work (a feature, a migration, a run of fixes) ends with
  `docs/history/NNNN-<slug>.md`: what landed with its commits, what was decided, the open threads.
  Never edit a past entry; write a new one that corrects it.
- **WIP:** plans and drafts go in `docs/wip/`, each naming what it becomes once done (an ADR, a
  reference doc, a history entry, or deletion).
- **Decisions:** a structural decision gets an ADR, a proposal that needs review an RFC
  (`docs/adr/README.md`, `docs/rfc/README.md`). Amend an RFC in place with a dated note when
  building it changes it.
- **Docs and code disagree:** find which is wrong and fix it in the same change.

## Getting help

| Where | For |
| --- | --- |
| [docs/architecture/](docs/architecture/index.md) | components, data, deployment, a run's lifecycle |
| [docs/operations/](docs/operations/) | host keys, Slack approvals, MCP, each fleet |
| [docs/security.md](docs/security.md) | the threat model and its controls |
| [GitHub issues](https://github.com/chipi/flotilla/issues) | bugs and questions |
