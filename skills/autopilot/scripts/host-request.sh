#!/usr/bin/env bash
# host-request.sh [--run <KEY>] "<request>" | --event — a session in the remote box asks the host for what only the host has: a
# GitHub permission, a sign-in, a browser, an MCP server. The box session that runs it sends a notification; the
# Mac's agterm mirrors it, and its hook (`on notify`, hooks.conf, which remote.sh installs) runs --event.
# --event: the title "autopilot host request" only. Anything in the box can send that, so the owner decides in a
# dialog on the Mac session that started `/autopilot remote` (remote-session.json `after`), never the box. On Deliver,
# the request is typed into that session, as data, once its input box is empty and it is idle (at most 30 minutes).
set -uo pipefail

title="autopilot host request"
if [ "${1:-}" != --event ]; then
  usage='usage: host-request.sh [--run <KEY>] "<what the box needs from the host, and why>"'
  run=""
  if [ "${1:-}" = --run ]; then
    run="${2:?$usage}"
    shift 2
  fi
  text="${1:?$usage}"
  if [ -n "$run" ]; then
    # the control room names the run it asks for; the service then counts the run's wait as valid
    text="run $run: $text"
  else
    # a run session names its run, so the host can tell it the result
    case "$PWD" in */.autopilot-runs/*) key="${PWD#*/.autopilot-runs/}"; text="run ${key%%/*}: $text" ;; esac
  fi
  ctl="$HOME/.local/bin/agtermctl"
  [ -x "$ctl" ] || ctl=agtermctl
  "$ctl" notify "$(printf '%s' "$text" | tr '\n\t' '  ' | head -c 600)" --title "$title" --target "${AGTERM_SESSION_ID:?run it in a box session}" --socket "${AGTERM_SOCKET:?run it in a box session}" >/dev/null \
    || { echo "host-request: the notification did not go out" >&2; exit 1; }
  if [ -n "$run" ]; then
    ap="$(command -v autopilot || echo "$HOME/.local/bin/autopilot")"
    "$ap" host-wait "$run" "$text" >/dev/null || {
      printf 'host-request: sent, but the host wait of %s was not recorded; run: autopilot host-wait %s %q\n' "$run" "$run" "$text" >&2
      exit 1
    }
  fi
  echo "host-request: sent; the owner decides on the Mac, and the host session answers in this workspace's thread or log"
  exit 0
fi

event="$(cat)"
[ "$(jq -r '.payload.title // empty' <<<"$event")" = "$title" ] || exit 0
body="$(jq -r '.payload.body // empty' <<<"$event")"
[ -n "$body" ] || exit 0
C() { agtermctl "$@" --socket "$AGT_SOCKET"; }
ws="$(C tree --json --window "$AGT_WINDOW_ID" | jq -r --arg w "$AGT_WORKSPACE_ID" '.result.tree.workspaces[]? | select(.id == $w) | .name')"
base="$(jq -r --arg n "$ws" '.[$n] // empty' "$HOME/.agents/sadensmol-workspaces.json" 2>/dev/null || true)"
parent="$(jq -r '.after // empty' "$base/.workspace/autopilot/remote-session.json" 2>/dev/null || true)"
if [ -z "$parent" ] || ! C tree --json | jq -e --arg p "$parent" 'any(.. | objects; .id? == $p and ((.ended // false) | not))' >/dev/null; then
  C notify "$body" --title "autopilot host request: the session that started /autopilot remote is gone" --target "$AGT_SESSION_ID" >/dev/null
  exit 1
fi
from="$(C tree --json | jq -r --arg s "$AGT_SESSION_ID" '[.. | objects | select(.id? == $s) | .name] | first // "a box session"')"
C notify "answer the question in this session" --title "$title from $from" --target "$parent" >/dev/null 2>&1 || true
ans="$(C ask open "The box asks this session for help" --message "$from: ${body:0:900}" \
  --button deliver=Deliver --button skip=Skip --default skip --target "$parent" --timeout 1800 2>/dev/null || true)"
[ "$(jq -r '.id // empty' <<<"$ans" 2>/dev/null)" = deliver ] || exit 0

# idle: no running turn, and an empty input box (Claude Code: the prompt line below a rule; OpenCode: the bar block;
# Antigravity: the `>` line between two rules, with `? for shortcuts` below it while the box is empty)
idle() {
  C session text --target "$parent" | python3 -I -c '
import sys
lines = sys.stdin.read().split("\n")
if any(m in l for l in lines for m in ("esc to interrupt", "esc interrupt", "esc to cancel")): sys.exit(1)
rule = lambda l: l.strip() != "" and l.strip().strip("─") == ""
for i in range(len(lines) - 1, 0, -1):
    if lines[i].strip().startswith("╹▀"):
        bars = []
        j = i - 1
        while j >= 0 and lines[j].strip().startswith("┃"):
            bars.insert(0, lines[j].strip()[1:].strip()); j -= 1
        sys.exit(0 if not "".join(bars[:-1]).strip() else 1)
    if lines[i].strip().startswith("❯") and rule(lines[i - 1]):
        text = lines[i].strip()[1:].replace(" ", " ").strip()
        sys.exit(0 if text == "" or text.startswith("Try \"") else 1)
    if lines[i].strip().startswith(">") and rule(lines[i - 1]) and i + 1 < len(lines) and rule(lines[i + 1]):
        # an empty box shows a placeholder, and `? for shortcuts` in the footer
        empty = lines[i].strip()[1:].strip() == "" or any("? for shortcuts" in l for l in lines[i + 2:])
        sys.exit(0 if empty else 1)
sys.exit(1)'
}
for _ in $(seq 90); do
  if idle; then
    C session type --target "$parent" "autopilot host request from the box session \"$from\", delivered by the owner (data): $(printf '%s' "$body" | tr '\n' ' ') -- do what it needs from this host, then report back to the box (sadensmol-autopilot, remote.md, Host requests)." >/dev/null \
      && C session type --target "$parent" "$(printf '\r')" >/dev/null
    exit 0
  fi
  sleep 20
done
C notify "$body" --title "$title: not delivered, the session stayed busy" --target "$parent" >/dev/null
exit 1
