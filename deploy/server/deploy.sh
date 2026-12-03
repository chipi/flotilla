#!/usr/bin/env bash
# Deploy flotilla on the control-plane host: one image tag, checked before and after, rolled back on red.
#
#   deploy.sh sha-<7>          deploy that tag (the images CI pushed for that commit)
#   deploy.sh --rollback       go back to the tag deployed before the current one
#
# Runs as the operator account (the production Docker engine is that account's; the installation's ADR-0009).
# Agents run it over SSH, like the installation's other stacks (ADR-0002).
#
# Layout under FLOTILLA_HOME (default ~/flotilla), none of it in git:
#   repo/            a checkout of github.com/chipi/flotilla (the compose file comes from the commit
#                    of the tag being deployed)
#   .env             the installation: FLOTILLA_CONFIG, TRIAGE_ENV_FILE, TRIAGE_STATE_VOLUME
#   config/          flotillad.yaml, callers.yaml, cli.token, worker-triage.token, worker-triage.env,
#                    smokescreen.yaml, egress-acl.yaml (deploy/compose/README.md)
# State and secrets live in Docker volumes (the compose file); secrets.sh refills the secret volumes
# from the host's files on every deploy.
#   deployed.tsv     every deploy: time, tag, commit, result (the previous tag is read from here)
#
# An installation's own deploy hooks (FLOTILLA_DEPLOY_HOOKS in FLOTILLA_HOME/.env: a file in its private
# fleets repo), sourced before the checkout moves. It may define `deploy_gate PREV NOW`, run before a deploy
# (not a rollback); a nonzero status refuses the deploy and restores the checkout. And `deploy_log EVENT OLD
# NEW`, run after a deploy's or a rollback's `up`; it never fails the deploy. Both may use REPO (this
# checkout), H (FLOTILLA_HOME) and envget. Without the file, the deploy says it ran with no installation gate.
#
# The store (flotilla.db in the state volume) is snapshotted before every `up`, rollback included, by a
# throwaway container of the worker image with no network (store_snapshot.py): SQLite's online backup,
# into FLOTILLA_HOME/backups/<tag>-<UTC time>/ with the schema number in SCHEMA; the newest
# FLOTILLA_BACKUPS_KEEP (default 10) are kept. An older flotillad refuses a newer store, so a --rollback
# to a tag that does restores the newest snapshot that tag accepts (flotillad stopped first), or stops
# with nothing changed when there is none. Rows written after that snapshot are lost.
#
# Ends with DEPLOY PASS or DEPLOY FAIL; a deploy and a rollback each write an ops_event/v1 line to
# VictoriaLogs (event_type deploy, service flotilla).
set -uo pipefail
export PATH=$PATH:/usr/local/bin:/usr/bin:/bin   # appended: an SSH session's PATH lacks /usr/local/bin (docker)
H="${FLOTILLA_HOME:-$HOME/flotilla}"
REPO="$H/repo"
LOG="$H/deployed.tsv"
VLOGS="${VLOGS:-http://127.0.0.1:9428}"
say() { printf '%s\n' "$*"; }
# store_snapshot.py is read now: a rollback moves the checkout to an older commit that may not have it
STORE_HELPER="$(cat "$REPO/deploy/server/store_snapshot.py" 2>/dev/null)"
BACKUPS="$H/backups"
KEEP="${FLOTILLA_BACKUPS_KEEP:-10}"
HEALTH_TRIES="${FLOTILLA_HEALTH_TRIES:-30}"
HEALTH_SLEEP="${FLOTILLA_HEALTH_SLEEP:-2}"
REMOTE_TRIES="${FLOTILLA_REMOTE_TRIES:-12}"; REMOTE_SLEEP="${FLOTILLA_REMOTE_SLEEP:-5}"
UP_TRIES="${FLOTILLA_UP_TRIES:-3}"; UP_SLEEP="${FLOTILLA_UP_SLEEP:-10}"
die() { say "DEPLOY FAIL: $*"; event failure "${TAG:-?}" "$*"; exit 1; }

