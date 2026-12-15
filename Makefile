# flotilla — Makefile
#
# Layered tier pattern:
#   - lint / format / test-unit / test-integration  → atomic, language-specific
#   - ci-fast                                       → what runs on every push (fast feedback)
#   - ci                                            → what runs before merge / release
#   - docs-*                                        → MkDocs site (preview + strict-build)
#
# Convention (per global AGENTS.md #17): each invocation should end with an
# unambiguous exit signal. Use:
#   make <target>; echo "MAKE_EXIT=$?"
# when running unattended.
#
# Atomic targets (lint, test-*) are intentionally minimal stubs. Fill them
# in once you've picked the language / framework. The composite tiers
# (ci-fast, ci) wire them up.

SHELL          := /usr/bin/env bash
.SHELLFLAGS    := -eu -o pipefail -c
.DEFAULT_GOAL  := help

# ---- Tunables ----------------------------------------------------------------

PYTHON         ?= python3
VENV_DIR       ?= .venv
VENV_BIN       := $(VENV_DIR)/bin
PIP            := $(VENV_BIN)/pip
MKDOCS         := $(VENV_BIN)/mkdocs

DOCS_REQS      := requirements-docs.txt
DOCS_PORT      ?= 8765
DOCS_BIND      ?= 127.0.0.1

# ---- Meta --------------------------------------------------------------------

.PHONY: help
help: ## Show this help (default target)
	@awk 'BEGIN {FS = ":.*##"; printf "Targets:\n"} \
		/^[a-zA-Z0-9_.-]+:.*##/ {printf "  \033[36m%-22s\033[0m %s\n", $$1, $$2}' \
		$(MAKEFILE_LIST)

# ---- Atomic gates -------------------------------------------------------------
# Go: flotillad and the CLI (the root module) and fleetd (its own module, until it retires). Python:
# the worker and the triage fleet (stdlib only). The bugfix fleet's TypeScript MVP has no lockfile
# and no CI yet (RFC-0001 §11). The replays need the private corpora, so they are `make replay`, run
# on a host, not in CI. test-integration and test-e2e are one script, run by .github/workflows/e2e.yml.
# Without Go installed: make GO=scripts/go.sh GOFMT="scripts/go.sh gofmt" ...

SF_MVP := signal-fleet/mvp
GO     ?= go
GOFMT  ?= gofmt

.PHONY: format
format: ## Apply gofmt to every Go file
	@$(GOFMT) -w cmd internal fleetd && echo "format PASS"

