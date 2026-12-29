#!/usr/bin/env bash
# follow.sh [--stop] <workspace folder> — on the Mac, while agterm runs: show the terminal sessions of this workspace's box here.
#   Every few seconds it reads the box tree over ssh. Each live non-page session of the box workspace (named by
#   settings.json `agterm_workspace`) that no Mac row in the target window shows is attached: a top-level one in
#   that workspace on this Mac, a companion under the row of its parent. A Mac row whose box session ended or is
#   gone from the box is closed; the box session itself is never touched. The selected session of the target window
#   stays selected. A folded workspace or row does not stop an attach: the sidebar unfolds to show the new row.
#   remote.sh and reattach.sh start it; a lock keeps one follower per workspace (`--stop` stops an existing one
#   cleanly). It stops when agterm stops answering.
#   The Mac row of `auto main` (remote-session.json `box_session_id`) owns the follower. When the owner closes that
#   row across every open window while agterm runs, the follower closes every other row of the box workspace here,
#   writes `closed: true` to remote-session.json and stops; it never starts again until remote.sh writes the file
#   anew. Focusing another window never closes it. An agterm quit writes no flag, so the next start of agterm shows
#   terminal rows again. When auto main ended in the box, the follower closes the rows and stops.
set -uo pipefail

if [ "${1:-}" = --stop ]; then
  W="${2:?usage: follow.sh --stop <workspace folder>}"
  lock="$W/.workspace/autopilot/follow.lock"
  [ -d "$lock" ] || exit 0
  pid="$(cat "$lock/pid" 2>/dev/null || true)"
  if [ -n "$pid" ] && [ "$pid" != "$$" ] && [[ "$pid" =~ ^[0-9]+$ ]] && kill -0 "$pid" 2>/dev/null; then
    cmd="$(ps -p "$pid" -o args= 2>/dev/null || true)"
    case "$cmd" in
      *follow.sh*)
        kill "$pid" 2>/dev/null || true
        for _ in $(seq 20); do
          kill -0 "$pid" 2>/dev/null || break
          sleep 0.1
        done
        if kill -0 "$pid" 2>/dev/null; then
          kill -KILL "$pid" 2>/dev/null || true
          sleep 0.1
        fi ;;
    esac
  fi
  if [ -z "$pid" ] || ! kill -0 "$pid" 2>/dev/null; then
    rm -rf "$lock"
  fi
  exit 0
fi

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
err_file="$(mktemp "${TMPDIR:-/tmp}/autopilot-follow.XXXXXX")"
cleanup() {
  rm -rf "$lock" "$err_file"
}
trap cleanup EXIT
trap 'kill $(jobs -p) 2>/dev/null || true; exit 0' INT TERM

ctl="${AGTERMCTL:-agtermctl}"
sock=()
s="${AGT_SOCKET:-${AGTERM_SOCKET:-}}"
[ -z "$s" ] || sock=(--socket "$s")
C() { "$ctl" "$@" ${sock[@]+"${sock[@]}"}; }
# one ssh connection for all reads; a Unix socket path holds at most 104 bytes on macOS, and ssh adds
# 17 bytes to it while it creates the socket, so the path stays short (never under the workspace folder)
ctl_path="$HOME/.ssh/ap-%C"
box_tree() {
  ssh -o BatchMode=yes -o ConnectTimeout=8 -o ControlMaster=auto -o ControlPersist=60 -o ControlPath="$ctl_path" \
    "$alias" '$HOME/.local/bin/agtermctl tree --json' 2>/dev/null
}

poll_sec="${AUTOPILOT_FOLLOW_POLL:-5}"
retry_sec="${AUTOPILOT_FOLLOW_RETRY:-10}"
max_ticks="${AUTOPILOT_FOLLOW_TICKS:-0}"
pause_for() {
  [ "$1" = 0 ] && return 0
  sleep "$1" &
  wait $! 2>/dev/null || true
}

