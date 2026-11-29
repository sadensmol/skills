#!/usr/bin/env bash
# Detect the caller's harness from its own pane, never from the selected GUI session.
set -euo pipefail
ctl="${AGTERMCTL:-agtermctl}"
socket=()
[ -z "${AGTERM_SOCKET:-}" ] || socket=(--socket "$AGTERM_SOCKET")
program="$("$ctl" tree --json "${socket[@]}" | jq -r --arg id "${AGTERM_SESSION_ID:?}" \
  --arg pane "${AGTERM_PANE:-left}" --arg pid "${AGTERM_PANE_ID:-}" '
  [.. | objects | select(.id? == $id and (.ended // false | not))] | first // error("calling session is missing")
  | (([.surfaces[]? | select(.paneID == $pid) | .kind] | first) // $pane) as $kind
  | (if $kind == "right" then .splitForeground else .foreground end) // []
  | if (.[0] // "" | split("/") | last) == "node" or (.[0] // "" | split("/") | last) == "bun"
    then .[1] // "" else .[0] // "" end
  | if endswith("/@anthropic-ai/claude-code/cli.js") then "claude" else split("/") | last // "" end')"
if [ -z "$program" ]; then program="${AUTOPILOT_HARNESS:-}"; fi
case "$program" in
  claude|opencode) printf '%s\n' "$program" ;;
  *) echo "autopilot: cannot detect Claude Code or OpenCode in the calling session" >&2; exit 1 ;;
esac
