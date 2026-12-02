#!/usr/bin/env bash
# follow.sh <workspace folder> — on the Mac, while agterm runs: show every session of this workspace's box here.
#   Every few seconds it reads the box tree over ssh. Each live session of the box workspace (named by
#   settings.json `agterm_workspace`) that no Mac row shows is attached: a top-level one at the end of that
#   workspace on this Mac, a companion under the row of its parent. A Mac row whose box session ended or is gone
#   from the box is closed; the box session itself is never touched. The selected session stays selected. While the
#   workspace is folded here nothing is attached or closed, and a folded row gets no new companion until it unfolds,
#   because an attach selects its row and the sidebar unfolds to show it. remote.sh and reattach.sh start it; a lock keeps one
#   follower per workspace. It stops when agterm stops answering.
#   The Mac row of `auto main` (remote-session.json `box_session_id`) owns the follower. When the owner closes that
#   row while agterm runs, the follower closes every other row of the box workspace here, writes `closed: true` to
#   remote-session.json and stops; it never starts again until remote.sh writes the file anew. An agterm quit writes
#   no flag, so the next start of agterm shows everything again. When auto main ended in the box, the follower
#   closes the rows and stops.
set -uo pipefail

W="${1:?usage: follow.sh <workspace folder>}"
f="$W/.workspace/autopilot/remote-session.json"
[ -f "$f" ] || { echo "follow: $f is missing: run /autopilot remote first" >&2; exit 1; }
alias="$(jq -r '.box_alias // empty' "$f")"
ws="$(jq -r '.agterm_workspace // empty' "$W/.workspace/settings.json" 2>/dev/null)"
[ -n "$alias" ] && [ -n "$ws" ] || { echo "follow: box_alias or agterm_workspace is missing" >&2; exit 1; }
closed_msg="follow: auto main was closed on this Mac: /autopilot remote shows it again"
[ "$(jq -r '.closed // false' "$f")" != true ] || { echo "$closed_msg"; exit 0; }

lock="$W/.workspace/autopilot/follow.lock"
if ! mkdir "$lock" 2>/dev/null; then
  pid="$(cat "$lock/pid" 2>/dev/null || true)"
  if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then exit 0; fi
  rm -rf "$lock" && mkdir "$lock" || exit 1
fi
echo $$ > "$lock/pid"
trap 'rm -rf "$lock"' EXIT

sock=()
s="${AGT_SOCKET:-${AGTERM_SOCKET:-}}"
[ -z "$s" ] || sock=(--socket "$s")
C() { agtermctl "$@" ${sock[@]+"${sock[@]}"}; }
# one ssh connection for all reads; a Unix socket path holds at most 104 bytes on macOS, and ssh adds
# 17 bytes to it while it creates the socket, so the path stays short (never under the workspace folder)
ctl_path="$HOME/.ssh/ap-%C"
box_tree() {
  ssh -o BatchMode=yes -o ConnectTimeout=8 -o ControlMaster=auto -o ControlPersist=60 -o ControlPath="$ctl_path" \
    "$alias" '$HOME/.local/bin/agtermctl tree --json' 2>/dev/null
}

