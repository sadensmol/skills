#!/bin/sh
# OpenCode wiring for this repository.
#
# OpenCode has no hook, so the router and this harness's runtime file arrive
# through the `instructions` list in the global config. This script owns exactly
# those two keys — `instructions` and `skills.paths` — the same ground the Claude
# Code plugin covers with its UserPromptSubmit hook — and its own entries in the
# server plugin list (plugin/task-decisions, plugin/quote-question,
# plugin/provider-follow, plugin/secret-output-guard, plugin/cleanup-notify, plugin/test-wrapper-guard,
# plugin/task-budget, plugin/guard-approval, plugin/autopilot-ask-guard, plugin/gh-scope-guard, as plugin directories). The list keeps the spelling the file already uses (`plugin` or
# `plugins`), else `plugins`. Everything else in the config (models, agents,
# permissions, mcp) is yours and is left untouched unless --workspace-mcp
# explicitly registers a workspace-selected server; it only migrates the known
# legacy task planner id and warns about missing task agents.
#
# It also registers this repository's status plugin (tui/codex-resets: the Codex
# limit reset countdown beside the prompt) in the plugin list of cli.json (the
# OpenCode 2 terminal config), keeping every other plugin there.
#
# OpenCode 2 is required. After writing, the installer asks OpenCode to read the
# config; when OpenCode rejects the file, the backups are restored and it exits 1.
#
#   usage: harness/opencode/install.sh [--dry-run] [--workspace-mcp <name>]...
#
# Nothing here is specific to a machine or a workspace: the repository root comes
# from this script's own location and the namespace from the marketplace
# manifest, so a stranger's clone wires itself up the same way.
set -eu

DRY_RUN=0

command -v jq >/dev/null 2>&1 || { echo "jq is required" >&2; exit 1; }

# OpenCode 2 only. Without a binary the version and the config check are skipped.
if command -v opencode >/dev/null 2>&1; then
  OC_VERSION="$(opencode --version 2>/dev/null | head -1)"
  OC_MAJOR="$(printf '%s' "$OC_VERSION" | sed -n 's/[^0-9]*\([0-9][0-9]*\)\..*/\1/p')"
  if [ -z "$OC_MAJOR" ]; then
    echo "cannot read the OpenCode version from: $OC_VERSION" >&2
    exit 1
  fi
  if [ "$OC_MAJOR" -lt 2 ]; then
    echo "this repository needs OpenCode 2; the last OpenCode 1 state is the tag opencode-v1" >&2
    exit 1
  fi
  HAVE_OPENCODE=1
else
  echo "note: opencode is not installed — the version check and the config check are skipped" >&2
  HAVE_OPENCODE=0
fi

WORKSPACE_MCPS='[]'
while [ "$#" -gt 0 ]; do
  case "$1" in
    --dry-run) DRY_RUN=1; shift ;;
    --workspace-mcp)
      [ "$#" -ge 2 ] || { echo "--workspace-mcp needs a server name" >&2; exit 1; }
      printf '%s' "$2" | LC_ALL=C grep -Eq '^[a-z0-9][a-z0-9_-]*$' \
        || { echo "invalid MCP server name: $2" >&2; exit 1; }
      WORKSPACE_MCPS="$(printf '%s' "$WORKSPACE_MCPS" | jq --arg name "$2" '. + [$name] | unique')"
      shift 2 ;;
    *) echo "unknown argument: $1" >&2; exit 1 ;;
  esac
done

# Resolve through the symlink, not along it: this file may be reached from an
# install location that is itself a link back into the clone.
REPO="$(cd "$(dirname "$0")/../.." && pwd -P)"
NS="$(jq -r .name "$REPO/.claude-plugin/marketplace.json")"
[ -n "$NS" ] && [ "$NS" != "null" ] || { echo "no namespace in .claude-plugin/marketplace.json" >&2; exit 1; }

SKILLS="$HOME/.agents/skills"
ROUTER="$SKILLS/$NS/router/SKILL.md"
RUNTIME="$REPO/harness/opencode/opencode.md"

[ -f "$RUNTIME" ] || { echo "missing $RUNTIME" >&2; exit 1; }
[ -f "$ROUTER" ] || echo "note: $ROUTER does not exist yet — link the skills first (see README)" >&2