.PHONY: lint
lint: ## gofmt check + go vet (both modules), byte-compile every Python file, llms.txt up to date, no installation facts
	@out="$$($(GOFMT) -l cmd internal fleetd)"; test -z "$$out" || { echo "lint FAIL: gofmt would change:"; echo "$$out"; exit 1; }
	@$(GO) vet ./...
	@cd fleetd && $(if $(filter scripts/%,$(GO)),../$(GO),$(GO)) vet ./...
	@python3 -m compileall -q -x "/fleets/" signal-fleet worker deploy runtime bugfix business plumbing meetings knowledge >/dev/null || { echo "lint FAIL: Python does not compile"; exit 1; }
	@python3 scripts/llms_txt.py --check >/dev/null || { echo "lint FAIL: llms.txt"; python3 scripts/llms_txt.py --check; exit 1; }
	@for d in $$(ls -d fleets/*/flows 2>/dev/null); do $(GO) run ./cmd/flotilla flow expand -check -blocks blocks -registry host/registry.json $$(dirname $$d) || { echo "lint FAIL: the committed routine folders of $$(dirname $$d) differ from their flows' expansion (RFC-0016; fix: flotilla flow expand)"; exit 1; }; done
	@python3 scripts/installation_facts.py >$${TMPDIR:-/var/tmp}/flotilla-installation-facts.log 2>&1 || { echo "lint FAIL: installation facts in the code (vision plan step 7):"; cat $${TMPDIR:-/var/tmp}/flotilla-installation-facts.log; exit 1; }
	@echo "lint PASS"

.PHONY: llms-txt
llms-txt: ## Regenerate llms.txt, the agent-facing index of the docs (scripts/llms_txt.py, llms.config.json)
	@python3 scripts/llms_txt.py --write

.PHONY: test-unit
test-unit: ## test-unit-run with TMPDIR in a folder of its own under ~/.cache/flotilla-tests, removed when it ends (scripts/with-tmp.sh)
	@bash scripts/with-tmp.sh $(MAKE) --no-print-directory test-unit-run

.PHONY: test-unit-run
test-unit-run: ## go test -race (root module) and go test (fleetd), the worker's tests, the triage fleet's unit tests (empty HOME)
	@$(GO) test -race ./...   # -race: version state changes and the scheduler's Bind are concurrent by design (+30 s on 36 s)
	@cd fleetd && $(if $(filter scripts/%,$(GO)),../$(GO),$(GO)) test ./...
	@python3 worker/test_worker.py >$${TMPDIR:-/var/tmp}/flotilla-test_worker.log 2>&1 && echo "PASS worker/test_worker.py" || { echo "FAIL worker/test_worker.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_worker.log; exit 1; }
	@python3 worker/test_heartbeat_station.py >$${TMPDIR:-/var/tmp}/flotilla-test_heartbeat_station.log 2>&1 && echo "PASS worker/test_heartbeat_station.py" || { echo "FAIL worker/test_heartbeat_station.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_heartbeat_station.log; exit 1; }
	@python3 ops/test_ops.py >$${TMPDIR:-/var/tmp}/flotilla-test_ops.log 2>&1 && echo "PASS ops/test_ops.py" || { echo "FAIL ops/test_ops.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_ops.log; exit 1; }
	@python3 ops/test_case_review.py >$${TMPDIR:-/var/tmp}/flotilla-test_case_review.log 2>&1 && echo "PASS ops/test_case_review.py" || { echo "FAIL ops/test_case_review.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_case_review.log; exit 1; }
	@python3 ops/test_sop.py >$${TMPDIR:-/var/tmp}/flotilla-test_sop.log 2>&1 && echo "PASS ops/test_sop.py" || { echo "FAIL ops/test_sop.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_sop.log; exit 1; }
	@python3 ops/test_ranked_watch.py >$${TMPDIR:-/var/tmp}/flotilla-test_ranked_watch.log 2>&1 && echo "PASS ops/test_ranked_watch.py" || { echo "FAIL ops/test_ranked_watch.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_ranked_watch.log; exit 1; }
	@python3 ops/test_disk.py >$${TMPDIR:-/var/tmp}/flotilla-test_disk.log 2>&1 && echo "PASS ops/test_disk.py" || { echo "FAIL ops/test_disk.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_disk.log; exit 1; }
	@python3 ops/test_disk_trend.py >$${TMPDIR:-/var/tmp}/flotilla-test_disk_trend.log 2>&1 && echo "PASS ops/test_disk_trend.py" || { echo "FAIL ops/test_disk_trend.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_disk_trend.log; exit 1; }
	@python3 ops/test_service.py >$${TMPDIR:-/var/tmp}/flotilla-test_service.log 2>&1 && echo "PASS ops/test_service.py" || { echo "FAIL ops/test_service.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_service.log; exit 1; }
	@python3 ops/test_health.py >$${TMPDIR:-/var/tmp}/flotilla-test_health.log 2>&1 && echo "PASS ops/test_health.py" || { echo "FAIL ops/test_health.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_health.log; exit 1; }
	@python3 ops/test_health_probe.py >$${TMPDIR:-/var/tmp}/flotilla-test_health_probe.log 2>&1 && echo "PASS ops/test_health_probe.py" || { echo "FAIL ops/test_health_probe.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_health_probe.log; exit 1; }
	@python3 ops/test_holder.py >$${TMPDIR:-/var/tmp}/flotilla-test_holder.log 2>&1 && echo "PASS ops/test_holder.py" || { echo "FAIL ops/test_holder.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_holder.log; exit 1; }
	@python3 ops/test_verify_run.py >$${TMPDIR:-/var/tmp}/flotilla-test_verify_run.log 2>&1 && echo "PASS ops/test_verify_run.py" || { echo "FAIL ops/test_verify_run.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_verify_run.log; exit 1; }
	@python3 ops/test_host_read.py >$${TMPDIR:-/var/tmp}/flotilla-test_host_read.log 2>&1 && echo "PASS ops/test_host_read.py" || { echo "FAIL ops/test_host_read.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_host_read.log; exit 1; }
	@python3 bugfix/test_bugfix.py >$${TMPDIR:-/var/tmp}/flotilla-test_bugfix.log 2>&1 && echo "PASS bugfix/test_bugfix.py" || { echo "FAIL bugfix/test_bugfix.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_bugfix.log; exit 1; }
	@python3 deps/test_deps.py >$${TMPDIR:-/var/tmp}/flotilla-test_deps.log 2>&1 && echo "PASS deps/test_deps.py" || { echo "FAIL deps/test_deps.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_deps.log; exit 1; }
	@python3 business/test_business.py >$${TMPDIR:-/var/tmp}/flotilla-test_business.log 2>&1 && echo "PASS business/test_business.py" || { echo "FAIL business/test_business.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_business.log; exit 1; }
	@python3 -W error::ResourceWarning plumbing/test_call.py >$${TMPDIR:-/var/tmp}/flotilla-test_call.log 2>&1 && echo "PASS plumbing/test_call.py" || { echo "FAIL plumbing/test_call.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_call.log; exit 1; }
	@python3 meetings/test_meetings.py >$${TMPDIR:-/var/tmp}/flotilla-test_meetings.log 2>&1 && echo "PASS meetings/test_meetings.py" || { echo "FAIL meetings/test_meetings.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_meetings.log; exit 1; }
	@python3 knowledge/test_answer.py >$${TMPDIR:-/var/tmp}/flotilla-test_answer.log 2>&1 && echo "PASS knowledge/test_answer.py" || { echo "FAIL knowledge/test_answer.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_answer.log; exit 1; }
	@timeout 300 python3 bugfix/test_fix.py >$${TMPDIR:-/var/tmp}/flotilla-test_fix.log 2>&1 && echo "PASS bugfix/test_fix.py" || { echo "FAIL bugfix/test_fix.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_fix.log; exit 1; }
	@timeout 240 python3 bugfix/test_spend.py >$${TMPDIR:-/var/tmp}/flotilla-test_spend.log 2>&1 && echo "PASS bugfix/test_spend.py" || { echo "FAIL bugfix/test_spend.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_spend.log; exit 1; }
	@python3 bugfix/test_declared_prompts.py >$${TMPDIR:-/var/tmp}/flotilla-test_declared_prompts.log 2>&1 && echo "PASS bugfix/test_declared_prompts.py" || { echo "FAIL bugfix/test_declared_prompts.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_declared_prompts.log; exit 1; }
	@python3 bugfix/test_callrec_pi.py >$${TMPDIR:-/var/tmp}/flotilla-test_callrec_pi.log 2>&1 && echo "PASS bugfix/test_callrec_pi.py" || { echo "FAIL bugfix/test_callrec_pi.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_callrec_pi.log; exit 1; }
	@timeout 240 python3 bugfix/test_pi_golden.py >$${TMPDIR:-/var/tmp}/flotilla-test_pi_golden.log 2>&1 && echo "PASS bugfix/test_pi_golden.py" || { echo "FAIL bugfix/test_pi_golden.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_pi_golden.log; exit 1; }
	@timeout 280 python3 bugfix/test_differential.py >$${TMPDIR:-/var/tmp}/flotilla-test_differential.log 2>&1 && echo "PASS bugfix/test_differential.py" || { echo "FAIL bugfix/test_differential.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_differential.log; exit 1; }
	@timeout 240 python3 bugfix/test_fix2.py >$${TMPDIR:-/var/tmp}/flotilla-test_fix2.log 2>&1 && echo "PASS bugfix/test_fix2.py" || { echo "FAIL bugfix/test_fix2.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_fix2.log; exit 1; }
	@timeout 60 python3 bugfix/test_triage2.py >$${TMPDIR:-/var/tmp}/flotilla-test_triage2.log 2>&1 && echo "PASS bugfix/test_triage2.py" || { echo "FAIL bugfix/test_triage2.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_triage2.log; exit 1; }
	@timeout 240 python3 bugfix/test_harness.py >$${TMPDIR:-/var/tmp}/flotilla-test_bugfix_harness.log 2>&1 && echo "PASS bugfix/test_harness.py" || { echo "FAIL bugfix/test_harness.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_bugfix_harness.log; exit 1; }
	@timeout 120 python3 bugfix/test_harness_prompts.py >$${TMPDIR:-/var/tmp}/flotilla-test_harness_prompts.log 2>&1 && echo "PASS bugfix/test_harness_prompts.py" || { echo "FAIL bugfix/test_harness_prompts.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_harness_prompts.log; exit 1; }
	@timeout 240 python3 bugfix/test_episodes.py >$${TMPDIR:-/var/tmp}/flotilla-test_episodes.log 2>&1 && echo "PASS bugfix/test_episodes.py" || { echo "FAIL bugfix/test_episodes.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_episodes.log; exit 1; }
	@timeout 280 python3 bugfix/test_seam_pi.py >$${TMPDIR:-/var/tmp}/flotilla-test_seam_pi.log 2>&1 && { if grep -q "skipped" $${TMPDIR:-/var/tmp}/flotilla-test_seam_pi.log; then echo "PASS bugfix/test_seam_pi.py (SKIPPED: the real pi is not on PATH)"; else echo "PASS bugfix/test_seam_pi.py"; fi; } || { echo "FAIL bugfix/test_seam_pi.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_seam_pi.log; exit 1; }
	@timeout 280 python3 bugfix/test_seam_fix2.py >$${TMPDIR:-/var/tmp}/flotilla-test_seam_fix2.log 2>&1 && { if grep -q "skipped" $${TMPDIR:-/var/tmp}/flotilla-test_seam_fix2.log; then echo "PASS bugfix/test_seam_fix2.py (SKIPPED: the real pi is not on PATH)"; else echo "PASS bugfix/test_seam_fix2.py"; fi; } || { echo "FAIL bugfix/test_seam_fix2.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_seam_fix2.log; exit 1; }
	@timeout 120 python3 bugfix/test_stepone.py >$${TMPDIR:-/var/tmp}/flotilla-test_stepone.log 2>&1 && echo "PASS bugfix/test_stepone.py" || { echo "FAIL bugfix/test_stepone.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_stepone.log; exit 1; }
	@python3 seo/test_seo.py >$${TMPDIR:-/var/tmp}/flotilla-test_seo.log 2>&1 && echo "PASS seo/test_seo.py" || { echo "FAIL seo/test_seo.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_seo.log; exit 1; }
	@python3 seo/test_sources.py >$${TMPDIR:-/var/tmp}/flotilla-test_sources.log 2>&1 && echo "PASS seo/test_sources.py" || { echo "FAIL seo/test_sources.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_sources.log; exit 1; }
	@timeout 300 python3 bugfix/test_open_pr.py >$${TMPDIR:-/var/tmp}/flotilla-test_open_pr.log 2>&1 && echo "PASS bugfix/test_open_pr.py" || { echo "FAIL bugfix/test_open_pr.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_open_pr.log; exit 1; }
	@python3 deploy/server/test_deploy.py >$${TMPDIR:-/var/tmp}/flotilla-test_deploy.log 2>&1 && echo "PASS deploy/server/test_deploy.py" || { echo "FAIL deploy/server/test_deploy.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_deploy.log; exit 1; }
	@python3 deploy/server/test_deploy_store.py >$${TMPDIR:-/var/tmp}/flotilla-test_deploy_store.log 2>&1 && echo "PASS deploy/server/test_deploy_store.py" || { echo "FAIL deploy/server/test_deploy_store.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_deploy_store.log; exit 1; }
	@python3 deploy/server/test_checks_green.py >$${TMPDIR:-/var/tmp}/flotilla-test_checks_green.log 2>&1 && echo "PASS deploy/server/test_checks_green.py" || { echo "FAIL deploy/server/test_checks_green.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_checks_green.log; exit 1; }
	@python3 deploy/e2e/test_e2e_helpers.py >$${TMPDIR:-/var/tmp}/flotilla-test_e2e_helpers.log 2>&1 && echo "PASS deploy/e2e/test_e2e_helpers.py" || { echo "FAIL deploy/e2e/test_e2e_helpers.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_e2e_helpers.log; exit 1; }
	@python3 deploy/host/test_remote_install.py >$${TMPDIR:-/var/tmp}/flotilla-test_remote_install.log 2>&1 && echo "PASS deploy/host/test_remote_install.py" || { echo "FAIL deploy/host/test_remote_install.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_remote_install.log; exit 1; }
	@python3 deploy/remote/test_follow.py >$${TMPDIR:-/var/tmp}/flotilla-test_follow.log 2>&1 && echo "PASS deploy/remote/test_follow.py" || { echo "FAIL deploy/remote/test_follow.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_follow.log; exit 1; }
	@h=$$(mktemp -d); HOME=$$h python3 runtime/test_model_client.py >$${TMPDIR:-/var/tmp}/flotilla-test_model_client.log 2>&1 && echo "PASS runtime/test_model_client.py" || { echo "FAIL runtime/test_model_client.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_model_client.log; rm -rf $$h; exit 1; }; rm -rf $$h
	@h=$$(mktemp -d); HOME=$$h python3 runtime/test_contract_routine.py >$${TMPDIR:-/var/tmp}/flotilla-test_contract_routine.log 2>&1 && echo "PASS runtime/test_contract_routine.py" || { echo "FAIL runtime/test_contract_routine.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_contract_routine.log; rm -rf $$h; exit 1; }; rm -rf $$h
	@h=$$(mktemp -d); HOME=$$h python3 runtime/test_loaded.py >$${TMPDIR:-/var/tmp}/flotilla-test_loaded.log 2>&1 && echo "PASS runtime/test_loaded.py" || { echo "FAIL runtime/test_loaded.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_loaded.log; rm -rf $$h; exit 1; }; rm -rf $$h
	@python3 runtime/test_skills.py >$${TMPDIR:-/var/tmp}/flotilla-test_skills.log 2>&1 && echo "PASS runtime/test_skills.py" || { echo "FAIL runtime/test_skills.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_skills.log; exit 1; }
	@python3 runtime/test_sops.py >$${TMPDIR:-/var/tmp}/flotilla-test_sops.log 2>&1 && echo "PASS runtime/test_sops.py" || { echo "FAIL runtime/test_sops.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_sops.log; exit 1; }
	@python3 runtime/test_prompts.py >$${TMPDIR:-/var/tmp}/flotilla-test_prompts.log 2>&1 && echo "PASS runtime/test_prompts.py" || { echo "FAIL runtime/test_prompts.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_prompts.log; exit 1; }
	@python3 runtime/test_toolrec.py >$${TMPDIR:-/var/tmp}/flotilla-test_toolrec.log 2>&1 && echo "PASS runtime/test_toolrec.py" || { echo "FAIL runtime/test_toolrec.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_toolrec.log; exit 1; }
	@python3 runtime/test_hooks.py >$${TMPDIR:-/var/tmp}/flotilla-test_hooks.log 2>&1 && echo "PASS runtime/test_hooks.py" || { echo "FAIL runtime/test_hooks.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_hooks.log; exit 1; }
	@python3 runtime/test_harness.py >$${TMPDIR:-/var/tmp}/flotilla-test_harness.log 2>&1 && echo "PASS runtime/test_harness.py" || { echo "FAIL runtime/test_harness.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_harness.log; exit 1; }
	@python3 runtime/test_adapter.py >$${TMPDIR:-/var/tmp}/flotilla-test_adapter.log 2>&1 && echo "PASS runtime/test_adapter.py" || { echo "FAIL runtime/test_adapter.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_adapter.log; exit 1; }
	@python3 runtime/test_episode_schema.py >$${TMPDIR:-/var/tmp}/flotilla-test_episode_schema.log 2>&1 && echo "PASS runtime/test_episode_schema.py" || { echo "FAIL runtime/test_episode_schema.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_episode_schema.log; exit 1; }
	@python3 runtime/test_station_run.py >$${TMPDIR:-/var/tmp}/flotilla-test_station_run.log 2>&1 && echo "PASS runtime/test_station_run.py" || { echo "FAIL runtime/test_station_run.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_station_run.log; exit 1; }
	@python3 runtime/test_stations.py >$${TMPDIR:-/var/tmp}/flotilla-test_stations.log 2>&1 && echo "PASS runtime/test_stations.py" || { echo "FAIL runtime/test_stations.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_stations.log; exit 1; }
	@python3 runtime/test_recorded.py >$${TMPDIR:-/var/tmp}/flotilla-test_recorded.log 2>&1 && echo "PASS runtime/test_recorded.py" || { echo "FAIL runtime/test_recorded.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_recorded.log; exit 1; }
	@python3 runtime/test_offline_run.py >$${TMPDIR:-/var/tmp}/flotilla-test_offline_run.log 2>&1 && echo "PASS runtime/test_offline_run.py" || { echo "FAIL runtime/test_offline_run.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_offline_run.log; exit 1; }
	@timeout 240 python3 runtime/test_seam_fakeh.py >$${TMPDIR:-/var/tmp}/flotilla-test_seam_fakeh.log 2>&1 && echo "PASS runtime/test_seam_fakeh.py" || { echo "FAIL runtime/test_seam_fakeh.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_seam_fakeh.log; exit 1; }
	@timeout 280 python3 runtime/test_seam_pi.py >$${TMPDIR:-/var/tmp}/flotilla-test_seam_pi_runtime.log 2>&1 && { if grep -q "skipped" $${TMPDIR:-/var/tmp}/flotilla-test_seam_pi_runtime.log; then echo "PASS runtime/test_seam_pi.py (SKIPPED: the real pi is not on PATH)"; else echo "PASS runtime/test_seam_pi.py"; fi; } || { echo "FAIL runtime/test_seam_pi.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_seam_pi_runtime.log; exit 1; }
	@python3 runtime/test_ledger.py >$${TMPDIR:-/var/tmp}/flotilla-test_ledger.log 2>&1 && echo "PASS runtime/test_ledger.py" || { echo "FAIL runtime/test_ledger.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_ledger.log; exit 1; }
	@python3 runtime/test_schemacheck.py >$${TMPDIR:-/var/tmp}/flotilla-test_schemacheck.log 2>&1 && echo "PASS runtime/test_schemacheck.py" || { echo "FAIL runtime/test_schemacheck.py"; tail -30 $${TMPDIR:-/var/tmp}/flotilla-test_schemacheck.log; exit 1; }
	@h=$$(mktemp -d); cd $(SF_MVP) && for t in test_units.py test_capture.py test_scrub.py test_replay_api.py test_dev_filter.py test_shadow_filter.py test_probes.py test_orchestrator_station.py test_ledger_sync_token.py test_writeup.py; do \
	  HOME=$$h SF_OBSERV_DISABLED=1 python3 $$t >$${TMPDIR:-/var/tmp}/flotilla-$$t.log 2>&1 && echo "PASS $$t" || { echo "FAIL $$t"; tail -20 $${TMPDIR:-/var/tmp}/flotilla-$$t.log; rm -rf $$h; exit 1; }; \
	done; rm -rf $$h
	@echo "test-unit PASS"

.PHONY: replay
replay: ## The installation's triage replay gates, from its private fleets repo (SF_REPLAYS: its triage/gates/run.sh; SF_ALERT_RULES)
	@test -n "$${SF_REPLAYS:-}" || { echo "REPLAYS FAIL: SF_REPLAYS is not set (the private fleets repo's triage/gates/run.sh)"; exit 1; }
	@SF_FLOTILLA_MVP=$(CURDIR)/$(SF_MVP) bash "$$SF_REPLAYS"

.PHONY: demo demo-down test-e2e
demo: ## The example fleets running on their stand-ins, left up; the UI on https://localhost:8443 (DEMO_PORT)
	@DEMO=1 bash deploy/e2e/run.sh

demo-down: ## Remove the demo (or a KEEP=1 e2e) stack
	@bash deploy/e2e/run.sh down

test-e2e: ## The compose stack on the dev Docker engine with stand-in services (deploy/e2e/run.sh)
	@bash deploy/e2e/run.sh

.PHONY: test-integration
test-integration: test-e2e ## Integration = the e2e stack (flotillad, worker, proxy together)

# ---- Composite tiers ---------------------------------------------------------

.PHONY: ci-fast
ci-fast: lint test-unit ## What every push must pass (fast feedback, <2min ideal)
	@echo "ci-fast PASS"

.PHONY: ci
ci: ci-fast test-integration docs-lint docs-build ## What every merge must pass (full gate)
	@echo "ci PASS"

# ---- Docs site (MkDocs Material) ---------------------------------------------

$(VENV_DIR):
	$(PYTHON) -m venv $(VENV_DIR)
	$(PIP) install --quiet --upgrade pip

.PHONY: docs-install
docs-install: $(VENV_DIR) ## Install/refresh docs dependencies into .venv
	$(PIP) install --quiet -r $(DOCS_REQS)
	@echo "docs deps installed in $(VENV_DIR)"

.PHONY: docs-serve
docs-serve: docs-install ## Run local docs site at http://$(DOCS_BIND):$(DOCS_PORT)
	$(MKDOCS) serve --dev-addr $(DOCS_BIND):$(DOCS_PORT)

.PHONY: docs-build
docs-build: docs-install ## Build static site into ./site (strict — fails on broken refs)
	$(MKDOCS) build --strict --clean
	@echo "docs built → ./site"

# markdownlint-cli, pinned; a local install of the same version is used when present.
MARKDOWNLINT ?= $(shell markdownlint --version 2>/dev/null | grep -qx 0.50.0 && echo markdownlint || echo npx --yes markdownlint-cli@0.50.0)

.PHONY: docs-lint
docs-lint: ## Lint every Markdown file (.markdownlint.json; .markdownlintignore skips imported fleet code)
	@env -u NODE_OPTIONS $(MARKDOWNLINT) . && echo "docs-lint PASS" || { echo "docs-lint FAIL (make docs-lint-fix fixes most)"; exit 1; }

.PHONY: docs-lint-fix
docs-lint-fix: ## Apply markdownlint's own fixes; long lines are left to fix by hand
	@env -u NODE_OPTIONS $(MARKDOWNLINT) --fix . || true
	@$(MAKE) --no-print-directory docs-lint

.PHONY: docs-validate
docs-validate: docs-lint docs-build ## Markdown lint plus the strict build
	@echo "docs validate OK"

.PHONY: docs-clean
docs-clean: ## Remove built site
	rm -rf site/
	@echo "site/ removed"

.PHONY: clean
clean: docs-clean ## Remove all build artifacts