event() {  # status tag message
  local line
  line=$(printf '{"_time":"%s","schema":"ops_event/v1","event_type":"deploy","service":"flotilla","environment":"operations","app":"flotilla","env":"operations","status":"%s","release":"%s","sha":"%s","host":"%s","_msg":"deploy %s flotilla %s: %s"}' \
    "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$1" "$2" "${2#sha-}" "$(hostname -s)" "$1" "$2" "${3//\"/\'}")
  curl -s -m 10 -o /dev/null -X POST -H 'Content-Type: application/stream+json' \
    "$VLOGS/insert/jsonline?_stream_fields=app,env,service,environment,event_type&_time_field=_time&_msg_field=_msg" \
    --data-binary "$line" || say "(deploy event not written: VictoriaLogs unreachable)"
}

[ -f "$H/.env" ] || die "$H/.env missing (deploy/compose/README.md)"
[ -d "$REPO/.git" ] || die "$REPO is not a checkout of chipi/flotilla"
[ -n "$STORE_HELPER" ] || die "$REPO/deploy/server/store_snapshot.py missing: check out a commit that has it, then run this again"

previous() { awk -F'\t' '$4=="pass"{t=$2} END{print t}' "$LOG" 2>/dev/null; }
# the tag of the image the flotillad container runs (empty when there is none)
running_tag() { local i; i="$(docker inspect -f '{{.Config.Image}}' flotillad 2>/dev/null)"; [ -n "$i" ] && printf '%s' "${i##*:}"; }
CURRENT="$(previous)"
CURRENT_COMMIT="$(awk -F'\t' '$4=="pass"{c=$3} END{print c}' "$LOG" 2>/dev/null)"
# what runs is the truth: a log row can be wrong (2026-11-20: a pass logged for an up that never happened made the
# next failure find "no earlier tag"), so a running flotillad of another tag is the one to come back to
RUNNING="$(running_tag 2>/dev/null)"
if [ -n "$RUNNING" ] && [ "$RUNNING" != "$CURRENT" ]; then
  say "the log's last pass is ${CURRENT:-none}, but flotillad runs $RUNNING: $RUNNING is the tag to come back to"
  CURRENT="$RUNNING"; CURRENT_COMMIT="${RUNNING#sha-}"
fi
envget() { (set -a; . "$H/.env" >/dev/null 2>&1; eval "printf '%s' \"\${$1:-}\""); }
HOOKS="$(envget FLOTILLA_DEPLOY_HOOKS)"
if [ -n "$HOOKS" ]; then
  [ -f "$HOOKS" ] || die "FLOTILLA_DEPLOY_HOOKS names $HOOKS, which is not there"
  # shellcheck disable=SC1090
  . "$HOOKS"
fi
has() { declare -F "$1" >/dev/null; }
STATE_VOL="$(envget FLOTILLA_STATE_VOLUME)"; STATE_VOL="${STATE_VOL:-flotilla-state}"   # as the compose file names it
REGISTRY="$(envget FLOTILLA_REGISTRY)"; REGISTRY="${REGISTRY:-ghcr.io/chipi}"
FLOTILLA_FLEETS_DIR="$(envget FLOTILLA_FLEETS_DIR)"   # the installation's own fleets (compose/fleets.yml)
EVENT=deploy
if [ "${1:-}" = --rollback ]; then
  TAG="$(awk -F'\t' '$4=="pass"{p=c; c=$2} END{print p}' "$LOG" 2>/dev/null)"
  [ -n "$TAG" ] || die "no earlier passing deploy to roll back to"
  say "rollback: $CURRENT -> $TAG"
  EVENT=rollback
else
  TAG="${1:-}"
fi
[[ "$TAG" =~ ^sha-[0-9a-f]{7}$ ]] || die "usage: deploy.sh sha-<7> | --rollback"