# Use whichever config OpenCode already reads. Writing the other spelling would
# leave two configs behind, and only one of them would win.
CONFIG_DIR="$HOME/.config/opencode"
for candidate in "$CONFIG_DIR/opencode.jsonc" "$CONFIG_DIR/opencode.json"; do
  if [ -f "$candidate" ]; then
    CONFIG="$candidate"
    break
  fi
done
CONFIG="${CONFIG:-$CONFIG_DIR/opencode.json}"
CLI="$CONFIG_DIR/cli.json"
PLUGIN="$REPO/harness/opencode/tui/codex-resets"
# OpenCode 2 loads a plugin from a directory that holds server.js or index.js.
DECISIONS_PLUGIN="$REPO/harness/opencode/plugin/task-decisions"
[ -f "$DECISIONS_PLUGIN/index.js" ] || DECISIONS_PLUGIN=""
QUOTE_PLUGIN="$REPO/harness/opencode/plugin/quote-question"
[ -f "$QUOTE_PLUGIN/index.js" ] || QUOTE_PLUGIN=""
PROVIDER_PLUGIN="$REPO/harness/opencode/plugin/provider-follow"
[ -f "$PROVIDER_PLUGIN/index.js" ] || PROVIDER_PLUGIN=""
GUARD_PLUGIN="$REPO/harness/opencode/plugin/secret-output-guard"
[ -f "$GUARD_PLUGIN/index.js" ] || GUARD_PLUGIN=""
CLEANUP_PLUGIN="$REPO/harness/opencode/plugin/cleanup-notify"
[ -f "$CLEANUP_PLUGIN/index.js" ] || CLEANUP_PLUGIN=""
WRAPPER_PLUGIN="$REPO/harness/opencode/plugin/test-wrapper-guard"
[ -f "$WRAPPER_PLUGIN/index.js" ] || WRAPPER_PLUGIN=""
BUDGET_PLUGIN="$REPO/harness/opencode/plugin/task-budget"
[ -f "$BUDGET_PLUGIN/index.js" ] || BUDGET_PLUGIN=""
APPROVAL_PLUGIN="$REPO/harness/opencode/plugin/guard-approval"
[ -f "$APPROVAL_PLUGIN/index.js" ] || APPROVAL_PLUGIN=""
ASK_PLUGIN="$REPO/harness/opencode/plugin/autopilot-ask-guard"
[ -f "$ASK_PLUGIN/index.js" ] || ASK_PLUGIN=""
GH_PLUGIN="$REPO/harness/opencode/plugin/gh-scope-guard"
[ -f "$GH_PLUGIN/index.js" ] || GH_PLUGIN=""

CONFIG_NEW=0
if [ -f "$CONFIG" ]; then
  jq empty "$CONFIG" >/dev/null 2>&1 || {
    echo "$CONFIG is not parseable as JSON (comments in a .jsonc file?) — merge by hand" >&2
    exit 1
  }
else
  CONFIG_NEW=1
  mkdir -p "$CONFIG_DIR"
  echo '{}' > "$CONFIG"
fi