misses=0 main_seen=0 main_gone=0
while :; do
  # remote.sh may write the file anew for a new auto main while this follower runs
  main="$(jq -r '.box_session_id // empty' "$f" 2>/dev/null)"
  [ "$(jq -r '.closed // false' "$f" 2>/dev/null)" != true ] || { echo "$closed_msg"; exit 0; }
  mac="$(C tree --json 2>/dev/null)"
  if [ -z "$mac" ]; then
    misses=$((misses + 1))
    [ "$misses" -lt 6 ] || exit 0
    sleep 5; continue
  fi
  misses=0
  box="$(box_tree)"
  if [ -z "$box" ]; then sleep 10; continue; fi
  # live box sessions of the workspace, top-level ones first: `<id> <parent id or ->`
  live="$(jq -r --arg ws "$ws" '[.result.tree.workspaces[]? | select(.name == $ws) | .sessions[]?
    | select((.ended // false) | not)] | sort_by(.parent != null) | .[] | "\(.id) \(.parent // "-")"' <<<"$box")"
  # every live box session, in any box workspace: a row of another workspace on the same box stays
  alive="$(jq -r '.result.tree.workspaces[]?.sessions[]? | select((.ended // false) | not) | .id' <<<"$box")"
  # Mac rows attached from this box: `<row id> <box session id>`
  shown="$(jq -r --arg h "$alias" '.. | objects | select(.remoteSessionID? != null and (.remoteHost // $h) == $h)
    | "\(.id) \(.remoteSessionID)"' <<<"$mac")"
  selected="$(jq -r '[.. | objects | select(.active? == true and has("surfaces")) | .id] | first // empty' <<<"$mac")"
  # every session of the box workspace, ended ones too: the rows that belong to auto main
  mine="$(jq -r --arg ws "$ws" '.result.tree.workspaces[]? | select(.name == $ws) | .sessions[]?.id' <<<"$box")"
  close_mine() {
    while read -r lid rid; do
      [ -n "$lid" ] && grep -qx "$rid" <<<"$mine" || continue
      C session close --target "$lid" >/dev/null 2>&1 && echo "follow: closed row $lid of box session $rid"
    done <<<"$shown"
  }
  if [ -z "$main" ] || ! grep -q "^$main " <<<"$live"; then
    close_mine; echo "follow: auto main ($main) does not run in the box: stopped"; exit 0
  fi
  if grep -q " $main\$" <<<"$shown"; then
    main_seen=1 main_gone=0
  elif [ "$main_seen" = 1 ]; then
    # two reads in a row, 5 seconds apart, while agterm answers: the owner closed the row, agterm did not quit
    main_gone=$((main_gone + 1))
    if [ "$main_gone" -ge 2 ]; then
      (umask 077; jq '.closed = true' "$f" > "$f.tmp") && mv "$f.tmp" "$f"
      close_mine; echo "follow: auto main was closed on this Mac: stopped"; exit 0
    fi
    sleep 5; continue
  fi
  # zmx attach selects the new row, and the sidebar unfolds to show it: a folded workspace gets no attach and no
  # close, and a folded row gets no new companion, until the owner unfolds it
  if [ "$(jq -r --arg n "$ws" '[.result.tree.workspaces[]? | select(.name == $n) | .collapsed // false] | first // false' <<<"$mac")" = true ]; then
    sleep 5; continue
  fi
  folded="$(jq -r --arg h "$alias" '.. | objects | select(.remoteSessionID? != null and (.remoteHost // $h) == $h
    and (.collapsed // false)) | .remoteSessionID' <<<"$mac")"
  changed=0
  while read -r rid parent; do
    [ -n "$rid" ] || continue
    grep -q " $rid\$" <<<"$shown" && continue
    [ "$parent" != - ] && grep -qx "$parent" <<<"$folded" && continue
    lid="$(C zmx attach "$alias" "$rid" --json 2>/dev/null | jq -r '.result.id // empty')"
    if [ -z "$lid" ]; then echo "follow: cannot attach $rid from $alias" >&2; continue; fi
    changed=1
    if [ "$parent" = - ]; then
      wid="$(C tree --json | jq -r --arg n "$ws" '[.result.tree.workspaces[]? | select(.name == $n) | .id] | first // empty')"
      [ -z "$wid" ] || C session move "$wid" --target "$lid" >/dev/null 2>&1 || true
    fi
    echo "follow: box session $rid is shown as $lid"
  done <<<"$live"
  while read -r lid rid; do
    [ -n "$lid" ] || continue
    grep -qx "$rid" <<<"$alive" && continue
    C session close --target "$lid" >/dev/null 2>&1 && { changed=1; echo "follow: box session $rid ended: closed row $lid"; }
  done <<<"$shown"
  [ "$changed" = 0 ] || [ -z "$selected" ] || C session select --target "$selected" >/dev/null 2>&1 || true
  sleep 5
done
