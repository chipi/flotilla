#!/usr/bin/env bash
# The remote stack follows flotillad's version (RFC-0011). A link flotillad refuses for its version writes
# flotillad's tag to follow/<identity>.version (a link older than its -follow flag: state/<identity>/flotillad-version,
# which the path unit cannot see but this still reads); flotilla-remote-follow.path starts this, which checks out
# that commit of main in the deploy checkout, sets FLOTILLA_TAG in .env and restarts flotilla-remote.service.
# Only a tag of a commit on origin/main is followed; one tried in the last 10 minutes is not tried again.
# Everything runs inside main, read whole before it starts, so checking out another version of this file mid-run is safe.
set -euo pipefail

main() {
  local remote="${FLOTILLA_REMOTE:-$HOME/flotilla-remote}"
  local checkout="${FLOTILLA_CHECKOUT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}"
  local unit="${FLOTILLA_REMOTE_UNIT:-flotilla-remote.service}"
  local env="$remote/.env" tried="$remote/.follow-tried" tag="" f v

  for f in "$remote"/follow/*.version "$remote"/state/*/flotillad-version; do
    [ -f "$f" ] || continue
    v="$(head -c 64 "$f" | tr -d '[:space:]')"
    rm -f "$f"
    if [[ "$v" =~ ^sha-[0-9a-f]{7}$ ]]; then
      tag="$v"
    else
      echo "follow: ignored a version that is not a tag in $f"
    fi
  done
  [ -n "$tag" ] || { echo "follow: nothing to follow"; return 0; }

  local current
  current="$(sed -n 's/^FLOTILLA_TAG=//p' "$env")"
  if [ "$current" = "$tag" ]; then
    echo "follow: already at $tag"
    return 0
  fi
  if [ -f "$tried" ] && [ "$(cut -d' ' -f1 "$tried")" = "$tag" ] \
     && [ $(( $(date +%s) - $(cut -d' ' -f2 "$tried") )) -lt 600 ]; then
    echo "follow: $tag was tried in the last 10 minutes; not again"
    return 0
  fi
  echo "$tag $(date +%s)" > "$tried"

  local commit="${tag#sha-}"
  git -C "$checkout" fetch --quiet origin main
  if ! git -C "$checkout" merge-base --is-ancestor "$commit" origin/main 2>/dev/null; then
    echo "follow: $tag is not a commit on origin/main; not followed" >&2
    return 1
  fi
  git -C "$checkout" checkout --quiet --detach "$commit"
  sed -i "s/^FLOTILLA_TAG=.*/FLOTILLA_TAG=$tag/" "$env"
  echo "follow: $current -> $tag; restarting $unit"
  systemctl --user restart "$unit"
  echo "follow: at $tag"
}

main "$@"