# Drop any stale entry pointing into this repository's harness/ (an earlier
# location for the runtime file), keep every other instruction — the other
# namespaces' routers live there too — then append ours in order.
MERGED="$(jq \
  --arg schema "https://opencode.ai/config.json" \
  --arg skills "$SKILLS" \
  --arg harness "$REPO/harness/" \
  --arg router "$ROUTER" \
  --arg runtime "$RUNTIME" \
  --arg repo "$REPO" \
  --arg decisions "$DECISIONS_PLUGIN" \
  --arg quote "$QUOTE_PLUGIN" \
  --arg provider "$PROVIDER_PLUGIN" \
  --arg guard "$GUARD_PLUGIN" \
  --arg cleanup "$CLEANUP_PLUGIN" \
  --arg wrapper "$WRAPPER_PLUGIN" \
  --arg budget "$BUDGET_PLUGIN" \
  --arg approval "$APPROVAL_PLUGIN" \
  --arg ask "$ASK_PLUGIN" \
  --arg gh "$GH_PLUGIN" \
  --argjson servers "$WORKSPACE_MCPS" \
  '(.["$schema"] //= $schema)
    | if .agent.planner.mode == "subagent"
         and .agent.planner.prompt == null
         and .agent.planner.description == "Explores the code and writes or revises a plan file (task PLAN.md or any plan the user asks for). Edits no other file."
      then .agent["task-planner"] //= .agent.planner | del(.agent.planner)
      else . end
    | .skills.paths = ((.skills.paths // []) + [$skills] | unique)
   | .instructions = (
       ((.instructions // [])
         | map(select(startswith($harness) | not))
         | map(select(. != $router)))
        + [$router, $runtime])
   | (if has("plugins") then "plugins" elif has("plugin") then "plugin" else "plugins" end) as $key
   | ((if $decisions == "" then [] else ["file://" + $decisions] end)
      + (if $quote == "" then [] else ["file://" + $quote] end)
      + (if $provider == "" then [] else ["file://" + $provider] end)
      + (if $guard == "" then [] else ["file://" + $guard] end)
      + (if $cleanup == "" then [] else ["file://" + $cleanup] end)
      + (if $wrapper == "" then [] else ["file://" + $wrapper] end)
      + (if $budget == "" then [] else ["file://" + $budget] end)
      + (if $approval == "" then [] else ["file://" + $approval] end)
      + (if $ask == "" then [] else ["file://" + $ask] end)
      + (if $gh == "" then [] else ["file://" + $gh] end)) as $ours
   | def foreign: map(select((type == "string" and startswith("file://" + $harness)) | not));
     if ($ours | length) == 0 then .
     else .[$key] = (((.[$key] // []) | foreign) + $ours)
          | if $key == "plugins" and has("plugin") then .plugin |= foreign
            elif $key == "plugin" and has("plugins") then .plugins |= foreign
            else . end
     end
   | reduce $servers[] as $name (.; .mcp[$name] = {
       type: "local", command: ["python3", ($repo + "/harness/opencode/workspace-mcp.py"), $name], enabled: true
     })' \
  "$CONFIG" 2>/dev/null)" || { echo "could not merge $CONFIG (unexpected shape of a key this script edits) — merge by hand" >&2; exit 1; }

# The status plugin: drop entries pointing into this repository's harness/ (an
# earlier location), keep every other plugin, then append ours. A clone without
# the plugin directory skips this part.
CLI_MERGED=""
if [ -f "$PLUGIN/tui.js" ]; then
  if [ -f "$CLI" ]; then
    jq empty "$CLI" >/dev/null 2>&1 || { echo "$CLI is not parseable as JSON — merge by hand" >&2; exit 1; }
    CLI_IN="$(cat "$CLI")"
  else
    CLI_IN='{}'
  fi
  CLI_MERGED="$(printf '%s' "$CLI_IN" | jq \
    --arg schema "https://opencode.ai/v2/cli.json" \
    --arg harness "file://$REPO/harness/" \
    --arg plugin "file://$PLUGIN" \
    '(.["$schema"] //= $schema)
     | (if has("plugins") then "plugins" elif has("plugin") then "plugin" else "plugins" end) as $key
     | .[$key] = (((.[$key] // []) | map(select((type == "string" and startswith($harness)) | not)))
                  + [$plugin])' 2>/dev/null)" || { echo "could not merge $CLI (unexpected shape of its plugin list) — merge by hand" >&2; exit 1; }
fi

# Never print a value of a key this script does not own: the config holds tokens (mcp
# environment, provider options). Reports show only entries this script owns (its own
# paths and plugin directories) and COUNT the rest. $OWN says what "ours" means.
OWN='def own: type == "string" and (startswith($repo + "/harness/") or startswith("file://" + $repo + "/harness/") or . == $router or . == $skills);
     def mine(l): [(l // [])[] | select(own)];
     def other(l): [(l // [])[] | select(own | not)] | length;'
report() { # report <label> <old-json-file> <new-json-file> <jq path expr>
  jq -n -r --arg repo "$REPO" --arg router "$ROUTER" --arg skills "$SKILLS" --arg key "$1" \
    --slurpfile old "$2" --slurpfile new "$3" \
    "$OWN"' ($old[0] | '"$4"') as $o | ($new[0] | '"$4"') as $n
     | "  \($key): ours before \(mine($o) | tojson), after \(mine($n) | tojson); other entries kept: \(other($n))"' 2>/dev/null \
    || echo "  $1: not readable" >&2
}

if [ "$DRY_RUN" -eq 1 ]; then
  OLD_F="$(mktemp)"; NEW_F="$(mktemp)"; trap 'rm -f "$OLD_F" "$NEW_F"' EXIT
  cp "$CONFIG" "$OLD_F"; printf '%s\n' "$MERGED" > "$NEW_F"
  echo "would change $CONFIG (only the keys this script owns are shown):"
  report "instructions" "$OLD_F" "$NEW_F" '.instructions'
  report "skills.paths" "$OLD_F" "$NEW_F" '.skills.paths'
  report "plugin" "$OLD_F" "$NEW_F" '.plugin'
  report "plugins" "$OLD_F" "$NEW_F" '.plugins'
  for name in $(printf '%s' "$WORKSPACE_MCPS" | jq -r '.[]'); do
    echo "  mcp.$name: set to the repository helper (workspace-mcp.py $name)"
  done
  if [ "$(jq -r 'has("agent") and (.agent | has("planner"))' "$OLD_F" 2>/dev/null)" = "true" ] \
     && [ "$(jq -r '.agent | has("planner")' "$NEW_F" 2>/dev/null)" = "false" ]; then
    echo "  agent.planner: migrated to agent.task-planner"
  fi
  if [ -n "$CLI_MERGED" ]; then
    CLI_OLD="$(mktemp)"; CLI_NEW="$(mktemp)"; trap 'rm -f "$OLD_F" "$NEW_F" "$CLI_OLD" "$CLI_NEW"' EXIT
    if [ -f "$CLI" ]; then cp "$CLI" "$CLI_OLD"; else echo '{}' > "$CLI_OLD"; fi
    printf '%s\n' "$CLI_MERGED" > "$CLI_NEW"
    echo "would change $CLI (only its plugin list is shown):"
    report "plugin" "$CLI_OLD" "$CLI_NEW" '.plugin'
    report "plugins" "$CLI_OLD" "$CLI_NEW" '.plugins'
  fi
  exit 0
fi

# Write both files, keeping a backup of each. CLI_HAD says whether cli.json existed,
# so a restore either puts the backup back or removes the new file.
CLI_HAD=0
cp -p "$CONFIG" "$CONFIG.bak"
printf '%s\n' "$MERGED" > "$CONFIG.tmp"
mv "$CONFIG.tmp" "$CONFIG"

if [ -n "$CLI_MERGED" ]; then
  if [ -f "$CLI" ]; then CLI_HAD=1; cp -p "$CLI" "$CLI.bak"; fi
  printf '%s\n' "$CLI_MERGED" > "$CLI.tmp"
  mv "$CLI.tmp" "$CLI"
fi

# Ask OpenCode to read the config directory. A document it rejects is missing from
# the list, so restore the backups and fail.
if [ "$HAVE_OPENCODE" -eq 1 ]; then
  if ! OPENCODE_CONFIG_DIR="$CONFIG_DIR" opencode debug config --standalone 2>/dev/null \
       | jq -e --arg f "/$(basename "$CONFIG")" '[.[]? | select(.type == "document") | .path | endswith($f)] | any' >/dev/null 2>&1; then
    if [ "$CONFIG_NEW" -eq 1 ]; then rm -f "$CONFIG" "$CONFIG.bak"; else cp -p "$CONFIG.bak" "$CONFIG"; fi
    if [ -n "$CLI_MERGED" ]; then
      if [ "$CLI_HAD" -eq 1 ]; then cp -p "$CLI.bak" "$CLI"; else rm -f "$CLI"; fi
    fi
    echo "OpenCode rejected the new config; restored $CONFIG${CLI_MERGED:+ and $CLI}" >&2
    exit 1
  fi
fi
[ -n "$CLI_MERGED" ] && echo "registered the status plugin in $CLI: file://$PLUGIN"

# The task skill starts its sessions on these agents (opencode.md); their models
# are yours to choose, so a missing one is reported, never written.
for agent in planning main task-planner; do
  jq -e --arg a "$agent" '.agents[$a] // .agent[$a]' "$CONFIG" >/dev/null 2>&1 \
    || echo "note: no \"$agent\" agent in $CONFIG — the task skill needs it (harness/opencode/opencode.md)" >&2
done

echo "wired $NS into $CONFIG (backup: $CONFIG.bak)"
# Show only what this script owns; the rest of the config may hold secrets.
jq -r --arg repo "$REPO" --arg router "$ROUTER" --arg skills "$SKILLS" \
  "$OWN"' "  skills.paths (ours): \(mine(.skills.paths) | join(", "))",
   "  instructions (ours):", (mine(.instructions)[] | "    \(.)")' "$CONFIG" 2>/dev/null || true