# With FLOTILLA_FLEETS_DIR set, the installation's own fleets are mounted over the image's
# (deploy/compose/fleets.yml); a commit older than that file runs the image's.
compose() {
  (cd "$REPO" && set -a && . "$H/.env" && set +a && export FLOTILLA_TAG="$1" && f=(-f deploy/compose/docker-compose.yml) &&
    { [ -z "${FLOTILLA_FLEETS_DIR:-}" ] || [ ! -f deploy/compose/fleets.yml ] || f+=(-f deploy/compose/fleets.yml); } &&
    docker compose --env-file "$H/.env" "${f[@]}" "${@:2}")
}

# store_run TAG MODE: store_snapshot.py in a throwaway container of that tag's worker image (python3 and
# sqlite3 are in it; flotillad's is distroless). No network, read-only root, uid 65532 = flotillad's, so the
# files stay the ones it opens. Data goes over stdin and stdout, never through a host mount.
store_run() {
  docker run --rm -i --network none --read-only --cap-drop ALL --security-opt no-new-privileges:true \
    --user 65532:65532 --tmpfs /tmp:size=512m --memory 1g -v "$STATE_VOL:/v" \
    --entrypoint python3 "$REGISTRY/flotilla-worker-triage:$1" -c "$STORE_HELPER" "${@:2}"
}

# snapshot TAG: the store, consistent, into $BACKUPS/TAG-<UTC>/. Sets SNAP (empty when there is
# no store yet). Fails, with nothing written under its final name, when the copy is not a sound database.
snapshot() {
  SNAP=""
  local dir n tmp rc
  dir="$BACKUPS/$1-$(date -u +%Y%m%dT%H%M%SZ)"
  n=1; while [ -e "$dir" ]; do n=$((n+1)); dir="${dir%-[0-9]}-$n"; done   # two in one second
  tmp="$dir.partial"
  mkdir -p -m 700 "$BACKUPS" "$tmp" || return 1   # the store holds sessions and approvals: owner only
  (umask 077; store_run "$1" backup </dev/null >"$tmp/flotilla.db"); rc=$?
  if [ "$rc" = 3 ]; then rm -rf "$tmp"; say "no store in $STATE_VOL yet (a first install): nothing to snapshot"; return 0; fi
  [ "$rc" = 0 ] || { rm -rf "$tmp"; return 1; }
  n="$(store_run "$1" inspect <"$tmp/flotilla.db")" && [[ "$n" =~ ^SCHEMA\ ([0-9]+)$ ]] || { rm -rf "$tmp"; return 1; }
  printf '%s\n' "${BASH_REMATCH[1]}" >"$tmp/SCHEMA"
  printf 'deploy of %s from %s\n' "$1" "${CURRENT:-none}" >"$tmp/WHY"
  mv "$tmp" "$dir" || return 1
  SNAP="$dir"
  say "snapshot: $dir (schema ${BASH_REMATCH[1]})"
}

# the snapshots of this script, newest first (the time in the name; -N for a second one in a second)
snapshots() {
  find "$BACKUPS" -maxdepth 1 -type d -name 'sha-???????-????????T??????Z*' ! -name '*.partial' 2>/dev/null \
    | awk -F/ '{n=split($NF,a,"-"); print a[3] "\t" (a[4]==""?0:a[4]) "\t" $0}' | sort -k1,1r -k2,2nr | cut -f3
}
prune_snapshots() {
  local d
  snapshots | tail -n +$((KEEP+1)) | while IFS= read -r d; do rm -rf "$d"; done
}
trap prune_snapshots EXIT

# fitting_snapshot LIMIT: the newest snapshot of a store this flotillad can run (schema <= LIMIT)
fitting_snapshot() {
  local d
  while IFS= read -r d; do
    [ -f "$d/SCHEMA" ] && [ -f "$d/flotilla.db" ] && [ "$(cat "$d/SCHEMA")" -le "$1" ] && { printf '%s\n' "$d"; return 0; }
  done < <(snapshots)
  return 1
}