has_shown() { awk -v r="$1" '$2 == r {f=1; exit} END {exit !f}' <<<"$2"; }
has_live() { awk -v r="$1" '$1 == r {f=1; exit} END {exit !f}' <<<"$2"; }
tree_shown() {
  jq -r --arg h "$alias" '.. | objects | select(.remoteSessionID? != null and (.remoteHost // $h) == $h)
    | "\(.id) \(.remoteSessionID)"' <<<"$1"
}
record_window() {
  local cur
  cur="$(jq -r '.window_id // empty' "$f" 2>/dev/null || true)"
  [ "$cur" = "$1" ] && return 0
  (umask 077; jq --arg w "$1" '.window_id = $w' "$f" > "$f.tmp") && mv "$f.tmp" "$f"
}

misses=0 main_seen=0 main_gone=0 ticks=0 target_win="" prev_main=""
while :; do
  # remote.sh may write the file anew for a new auto main while this follower runs
  main="$(jq -r '.box_session_id // empty' "$f" 2>/dev/null)"
  saved_win="$(jq -r '.window_id // empty' "$f" 2>/dev/null)"
  [ "$(jq -r '.closed // false' "$f" 2>/dev/null)" != true ] || { echo "$closed_msg"; exit 0; }
  if [ "$main" != "$prev_main" ]; then
    prev_main="$main"
    main_seen=0 main_gone=0
    [ -z "$saved_win" ] || target_win="$saved_win"
  elif [ -z "$target_win" ] && [ -n "$saved_win" ]; then
    target_win="$saved_win"
  fi

  wlist="$(C window list --json 2>/dev/null)"
  if [ -z "$wlist" ]; then
    misses=$((misses + 1))
    [ "$misses" -lt 6 ] || exit 0
    pause_for "$poll_sec"; continue
  fi
  misses=0

  open_wins="$(jq -r '.result.windows[]? | select(.open? == true) | .id' <<<"$wlist")"
  if [ -z "$open_wins" ]; then
    ticks=$((ticks + 1))
    [ "$max_ticks" -le 0 ] || [ "$ticks" -lt "$max_ticks" ] || exit 0
    pause_for "$poll_sec"; continue
  fi
  active_win="$(jq -r '[.result.windows[]? | select(.open? == true and .active? == true) | .id] | first // empty' <<<"$wlist")"

  # Resolve the target Mac window: prefer target_win first, then scan all open windows for auto main
  # so focusing another window never hides auto main or attaches into the wrong window.
  win="" mac="" found_main=0 ws_win="" ws_mac="" target_mac="" active_mac="" first_win="" first_mac=""
  if [ -n "$target_win" ] && grep -qxF "$target_win" <<<"$open_wins"; then
    target_mac="$(C tree --json --window "$target_win" 2>/dev/null)"
    if [ -n "$target_mac" ] && [ -n "$main" ] && has_shown "$main" "$(tree_shown "$target_mac")"; then
      win="$target_win" mac="$target_mac" found_main=1
    fi
  fi
  if [ "$found_main" = 0 ]; then
    while IFS= read -r w; do
      [ -n "$w" ] || continue
      if [ "$w" = "$target_win" ] && [ -n "$target_mac" ]; then
        wmac="$target_mac"
      else
        wmac="$(C tree --json --window "$w" 2>/dev/null)"
      fi
      [ -n "$wmac" ] || continue
      if [ -z "$first_win" ]; then first_win="$w" first_mac="$wmac"; fi
      if [ "$w" = "$active_win" ]; then active_mac="$wmac"; fi
      if [ -z "$ws_win" ] && jq -e --arg n "$ws" 'any(.result.tree.workspaces[]?; .name == $n)' <<<"$wmac" >/dev/null 2>&1; then
        ws_win="$w" ws_mac="$wmac"
      fi
      if [ -n "$main" ] && has_shown "$main" "$(tree_shown "$wmac")"; then
        win="$w" mac="$wmac" found_main=1
        target_win="$w"
        record_window "$w"
        break
      fi
    done <<<"$open_wins"
  fi
  if [ "$found_main" = 0 ]; then
    if [ -n "$target_win" ] && [ -n "$target_mac" ]; then
      win="$target_win" mac="$target_mac"
    elif [ -n "$ws_win" ]; then
      win="$ws_win" mac="$ws_mac"
    elif [ -n "$active_win" ] && [ -n "$active_mac" ]; then
      win="$active_win" mac="$active_mac"
    elif [ -n "$first_win" ]; then
      win="$first_win" mac="$first_mac"
    fi
  fi
  if [ -z "$win" ] || [ -z "$mac" ]; then
    misses=$((misses + 1))
    [ "$misses" -lt 6 ] || exit 0
    pause_for "$poll_sec"; continue
  fi

  box="$(box_tree)"
  if [ -z "$box" ]; then
    ticks=$((ticks + 1))
    [ "$max_ticks" -le 0 ] || [ "$ticks" -lt "$max_ticks" ] || exit 0
    pause_for "$retry_sec"; continue
  fi
  # live terminal sessions of the workspace, top-level ones first: `<id> <parent id or ->`
  live="$(jq -r --arg ws "$ws" '[.result.tree.workspaces[]? | select(.name == $ws) | .sessions[]?
    | select(.content != "page") | select((.ended // false) | not)] | sort_by(.parent != null) | .[] | "\(.id) \(.parent // "-")"' <<<"$box")"
  # every live box session, in any box workspace: a row of another workspace on the same box stays
  alive="$(jq -r '.result.tree.workspaces[]?.sessions[]? | select((.ended // false) | not) | .id' <<<"$box")"
  # Mac rows attached from this box in the target window: `<row id> <box session id>`
  shown="$(tree_shown "$mac")"
  selected="$(jq -r '[.. | objects | select(.active? == true and has("surfaces")) | .id] | first // empty' <<<"$mac")"
  # every session of the box workspace, ended ones too: the rows that belong to auto main
  mine="$(jq -r --arg ws "$ws" '.result.tree.workspaces[]? | select(.name == $ws) | .sessions[]?.id' <<<"$box")"
  close_mine() {
    local w wmac wshown lid rid
    while IFS= read -r w; do
      [ -n "$w" ] || continue
      wmac="$(C tree --json --window "$w" 2>/dev/null)"
      [ -n "$wmac" ] || continue
      wshown="$(tree_shown "$wmac")"
      while read -r lid rid; do
        [ -n "$lid" ] && grep -qxF "$rid" <<<"$mine" || continue
        C session close --target "$lid" --window "$w" >/dev/null 2>&1 && echo "follow: closed row $lid of box session $rid"
      done <<<"$wshown"
    done <<<"$open_wins"
  }
  if [ -z "$main" ] || ! has_live "$main" "$live"; then
    # A box-side control room switch creates a new `auto main` (or briefly shows `autopilot switch`):
    # re-target remote-session.json instead of closing Mac run rows.
    replacement_main="$(jq -r --arg ws "$ws" '[.result.tree.workspaces[]? | select(.name == $ws) | .sessions[]?
      | select(.name == "auto main" and .content != "page" and ((.ended // false) | not)) | .id] | first // empty' <<<"$box")"
    switching_main="$(jq -r --arg ws "$ws" '[.result.tree.workspaces[]? | select(.name == $ws) | .sessions[]?
      | select(.name == "autopilot switch" and .content != "page" and ((.ended // false) | not)) | .id] | first // empty' <<<"$box")"
    if [ -n "$replacement_main" ] && [ "$replacement_main" != "$main" ]; then
      (umask 077; jq --arg r "$replacement_main" '.box_session_id = $r' "$f" > "$f.tmp") && mv "$f.tmp" "$f"
      main="$replacement_main" prev_main="$replacement_main" main_seen=0 main_gone=0
      echo "follow: re-targeted auto main to $main"
    elif [ -n "$switching_main" ]; then
      ticks=$((ticks + 1))
      [ "$max_ticks" -le 0 ] || [ "$ticks" -lt "$max_ticks" ] || exit 0
      pause_for "$poll_sec"; continue
    else
      close_mine; echo "follow: auto main ($main) does not run in the box: stopped"; exit 0
    fi
  fi
  if [ "$found_main" = 1 ]; then
    main_seen=1 main_gone=0
  elif [ "$main_seen" = 1 ]; then
    # two reads in a row, 5 seconds apart, across every open window while agterm answers: the owner closed the row
    main_gone=$((main_gone + 1))
    if [ "$main_gone" -ge 2 ]; then
      (umask 077; jq '.closed = true' "$f" > "$f.tmp") && mv "$f.tmp" "$f"
      close_mine; echo "follow: auto main was closed on this Mac: stopped"; exit 0
    fi
    ticks=$((ticks + 1))
    [ "$max_ticks" -le 0 ] || [ "$ticks" -lt "$max_ticks" ] || exit 0
    pause_for "$poll_sec"; continue
  fi
  # terminal rows still restore under folded parents; pages need the owner's explicit request.
  wid="$(jq -r --arg n "$ws" '[.result.tree.workspaces[]? | select(.name == $n) | .id] | first // empty' <<<"$mac")"
  changed=0
  while read -r rid parent; do
    [ -n "$rid" ] || continue
    if [ "$parent" != - ]; then
      mac="$(C tree --json --window "$win" 2>/dev/null)"
      [ -n "$mac" ] || continue
      shown="$(tree_shown "$mac")"
    fi
    has_shown "$rid" "$shown" && continue
    [ "$parent" != - ] && ! has_shown "$parent" "$shown" && continue
    ws_args=()
    [ "$parent" = - ] && [ -n "$wid" ] && ws_args=(--workspace "$wid")
    attach_out="$(C zmx attach "$alias" "$rid" --window "$win" ${ws_args[@]+"${ws_args[@]}"} --json 2>"$err_file")"
    attach_rc=$?
    err="$(jq -r '.error // empty' <<<"$attach_out" 2>/dev/null || true)"
    if [ "$attach_rc" -ne 0 ] && [ "${#ws_args[@]}" -gt 0 ] \
      && { [ "$err" = 'zmx.attach --workspace is not supported on this platform' ] \
        || grep -qxF 'zmx.attach --workspace is not supported on this platform' "$err_file"; }; then
      attach_out="$(C zmx attach "$alias" "$rid" --window "$win" --json 2>"$err_file")"
      attach_rc=$?
      lid="$(jq -r '.result.id // empty' <<<"$attach_out" 2>/dev/null || true)"
      if [ "$attach_rc" = 0 ] && [ -n "$lid" ]; then
        C session move "$wid" --target "$lid" --window "$win" > /dev/null 2>"$err_file"
        attach_rc=$?
      fi
    fi
    lid="$(jq -r '.result.id // empty' <<<"$attach_out" 2>/dev/null || true)"
    if [ "$attach_rc" -ne 0 ] || [ -z "$lid" ] || [ "$lid" = null ]; then
      err="$(tr '\n' ' ' < "$err_file" | sed 's/ *$//')"
      [ -n "$err" ] || err="$(jq -r '.error // empty' <<<"$attach_out" 2>/dev/null || true)"
      echo "follow: cannot attach $rid from $alias in window $win${err:+: $err}" >&2
      continue
    fi
    changed=1
    shown="${shown:+$shown$'\n'}$lid $rid"
    if [ "$rid" = "$main" ]; then
      main_seen=1 main_gone=0
      target_win="$win"
      record_window "$win"
    fi
    echo "follow: box session $rid is shown as $lid"
  done <<<"$live"
  while read -r lid rid; do
    [ -n "$lid" ] || continue
    grep -qxF "$rid" <<<"$alive" && continue
    C session close --target "$lid" --window "$win" >/dev/null 2>&1 && { changed=1; echo "follow: box session $rid ended: closed row $lid"; }
  done <<<"$shown"
  [ "$changed" = 0 ] || [ -z "$selected" ] || C session select --target "$selected" --window "$win" >/dev/null 2>&1 || true
  ticks=$((ticks + 1))
  [ "$max_ticks" -le 0 ] || [ "$ticks" -lt "$max_ticks" ] || exit 0
  pause_for "$poll_sec"
done
