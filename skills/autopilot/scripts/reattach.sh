#!/usr/bin/env bash
# reattach.sh — on the Mac, after agterm starts (`on app.launched`, hooks.conf): agterm never saves a session
# attached from a box, so start the follower (follow.sh) of every workspace that has a box. The follower attaches
# live terminal sessions of that box workspace again, companions under their parents, and keeps following new ones.
#   Each workspace of ~/.agents/sadensmol-workspaces.json with .workspace/autopilot/remote-session.json (remote.sh
#   writes it). The follower waits for the network itself.
set -uo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
index="$HOME/.agents/sadensmol-workspaces.json"
[ -f "$index" ] || exit 0

while IFS= read -r base; do
  sf="$base/.workspace/autopilot/remote-session.json"
  [ -f "$sf" ] || continue
  [ "$(jq -r '.closed // false' "$sf" 2>/dev/null)" != true ] || continue
  bash "$here/follow.sh" --stop "$base"
  nohup bash "$here/follow.sh" "$base" >> "$base/.workspace/autopilot/follow.log" 2>&1 < /dev/null &
  echo "reattach: the follower of $base runs (pid $!)"
done < <(jq -r '.[]' "$index")