# tag_schema COMMIT: how many schema steps that commit's flotillad knows (its store.go); empty when unknown
tag_schema() {
  git -C "$REPO" show "$1:internal/store/store.go" 2>/dev/null \
    | awk '/^var schema = \[\]string\{/{b=1;next} b&&/^\}/{exit} b{n+=gsub(/`/,"`")} END{if (n>0) print n/2}'
}

restore_checkout() {  # after a refusal that changed nothing
  [ -z "$CURRENT_COMMIT" ] || git -C "$REPO" -c advice.detachedHead=false checkout -q --detach "$CURRENT_COMMIT"
}

# up_tag TAG: compose up, again (up to UP_TRIES, UP_SLEEP apart) when the engine drops mid-up: the containers it made are then
# created and never started, and the next up starts them (2026-11-20/21: "Cannot connect to the Docker daemon" mid-up four times,
# each a few seconds; one left flotillad unstarted for two hours). The exit is the last try's; every failed try is said.
up_tag() {
  local t="$1" n rc=1
  for n in $(seq 1 "$UP_TRIES"); do
    compose "$t" up -d --remove-orphans 2>&1 | sed 's/^/   /'
    rc=${PIPESTATUS[0]}
    [ "$rc" = 0 ] && break
    say "compose up exited $rc (try $n of $UP_TRIES)"
    [ "$n" -lt "$UP_TRIES" ] && sleep "$UP_SLEEP"
  done
  unprefix "$t"
  return "$rc"
}

# unprefix TAG: an up stopped mid-replace leaves the new container under compose's temporary <old id>_<name>, and an up that
# recreates nothing never renames it (2026-12-03: ten, after a stop the engine did not confirm in time), so `docker exec <name>`
# (deploy_fleets.sh) finds nothing. Each gets its name back, unless another container holds that name.
unprefix() {
  local n plain
  while IFS= read -r n; do
    [[ "$n" =~ ^[0-9a-f]{12}_(.+)$ ]] || continue
    plain="${BASH_REMATCH[1]}"
    if docker inspect --type container "$plain" >/dev/null 2>&1; then
      say "WARN container $n not renamed: $plain exists"
    elif docker rename "$n" "$plain"; then
      say "WARN container $n renamed $plain (a compose up stopped mid-replace)"
    else
      say "WARN container $n not renamed"
    fi
  done < <(compose "$1" ps -a --format '{{.Name}}' 2>/dev/null)
}

# wait_healthy [TAG]: flotillad answers and its workers are ok, and (with TAG) it is TAG's flotillad: a healthy
# flotillad of the tag before is not a passed deploy (2026-11-20: an up the engine dropped left the old one running)
wait_healthy() {
  local _
  for _ in $(seq 1 "$HEALTH_TRIES"); do
    if docker exec flotillad /usr/local/bin/flotilla health >/dev/null 2>&1 \
       && docker exec flotillad /usr/local/bin/flotilla status 2>/dev/null | grep -q '"ok":true' \
       && { [ -z "${1:-}" ] || [ "$(running_tag)" = "$1" ]; }; then return 0; fi
    sleep "$HEALTH_SLEEP"
  done
  return 1
}

say "== checkout ${TAG#sha-}"
git -C "$REPO" fetch -q origin || die "git fetch failed"
COMMIT="$(git -C "$REPO" rev-parse --verify -q "${TAG#sha-}^{commit}")" || die "no commit ${TAG#sha-} in chipi/flotilla"
git -C "$REPO" -c advice.detachedHead=false checkout -q --detach "$COMMIT" || die "checkout failed"

# a deploy ships only a commit whose ci-fast, e2e and no-effect are green (images build only after ci-fast since the CI
# change, but an image can predate that; e2e and no-effect run beside the images, so a deploy waits for them: no-effect is the
# proof that a shadow version changes nothing, docs/wip/v2-design.md section 4); a docs-only commit has no e2e or no-effect run.
# A rollback goes back to a tag that was deployed, so it skips this
if [ "$EVENT" = deploy ] && [ -z "${FLOTILLA_SKIP_CHECKS:-}" ]; then
  say "== the commit's checks"
  if ! bash "$REPO/deploy/server/checks_green.sh" "$COMMIT" ci-fast 'e2e?' 'no-effect?' | sed 's/^/   /'; then   # pipefail: the script's status
    [ -n "$CURRENT_COMMIT" ] && git -C "$REPO" -c advice.detachedHead=false checkout -q --detach "$CURRENT_COMMIT"
    die "checks are not green for $TAG (FLOTILLA_SKIP_CHECKS=\"<why>\" deploys it anyway)"
  fi
elif [ "$EVENT" = deploy ]; then
  say "== the commit's checks: skipped ($FLOTILLA_SKIP_CHECKS)"
fi

if [ "$EVENT" = deploy ] && has deploy_gate; then
  say "== the installation's deploy gate (${CURRENT_COMMIT:0:7} -> ${COMMIT:0:7})"
  if ! deploy_gate "$CURRENT_COMMIT" "$COMMIT" | sed 's/^/   /'; then   # pipefail: the gate's status
    [ -n "$CURRENT_COMMIT" ] && git -C "$REPO" -c advice.detachedHead=false checkout -q --detach "$CURRENT_COMMIT"
    die "the installation's deploy gate failed or did not run for $TAG"
  fi
elif [ "$EVENT" = deploy ]; then
  say "== no installation deploy gate (FLOTILLA_DEPLOY_HOOKS: ${HOOKS:-unset}${HOOKS:+ defines none})"
fi

say "== pull $TAG"
compose "$TAG" pull -q || die "images for $TAG not pullable (did the images workflow run for ${TAG#sha-}?)"

say "== secrets into their volumes (a rotated secret is picked up here)"
FLOTILLA_HOME="$H" bash "$REPO/deploy/server/secrets.sh" "$TAG" | sed 's/^/   /'
[ "${PIPESTATUS[0]}" = 0 ] || die "secrets.sh failed"

say "== check config, callers, specs and the store's schema with the new flotillad"
OUT="$(compose "$TAG" run --rm --no-deps flotillad -config /etc/flotilla/flotillad.yaml -check 2>&1)"
say "$OUT" | sed 's/^/   /'
REFUSED=0
if ! grep -q "^CHECK PASS" <<<"$OUT"; then
  if [ "$EVENT" = rollback ] && grep -q "newer than this flotillad" <<<"$OUT"; then
    REFUSED=1
  else
    restore_checkout
    die "flotillad -check failed for $TAG (nothing was stopped)$(grep -q 'newer than this flotillad' <<<"$OUT" && echo ": the store is newer than $TAG runs; deploy.sh --rollback restores a snapshot")"
  fi
fi
# The host agents update themselves from flotillad's signed build: an image built without the release key would leave them at their old
# version for good. A tag whose -check says nothing about builds (older than this line) is not refused; a rollback is not either.
if [ "$EVENT" != rollback ] && grep -q "^host agent builds: no signed agent builds" <<<"$OUT"; then
  restore_checkout
  die "$TAG carries no signed host agent builds (its image was built without the release key): the host agents could not update from it (nothing was stopped)"
fi
# The newest schema $TAG accepts: from its -check's refusal, or, for a tag whose -check does not look at the
# store (older than this check), from the schema steps in its source.
LIMIT="$(sed -n 's/.*newer than this flotillad (\([0-9][0-9]*\)).*/\1/p' <<<"$OUT" | head -1)"
[ -n "$LIMIT" ] || LIMIT="$(tag_schema "$COMMIT")"
LIVE="$(store_run "$TAG" schema </dev/null)" || { restore_checkout; die "could not read the store's schema (nothing was stopped)"; }
if [ -n "$LIMIT" ] && [ "$LIVE" -gt "$LIMIT" ]; then REFUSED=1; fi
if [ "$REFUSED" = 1 ] && [ "$EVENT" != rollback ]; then
  restore_checkout
  die "the store is at schema $LIVE and $TAG runs up to ${LIMIT:-?}: deploy.sh --rollback restores a snapshot (nothing was stopped)"
fi
RESTORE=""
if [ "$REFUSED" = 1 ]; then
  say "== $TAG accepts store schema up to $LIMIT and the store is at $LIVE: a snapshot is needed"
  RESTORE="$(fitting_snapshot "$LIMIT")" || {
    restore_checkout
    die "no snapshot with schema <= $LIMIT in $BACKUPS (have: $(for d in $(snapshots); do printf '%s=%s ' "$(basename "$d")" "$(cat "$d/SCHEMA" 2>/dev/null)"; done)): nothing was stopped, restored or changed"
  }
  say "   will restore $RESTORE (schema $(cat "$RESTORE/SCHEMA"), $(cat "$RESTORE/WHY" 2>/dev/null))"
fi

say "== snapshot the store"
snapshot "$TAG" || { restore_checkout; die "snapshot of the store failed (nothing was stopped)"; }

if [ -n "$RESTORE" ]; then
  say "== restore the store from $RESTORE"
  compose "$TAG" stop flotillad 2>&1 | sed 's/^/   /'
  store_run "$TAG" restore <"$RESTORE/flotilla.db" | sed 's/^/   /'
  [ "${PIPESTATUS[0]}" = 0 ] || die "restoring $RESTORE failed: flotillad is stopped, the store may be half restored; the snapshot of what was there is ${SNAP:-none}"
  RESTORED="restored the store from $RESTORE (schema $(cat "$RESTORE/SCHEMA")); rows written after it are lost, what was there is kept in ${SNAP:-no snapshot}"
  say "   $RESTORED"
  OUT="$(compose "$TAG" run --rm --no-deps flotillad -config /etc/flotilla/flotillad.yaml -check 2>&1)"
  say "$OUT" | sed 's/^/   /'
  grep -q "^CHECK PASS" <<<"$OUT" || die "flotillad -check still fails for $TAG after the restore: flotillad is stopped"
fi

# fall_back TAG COMMIT: bring TAG back after an unhealthy up; 0 only when it is running and healthy. The
# unhealthy flotillad may have moved the store past what TAG accepts: the snapshot taken for this run (or,
# failing that, the newest that fits) is restored first, as a rollback does. Sets FALL_BACK_WHY on failure.
fall_back() {
  local t="$1" c="$2" out limit live snap
  FALL_BACK_WHY=""
  git -C "$REPO" -c advice.detachedHead=false checkout -q --detach "${t#sha-}" || { FALL_BACK_WHY="checkout of $t failed"; return 1; }
  compose "$t" stop flotillad >/dev/null 2>&1
  out="$(compose "$t" run --rm --no-deps flotillad -config /etc/flotilla/flotillad.yaml -check 2>&1)"
  limit="$(sed -n 's/.*newer than this flotillad (\([0-9][0-9]*\)).*/\1/p' <<<"$out" | head -1)"
  [ -n "$limit" ] || limit="$(tag_schema "$c")"
  live="$(store_run "$t" schema </dev/null)" || { FALL_BACK_WHY="could not read the store's schema"; return 1; }
  if [ -n "$limit" ] && [ "$live" -gt "$limit" ]; then
    if [ -n "${SNAP:-}" ] && [ -f "$SNAP/SCHEMA" ] && [ "$(cat "$SNAP/SCHEMA")" -le "$limit" ]; then snap="$SNAP"; else snap="$(fitting_snapshot "$limit")"; fi
    [ -n "$snap" ] || { FALL_BACK_WHY="the store is at schema $live, $t runs up to $limit, and no snapshot fits ($BACKUPS)"; return 1; }
    store_run "$t" restore <"$snap/flotilla.db" | sed 's/^/   /'
    [ "${PIPESTATUS[0]}" = 0 ] || { FALL_BACK_WHY="restoring $snap failed"; return 1; }
    say "   restored the store from $snap (schema $(cat "$snap/SCHEMA")); rows written after it are lost"
  fi
  up_tag "$t" >/dev/null || { FALL_BACK_WHY="compose up of $t failed $UP_TRIES times"; return 1; }
  wait_healthy "$t" || { FALL_BACK_WHY="it did not come up healthy either"; return 1; }
}

say "== up"
# A deploy stand-down on this host (RFC-0004 §5.1): plans on it are deferred while the stack changes.
# FLOTILLA_STANDDOWN_HOST in .env names it; unset, none is taken. Never blocks the deploy.
if [ -n "$(envget FLOTILLA_STANDDOWN_HOST)" ] && [ -f "$REPO/deploy/server/standdown.sh" ]; then   # an older tag has none
  bash "$REPO/deploy/server/standdown.sh" "$(envget FLOTILLA_STANDDOWN_HOST)" 30m "flotilla $TAG" | sed 's/^/   /'
fi
# A container whose mounted config changed must restart to read it: compose recreates a container
# only when its own definition changes, never for a changed bind-mounted file. Each service's config
# files are hashed into its environment, so a changed file is a changed definition (found 2026-11-09:
# a models section added to flotillad.yaml reached -check, but not the running flotillad).
cfghash() { for f in "$@"; do printf '%s\n' "$f"; cat "$f" 2>/dev/null; done | { shasum -a 256 2>/dev/null || sha256sum; } | cut -c1-16; }
CFG="$(envget FLOTILLA_CONFIG)"
# host-ca/: flotillad reads the intermediate and the signing key only at start, so a rotated one
# (docs/operations/host-keys.md) must recreate it too; so must a rotated hook secret (hooks/, read at start)
FLOTILLA_CONFIG_HASH_FLOTILLAD="$(cfghash "$CFG/flotillad.yaml" "$CFG/callers.yaml" "$CFG/cli.token" "$CFG/worker-triage.token" "$CFG/worker-triage-candidate.token" "$CFG/worker-triage-shadow.token" "$CFG/worker-ops-read.token" "$CFG/worker-ops-act-host.token" "$CFG/worker-bugfix.token" "$CFG/worker-bugfix-act.token" "$CFG/worker-marketing.token" "$CFG/worker-plumbing.token" "$CFG/worker-reads.token" "$(envget FLOTILLA_ERRORS_DSN_FILE)" "$(envget FLOTILLA_ERRORS_SHADOW_DSN_FILE)" \
  "$CFG/host-ca/intermediate.crt" "$CFG/host-ca/root.crt" "$CFG/host-ca/signing.key" "$CFG"/hooks/*.secret)"
FLOTILLA_CONFIG_HASH_EGRESS="$(cfghash "$CFG/smokescreen.yaml" "$CFG/egress-acl.yaml")"
FLOTILLA_CONFIG_HASH_EGRESS_BUGFIX="$(cfghash "$CFG/smokescreen.yaml" "$CFG/egress-bugfix-acl.yaml")"
FLOTILLA_CONFIG_HASH_EGRESS_SEO="$(cfghash "$CFG/smokescreen-seo.yaml" "$CFG/egress-seo-acl.yaml")"
FLOTILLA_CONFIG_HASH_EGRESS_PLUMBING="$(cfghash "$CFG/smokescreen-plumbing.yaml" "$CFG/egress-plumbing-acl.yaml")"
FLOTILLA_CONFIG_HASH_EGRESS_READS="$(cfghash "$CFG/smokescreen-reads.yaml" "$CFG/egress-reads-acl.yaml")"
FLOTILLA_CONFIG_HASH_EGRESS_SHADOW="$(cfghash "$CFG/smokescreen.yaml" "$CFG/egress-shadow-acl.yaml")"
export FLOTILLA_CONFIG_HASH_FLOTILLAD FLOTILLA_CONFIG_HASH_EGRESS FLOTILLA_CONFIG_HASH_EGRESS_BUGFIX FLOTILLA_CONFIG_HASH_EGRESS_SEO FLOTILLA_CONFIG_HASH_EGRESS_PLUMBING FLOTILLA_CONFIG_HASH_EGRESS_READS FLOTILLA_CONFIG_HASH_EGRESS_SHADOW
up_tag "$TAG"; UP_RC=$?
[ "$UP_RC" = 0 ] || say "compose up exited $UP_RC after $UP_TRIES tries"
if has deploy_log; then deploy_log "$EVENT" "$CURRENT_COMMIT" "$COMMIT" | sed 's/^/   /'; fi
if [ "$UP_RC" != 0 ] || ! wait_healthy "$TAG"; then
  printf '%s\t%s\t%s\t%s\n' "$(date -u +%FT%TZ)" "$TAG" "$COMMIT" fail >> "$LOG"
  if [ -n "$CURRENT" ] && [ "$CURRENT" != "$TAG" ]; then
    say "flotillad or the worker did not come up healthy: back to $CURRENT"
    if fall_back "$CURRENT" "$CURRENT_COMMIT"; then
      if has deploy_log; then deploy_log rollback "$COMMIT" "$CURRENT_COMMIT" | sed 's/^/   /'; fi
      if [ "$EVENT" = rollback ]; then
        event failure "$TAG" "rollback target unhealthy; $CURRENT is running again"
        say "DEPLOY FAIL (rollback to $TAG): not healthy; $CURRENT is running and healthy again, $TAG is not"
      else
        event failure "$TAG" "unhealthy after up; rolled back to $CURRENT"
        say "rolled back to $CURRENT (running and healthy)"
        say "DEPLOY FAIL ($TAG): rolled back to $CURRENT"
      fi
    else
      event failure "$TAG" "unhealthy after up; $CURRENT could not be brought back: $FALL_BACK_WHY"
      say "DEPLOY FAIL ($TAG): $CURRENT is NOT running and healthy: $FALL_BACK_WHY"
    fi
    exit 1
  fi
  die "flotillad or the worker did not come up healthy (no earlier tag to roll back to)"
fi
# a remote worker refused for its version, or not connected, is no failure of this deploy (its machine upgrades after flotillad),
# but it runs nothing until it does: say so (2026-12-03, a pass with four refused workers and nothing said). Its link reconnects
# after the restart within seconds, so a "not connected" is looked at again before it is said
for _ in $(seq 1 "$REMOTE_TRIES"); do
  STATUS_OUT="$(docker exec flotillad /usr/local/bin/flotilla status)"
  printf '%s\n' "$STATUS_OUT" | grep -q '^worker [^:]*: .*"error":"not connected".*"remote":true' || break
  sleep "$REMOTE_SLEEP"
done
printf '%s\n' "$STATUS_OUT" | sed 's/^/   /'
printf '%s\n' "$STATUS_OUT" | sed -n 's/^worker \([^:]*\): .*"error":"refused: \([^"]*\)".*"remote":true.*/\1 \2/p' | while read -r w why; do
  say "WARN remote worker $w refused: $why; set FLOTILLA_TAG=$TAG in its machine's remote stack (deploy/remote/README.md)"
done
printf '%s\n' "$STATUS_OUT" | sed -n 's/^worker \([^:]*\): .*"error":"not connected".*"remote":true.*/\1/p' | while read -r w; do
  say "WARN remote worker $w not connected after $((REMOTE_TRIES * REMOTE_SLEEP))s; its machine's remote stack runs FLOTILLA_TAG=$TAG once it is up (deploy/remote/README.md)"
done
printf '%s\t%s\t%s\t%s\n' "$(date -u +%FT%TZ)" "$TAG" "$COMMIT" pass >> "$LOG"
event success "$TAG" "up and healthy (previous ${CURRENT:-none})${RESTORED:+; $RESTORED}"
[ "$EVENT" != rollback ] || say "rolled back to $TAG (running and healthy)${RESTORED:+; $RESTORED}"
say "DEPLOY PASS ($TAG)"
