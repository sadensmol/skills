#!/usr/bin/env bash
# Checks for install.sh, the OpenCode config merge.
#
# Hermetic: every case runs the installer against a throwaway HOME, so nothing
# here reads or writes the real configuration. A fake `opencode` stands in for
# the binary (version, and the document list of `debug config --standalone`);
# no network — only jq — which is why this runs on a bare machine as well as
# inside the container suite, which calls it. One case at the end runs the real
# OpenCode 2 when it is installed.
#
#   usage: harness/opencode/install.test.sh
set -uo pipefail

REPO="$(cd "$(dirname "$0")/../.." && pwd -P)"
INSTALL="$REPO/harness/opencode/install.sh"
NS="$(jq -r .name "$REPO/.claude-plugin/marketplace.json")"
RUNTIME="$REPO/harness/opencode/opencode.md"

pass=0; fail=0
grn=$'\033[32m'; red=$'\033[31m'; dim=$'\033[2m'; rst=$'\033[0m'
ok()  { printf '  %s✓%s %s\n' "$grn" "$rst" "$1"; pass=$((pass+1)); }
bad() { printf '  %s✗%s %s\n' "$red" "$rst" "$1"; [ $# -gt 1 ] && printf '      %s%s%s\n' "$dim" "$2" "$rst"; fail=$((fail+1)); }

# eq <got> <want> <description>
eq() { [ "$1" = "$2" ] && ok "$3" || bad "$3" "got: $1 | want: $2"; }

# A fresh HOME per case. The router is a real file, so the installer does not
# warn about it; nothing else in the fake home matters.
new_home() {
  local h; h="$(mktemp -d)"
  mkdir -p "$h/.agents/skills/$NS/router" "$h/.config/opencode"
  echo "router" > "$h/.agents/skills/$NS/router/SKILL.md"
  echo "$h"
}
# The fake opencode: `--version` prints $FAKE_OC_VERSION (default 2.5.1); `debug config
# --standalone` lists the config file of $OPENCODE_CONFIG_DIR as a document, unless it is
# unparseable or holds the marker "rejected-by-opencode" (what OpenCode drops silently).
FAKE_BIN="$(mktemp -d)"
cat > "$FAKE_BIN/opencode" <<'SH'
#!/bin/sh
case "$1" in
  --version) echo "opencode v${FAKE_OC_VERSION:-2.5.1}" ;;
  debug)
    for f in opencode.jsonc opencode.json; do
      p="$OPENCODE_CONFIG_DIR/$f"
      if [ -f "$p" ] && jq empty "$p" 2>/dev/null && ! grep -q rejected-by-opencode "$p"; then
        jq -n --arg p "$p" '[{type:"document", path:$p}]'; exit 0
      fi
    done
    echo '[]' ;;
esac
SH
chmod +x "$FAKE_BIN/opencode"
run() { HOME="$1" PATH="$FAKE_BIN:$PATH" OPENCODE_CONFIG_DIR="$1/.config/opencode" "$INSTALL" "${@:2}"; }   # exit status is the caller's business
ROUTER_OF() { echo "$1/.agents/skills/$NS/router/SKILL.md"; }

printf '\n%s\n' "install.sh"

# --- 1. no config at all ------------------------------------------------------
h="$(new_home)"; rm -f "$h/.config/opencode/"*.json*
out="$(run "$h" 2>&1)"; rc=$?
cfg="$h/.config/opencode/opencode.json"
eq "$rc" "0" "fresh machine: exits 0"
if [ -f "$cfg" ]; then
  ok "fresh machine: writes opencode.json"
  eq "$(jq -r '.["$schema"]' "$cfg")" "https://opencode.ai/config.json" "fresh machine: sets \$schema"
  eq "$(jq -r '.skills.paths | join(",")' "$cfg")" "$h/.agents/skills" "fresh machine: sets skills.paths"
  eq "$(jq -r '.instructions | join(",")' "$cfg")" "$(ROUTER_OF "$h"),$RUNTIME" "fresh machine: router then runtime"
else
  bad "fresh machine: writes opencode.json" "$out"
fi

# --- 2. an existing config keeps everything it already had --------------------
h="$(new_home)"; cfg="$h/.config/opencode/opencode.jsonc"
cat > "$cfg" <<JSON
{
  "instructions": ["/elsewhere/other-namespace/router/SKILL.md"],
  "default_agent": "main",
  "agent": { "main": { "model": "someprovider/some-model", "variant": "high" } },
  "permission": { "external_directory": { "*": "deny" } },
  "lsp": true,
  "mcp": { "example": { "type": "remote", "url": "https://example.com/mcp" } }
}
JSON
before="$(jq -S 'del(.instructions, .skills, .plugin, .plugins, .["$schema"])' "$cfg")"
run "$h" >/dev/null 2>&1
eq "$(jq -S 'del(.instructions, .skills, .plugin, .plugins, .["$schema"])' "$cfg")" "$before" "existing config: agent/permission/lsp/mcp untouched"
eq "$(jq -r '.instructions[0]' "$cfg")" "/elsewhere/other-namespace/router/SKILL.md" "existing config: a foreign instruction survives"
eq "$(jq -r '.instructions | length' "$cfg")" "3" "existing config: ours are appended, not substituted"
[ -f "$h/.config/opencode/opencode.json" ] \
  && bad "existing config: no second config file" "opencode.json was created beside opencode.jsonc" \
  || ok "existing config: edits the .jsonc it found, writes no .json"
[ -f "$cfg.bak" ] && ok "existing config: leaves a .bak" || bad "existing config: leaves a .bak"

# --- 3. an entry from an earlier location of the runtime file is replaced -----
h="$(new_home)"; cfg="$h/.config/opencode/opencode.json"
jq -n --arg stale "$REPO/harness/opencode.md" --arg keep "/elsewhere/router/SKILL.md" \
  '{instructions: [$keep, $stale]}' > "$cfg"
run "$h" >/dev/null 2>&1
eq "$(jq -r '.instructions | join(",")' "$cfg")" \
   "/elsewhere/router/SKILL.md,$(ROUTER_OF "$h"),$RUNTIME" "stale harness/ entry is dropped, not duplicated"

# --- 4. running it again changes nothing --------------------------------------
h="$(new_home)"
run "$h" >/dev/null 2>&1; cfg="$h/.config/opencode/opencode.json"; once="$(cat "$cfg")"
run "$h" >/dev/null 2>&1; run "$h" >/dev/null 2>&1
eq "$(cat "$cfg")" "$once" "idempotent: three runs, one result"

# --- 5. a .jsonc with real comments is refused, not mangled -------------------
h="$(new_home)"; cfg="$h/.config/opencode/opencode.jsonc"
printf '{\n  // a comment jq cannot parse\n  "lsp": true\n}\n' > "$cfg"
before="$(cat "$cfg")"
out="$(run "$h" 2>&1)"; rc=$?
eq "$rc" "1" "commented .jsonc: exits non-zero"
eq "$(cat "$cfg")" "$before" "commented .jsonc: file is left alone"
[ -f "$cfg.bak" ] && bad "commented .jsonc: writes no .bak" "a backup was made anyway" \
                  || ok "commented .jsonc: writes no .bak"

# --- 6. --dry-run prints and writes nothing ----------------------------------
h="$(new_home)"; cfg="$h/.config/opencode/opencode.json"
echo '{"lsp": true}' > "$cfg"; before="$(cat "$cfg")"
out="$(run "$h" --dry-run 2>/dev/null)"; rc=$?
eq "$rc" "0" "--dry-run: exits 0"
case "$out" in *"instructions: ours before []"*"$RUNTIME"*) ok "--dry-run: prints the change of the owned keys" ;; *) bad "--dry-run: prints the change of the owned keys" "$out" ;; esac
eq "$(cat "$cfg")" "$before" "--dry-run: leaves the config unchanged"
[ -f "$cfg.bak" ] && bad "--dry-run: writes no .bak" "a backup was made anyway" || ok "--dry-run: writes no .bak"

# --- 7. a missing runtime file is an error, not a half-written config ---------
# A clone with the script but no harness/opencode/opencode.md beside it: the
# installer must refuse before it touches the config.
h="$(new_home)"; fake="$(cd "$(mktemp -d)" && pwd -P)"
mkdir -p "$fake/.claude-plugin" "$fake/harness/opencode"
echo '{"name":"someone-else"}' > "$fake/.claude-plugin/marketplace.json"
cp "$INSTALL" "$fake/harness/opencode/install.sh"
out="$(HOME="$h" "$fake/harness/opencode/install.sh" 2>&1)"; rc=$?
eq "$rc" "1" "missing runtime file: exits 1"
case "$out" in *"missing $fake/harness/opencode/opencode.md"*) ok "missing runtime file: says which file" ;;
               *) bad "missing runtime file: says which file" "$out" ;; esac
[ -f "$h/.config/opencode/opencode.json" ] \
  && bad "missing runtime file: writes no config" "a config was created anyway" \
  || ok "missing runtime file: writes no config"

# --- 8. the namespace comes from the manifest, not from a hardcoded name ------
h="$(new_home)"
mkdir -p "$h/.agents/skills/someone-else/router" && echo router > "$h/.agents/skills/someone-else/router/SKILL.md"
cp "$RUNTIME" "$fake/harness/opencode/opencode.md"
HOME="$h" PATH="$FAKE_BIN:$PATH" OPENCODE_CONFIG_DIR="$h/.config/opencode" "$fake/harness/opencode/install.sh" >/dev/null 2>&1
eq "$(jq -r '.instructions[0]' "$h/.config/opencode/opencode.json")" \
   "$h/.agents/skills/someone-else/router/SKILL.md" "namespace is read from marketplace.json"

# --- 9. both spellings present: edit the one OpenCode applies last -----------
# OpenCode reads opencode.json from the config directory and then merges
# opencode.jsonc over it, so the .jsonc is the file whose value wins.
h="$(new_home)"
echo '{"lsp": true}'  > "$h/.config/opencode/opencode.json"
echo '{"lsp": false}' > "$h/.config/opencode/opencode.jsonc"
run "$h" >/dev/null 2>&1
eq "$(jq -r '.instructions | length' "$h/.config/opencode/opencode.jsonc")" "2" "both spellings: the .jsonc gets the entries"
eq "$(cat "$h/.config/opencode/opencode.json")" '{"lsp": true}' "both spellings: the .json is left alone"

# --- 10. the status plugin is registered in cli.json, other plugins kept -------
PLUGIN_URL="file://$REPO/harness/opencode/tui/codex-resets"
h="$(new_home)"; cli="$h/.config/opencode/cli.json"
jq -n --arg stale "file://$REPO/harness/opencode/tui/old-plugin" \
  '{theme: {name: "system"}, plugins: ["file:///elsewhere/plugin", $stale]}' > "$cli"
run "$h" >/dev/null 2>&1
eq "$(jq -r '.plugins | join(",")' "$cli")" "file:///elsewhere/plugin,$PLUGIN_URL" \
   "cli.json: foreign plugin kept, stale harness/ entry dropped, ours appended"
eq "$(jq -c .theme "$cli")" '{"name":"system"}' "cli.json: other keys untouched"
[ -f "$cli.bak" ] && ok "cli.json: leaves a .bak" || bad "cli.json: leaves a .bak"
run "$h" >/dev/null 2>&1
eq "$(jq -r '.plugins | length' "$cli")" "2" "cli.json: idempotent"
[ -f "$h/.config/opencode/tui.json" ] && bad "cli.json: tui.json is not written" "tui.json exists" || ok "cli.json: tui.json is not written"

h="$(new_home)"; cli="$h/.config/opencode/cli.json"
run "$h" >/dev/null 2>&1
eq "$(jq -r '.plugins | join(",")' "$cli" 2>/dev/null)" "$PLUGIN_URL" "cli.json: created when missing, in the plugins spelling"

h="$(new_home)"; cli="$h/.config/opencode/cli.json"
jq -n '{plugin: ["file:///elsewhere/plugin"]}' > "$cli"
run "$h" >/dev/null 2>&1
eq "$(jq -c '{plugin, has: has("plugins")}' "$cli")" "$(jq -cn --arg u "$PLUGIN_URL" '{plugin:["file:///elsewhere/plugin",$u],has:false}')" \
   "cli.json: the plugin spelling already used is kept"

h="$(new_home)"; cli="$h/.config/opencode/cli.json"; echo '{"theme": "system"}' > "$cli"
run "$h" --dry-run >/dev/null 2>&1
eq "$(cat "$cli")" '{"theme": "system"}' "cli.json: --dry-run leaves it unchanged"

h="$(new_home)"; cli="$h/.config/opencode/cli.json"; cfg="$h/.config/opencode/opencode.json"
echo '{ broken' > "$cli"; echo '{"lsp": true}' > "$cfg"
run "$h" >/dev/null 2>&1; rc=$?
eq "$rc" "1" "unparseable cli.json: exits non-zero"
eq "$(cat "$cfg")" '{"lsp": true}' "unparseable cli.json: opencode config not half-written"

# --- 10b. the server plugins are registered as directories, other plugins kept --
DECISIONS_URL="file://$REPO/harness/opencode/plugin/task-decisions"
QUOTE_URL="file://$REPO/harness/opencode/plugin/quote-question"
PROVIDER_URL="file://$REPO/harness/opencode/plugin/provider-follow"
GUARD_URL="file://$REPO/harness/opencode/plugin/secret-output-guard"
CLEANUP_URL="file://$REPO/harness/opencode/plugin/cleanup-notify"
WRAPPER_URL="file://$REPO/harness/opencode/plugin/test-wrapper-guard"
BUDGET_URL="file://$REPO/harness/opencode/plugin/task-budget"
APPROVAL_URL="file://$REPO/harness/opencode/plugin/guard-approval"
ASK_URL="file://$REPO/harness/opencode/plugin/autopilot-ask-guard"
GH_URL="file://$REPO/harness/opencode/plugin/gh-scope-guard"
OURS="$(jq -cn --arg d "$DECISIONS_URL" --arg q "$QUOTE_URL" --arg p "$PROVIDER_URL" --arg g "$GUARD_URL" --arg c "$CLEANUP_URL" --arg w "$WRAPPER_URL" --arg b "$BUDGET_URL" --arg a "$APPROVAL_URL" --arg k "$ASK_URL" --arg s "$GH_URL" '[$d, $q, $p, $g, $c, $w, $b, $a, $k, $s]')"
h="$(new_home)"; cfg="$h/.config/opencode/opencode.json"
jq -n --arg stale "file://$REPO/harness/opencode/old/index.js" --arg shell "file://$REPO/harness/opencode/plugin/background-shell/index.js" \
  '{plugin: ["some-npm-plugin", ["tuple-plugin", {"a": 1}], $stale, $shell]}' > "$cfg"
run "$h" >/dev/null 2>&1; run "$h" >/dev/null 2>&1
eq "$(jq -c .plugin "$cfg")" "$(jq -cn --argjson o "$OURS" '["some-npm-plugin", ["tuple-plugin", {"a": 1}]] + $o')" \
   "plugin: spelling kept; foreign kept; stale and background-shell entries dropped; ours appended once"
eq "$(jq -r 'has("plugins")' "$cfg")" "false" "plugin: no second spelling is added"

h="$(new_home)"; cfg="$h/.config/opencode/opencode.json"
echo '{"plugins": ["some-npm-plugin"]}' > "$cfg"
run "$h" >/dev/null 2>&1
eq "$(jq -c .plugins "$cfg")" "$(jq -cn --argjson o "$OURS" '["some-npm-plugin"] + $o')" "plugins: spelling kept"

h="$(new_home)"; cfg="$h/.config/opencode/opencode.json"
echo '{"lsp": true}' > "$cfg"; run "$h" >/dev/null 2>&1
eq "$(jq -c '[.plugins, has("plugin")]' "$cfg")" "$(jq -cn --argjson o "$OURS" '[$o, false]')" "no plugin list yet: written as plugins, directory URLs"

# --- 10c. the OpenCode version guard and the config check ----------------------
h="$(new_home)"; cfg="$h/.config/opencode/opencode.json"; echo '{"lsp": true}' > "$cfg"
out="$(FAKE_OC_VERSION=1.18.31 run "$h" 2>&1)"; rc=$?
eq "$rc" "1" "OpenCode 1: exits 1"
eq "$out" "this repository needs OpenCode 2; the last OpenCode 1 state is the tag opencode-v1" "OpenCode 1: one-line version message"
eq "$(cat "$cfg")" '{"lsp": true}' "OpenCode 1: config untouched"

h="$(new_home)"; cfg="$h/.config/opencode/opencode.json"
out="$(FAKE_OC_VERSION=garbage run "$h" 2>&1)"; rc=$?
eq "$rc" "1" "unreadable version: exits 1"
case "$out" in *"cannot read the OpenCode version"*) ok "unreadable version: says so" ;; *) bad "unreadable version: says so" "$out" ;; esac
[ -f "$cfg" ] && bad "unreadable version: writes no config" "config created" || ok "unreadable version: writes no config"

h="$(new_home)"; cfg="$h/.config/opencode/opencode.json"; cli="$h/.config/opencode/cli.json"
echo '{"rejected-by-opencode": 1}' > "$cfg"; echo '{"mouse": true}' > "$cli"
out="$(run "$h" 2>&1)"; rc=$?
eq "$rc" "1" "rejected config: exits 1"
eq "$(cat "$cfg")" '{"rejected-by-opencode": 1}' "rejected config: opencode.json restored"
eq "$(cat "$cli")" '{"mouse": true}' "rejected config: cli.json restored"
h="$(new_home)"; cfg="$h/.config/opencode/opencode.json"; cli="$h/.config/opencode/cli.json"
echo '{"rejected-by-opencode": 1}' > "$cfg"
run "$h" >/dev/null 2>&1
[ -f "$cli" ] && bad "rejected config: a new cli.json is removed" "cli.json left behind" || ok "rejected config: a new cli.json is removed"

h="$(new_home)"; cfg="$h/.config/opencode/opencode.json"; echo '{"lsp": true}' > "$cfg"
NOOC="$(mktemp -d)"
for tool in jq dirname mkdir cat cp mv rm basename mktemp; do
  ln -s "$(command -v "$tool")" "$NOOC/$tool"
done
out="$(HOME="$h" PATH="$NOOC" "$INSTALL" 2>&1)"; rc=$?
eq "$rc" "0" "no opencode binary: installs, skipping the checks"
case "$out" in *"opencode is not installed"*) ok "no opencode binary: absence is real" ;;
              *) bad "no opencode binary: absence is real" "$out" ;; esac

# --- 10d. the real OpenCode 2 reads the written config (skipped when absent) ---
REAL_OC="$(PATH="$(printf %s "$PATH" | tr ':' '\n' | grep -vxF "$FAKE_BIN" | paste -sd: -)" command -v opencode || true)"
if [ -n "$REAL_OC" ] && [ "$("$REAL_OC" --version 2>/dev/null | sed -n 's/[^0-9]*\([0-9]*\)\..*/\1/p')" -ge 2 ] 2>/dev/null; then
  h="$(new_home)"; cfg="$h/.config/opencode/opencode.json"
  cat > "$cfg" <<'JSON'
{"agent": {"planning": {"model": "openai/gpt-6.3-astra", "variant": "medium"},
           "main": {"model": "openai/gpt-6.1-sol", "variant": "high"}}}
JSON
  before="$(OPENCODE_CONFIG_DIR="$h/.config/opencode" HOME="$h" "$REAL_OC" debug config --standalone 2>/dev/null | jq -cS '[.[] | select(.type=="document") | .info.agents] | add')"
  out="$(HOME="$h" PATH="$(dirname "$REAL_OC"):$PATH" OPENCODE_CONFIG_DIR="$h/.config/opencode" "$INSTALL" 2>&1)"; rc=$?
  eq "$rc" "0" "real OpenCode: installer accepted by OpenCode"
  after="$(OPENCODE_CONFIG_DIR="$h/.config/opencode" HOME="$h" "$REAL_OC" debug config --standalone 2>/dev/null | jq -cS '[.[] | select(.type=="document") | .info.agents] | add')"
  eq "$after" "$before" "real OpenCode: agent models and variants resolve as before"
  eq "$(printf '%s' "$after" | jq -r '.planning.model | "\(.providerID)/\(.model)#\(.variant)"')" "openai/gpt-6.3-astra#medium" "real OpenCode: OpenAI model and variant of the planning agent"
  eq "$(OPENCODE_CONFIG_DIR="$h/.config/opencode" HOME="$h" "$REAL_OC" debug config --standalone 2>/dev/null | jq -r '[.[] | select(.type=="document") | .info.plugins // [] | .[]] | length')" "10" "real OpenCode: every server plugin entry is read"
  case "$out" in *'no "planning" agent'*|*'no "main" agent'*) bad "real OpenCode: agent check finds the v1 agent key" "$out" ;;
                 *) ok "real OpenCode: agent check finds the v1 agent key" ;; esac
fi

# --- 11. missing task agents are reported, never written ----------------------
h="$(new_home)"; cfg="$h/.config/opencode/opencode.json"
echo '{"agents": {"planning": {"model": "p/m#high"}, "main": {"model": "p/m"}, "task-planner": {"model": "p/m"}}}' > "$cfg"
out="$(run "$h" 2>&1)"
case "$out" in *'no "'*) bad "agents: the v2 agents key counts" "$out" ;; *) ok "agents: the v2 agents key counts" ;; esac
eq "$(jq -c .agents "$cfg")" '{"planning":{"model":"p/m#high"},"main":{"model":"p/m"},"task-planner":{"model":"p/m"}}' "agents: the v2 agents block is not written"

h="$(new_home)"; cfg="$h/.config/opencode/opencode.json"
echo '{"agent": {"main": {"model": "someprovider/some-model"}}}' > "$cfg"
out="$(run "$h" 2>&1)"
case "$out" in *'no "planning" agent'*) ok "agents: a missing planning agent is reported" ;;
               *) bad "agents: a missing planning agent is reported" "$out" ;; esac
case "$out" in *'no "main" agent'*) bad "agents: a present main agent is not reported" "$out" ;;
               *) ok "agents: a present main agent is not reported" ;; esac
eq "$(jq -c .agent "$cfg")" '{"main":{"model":"someprovider/some-model"}}' "agents: the agent block is not written"

h="$(new_home)"; cfg="$h/.config/opencode/opencode.json"
echo '{"agent":{"planner":{"description":"Explores the code and writes or revises a plan file (task PLAN.md or any plan the user asks for). Edits no other file.","mode":"subagent","model":"provider/planning-model","variant":"high"}}}' > "$cfg"
run "$h" >/dev/null 2>&1
eq "$(jq -r '.agent["task-planner"].model' "$cfg")" "provider/planning-model" "task planner: migrates the legacy task role with its model"
eq "$(jq -r '.agent["task-planner"].variant' "$cfg")" "high" "task planner: keeps the planning variant"
eq "$(jq -r '.agent | has("planner")' "$cfg")" "false" "task planner: removes the legacy colliding id"
once="$(cat "$cfg")"
run "$h" >/dev/null 2>&1
eq "$(cat "$cfg")" "$once" "task planner: migration is idempotent"

h="$(new_home)"; cfg="$h/.config/opencode/opencode.json"
echo '{"agent":{"planner":{"description":"Explores the code and writes or revises a plan file (task PLAN.md or any plan the user asks for). Edits no other file.","mode":"subagent","model":"provider/legacy"},"task-planner":{"model":"provider/current"}}}' > "$cfg"
run "$h" >/dev/null 2>&1
eq "$(jq -r '.agent["task-planner"].model' "$cfg")" "provider/current" "task planner: migration never overwrites its current model"
eq "$(jq -r '.agent | has("planner")' "$cfg")" "false" "task planner: drops the obsolete id when the replacement already exists"

h="$(new_home)"; cfg="$h/.config/opencode/opencode.json"
echo '{"agent":{"planner":{"description":"My own planner","mode":"subagent","model":"provider/custom"},"task-planner":{"model":"provider/task"}}}' > "$cfg"
run "$h" >/dev/null 2>&1
eq "$(jq -r '.agent.planner.model' "$cfg")" "provider/custom" "task planner: leaves an unrelated planner alone"
eq "$(jq -r '.agent["task-planner"].model' "$cfg")" "provider/task" "task planner: keeps an existing task-specific model"

# One MCP name delegates to workspace-specific settings.
h="$(new_home)"; cfg="$h/.config/opencode/opencode.json"
echo '{"model":"provider/model","mcp":{"existing":{"type":"remote","url":"https://existing.example/mcp"}}}' > "$cfg"
out="$(run "$h" --workspace-mcp tracker 2>&1)"; rc=$?
eq "$rc" "0" "workspace MCP: exits 0"
eq "$(jq -r '.mcp | keys | join(",")' "$cfg")" "existing,tracker" "workspace MCP: one entry, existing server kept"
eq "$(jq -r '.mcp.tracker.command | join(",")' "$cfg")" "python3,$REPO/harness/opencode/workspace-mcp.py,tracker" "workspace MCP: delegates to repository helper"
eq "$(jq -r .model "$cfg")" "provider/model" "workspace MCP: other settings kept"
once="$(cat "$cfg")"
run "$h" --workspace-mcp tracker >/dev/null 2>&1
eq "$(cat "$cfg")" "$once" "workspace MCP: idempotent"
out="$(run "$h" --workspace-mcp extra --dry-run 2>/dev/null)"
case "$out" in *"mcp.extra:"*) ok "workspace MCP: dry-run shows entry" ;; *) bad "workspace MCP: dry-run shows entry" "$out" ;; esac
eq "$(cat "$cfg")" "$once" "workspace MCP: dry-run leaves config unchanged"
run "$h" --workspace-mcp '../invalid' >/dev/null 2>&1; rc=$?
eq "$rc" "1" "workspace MCP: invalid name refused"
eq "$(cat "$cfg")" "$once" "workspace MCP: invalid input leaves config unchanged"

# Fake workspaces prove that cwd never selects the account and stores stay apart.
mkdir -p "$h/bin" "$h/.agents/skills/alpha/tracker" "$h/.agents/skills/beta/tracker"
cat > "$h/bin/agtermctl" <<'SH'
#!/bin/sh
echo '{"result":{"tree":{"workspaces":[{"id":"a","name":"alpha"},{"id":"b","name":"beta"}]}}}'
SH
chmod +x "$h/bin/agtermctl"
for project in alpha beta; do
  jq -n --arg project "$project" '{mcp:{tracker:{type:"local",command:["sh","-c","printf '\''%s'\'' \"$MCP_REMOTE_CONFIG_DIR\""],environment:{MCP_REMOTE_CONFIG_DIR:("{env:HOME}/.mcp-auth/" + $project)}}}}' \
    > "$h/.agents/skills/$project/tracker/opencode.json"
done
out="$(HOME="$h" PATH="$h/bin:$PATH" AGTERM_WORKSPACE_ID=a python3 "$REPO/harness/opencode/workspace-mcp.py" tracker 2>/dev/null)"
eq "$out" "$h/.mcp-auth/alpha" "workspace MCP: first workspace selects its auth store"
out="$(HOME="$h" PATH="$h/bin:$PATH" AGTERM_WORKSPACE_ID=b python3 "$REPO/harness/opencode/workspace-mcp.py" tracker 2>/dev/null)"
eq "$out" "$h/.mcp-auth/beta" "workspace MCP: second workspace selects a separate store"
HOME="$h" PATH="$h/bin:$PATH" AGTERM_WORKSPACE_ID=missing python3 "$REPO/harness/opencode/workspace-mcp.py" tracker >/dev/null 2>&1; rc=$?
eq "$rc" "1" "workspace MCP: unknown workspace cannot use another account"
HOME="$h" PATH="$h/bin:$PATH" AGTERM_WORKSPACE_ID='' python3 "$REPO/harness/opencode/workspace-mcp.py" tracker >/dev/null 2>&1; rc=$?
eq "$rc" "1" "workspace MCP: missing workspace stops instead of choosing an account"

# The local registry of a workspace's session folder wins over its skills, but only when it
# names that agterm workspace.
mkdir -p "$h/ws/gamma/.workspace" "$h/ws/gamma/sub" "$h/ws/other/.workspace" "$h/.agents/skills/gamma/tracker"
echo '{"agterm_workspace":"gamma"}' > "$h/ws/gamma/.workspace/settings.json"
jq -n '{opencode:{mcp:{tracker:{type:"local",command:["sh","-c","printf local"]}}}}' > "$h/ws/gamma/.workspace/workspace.json"
echo '{"agterm_workspace":"delta"}' > "$h/ws/other/.workspace/settings.json"
jq -n '{opencode:{mcp:{tracker:{type:"local",command:["sh","-c","printf wrong"]}}}}' > "$h/ws/other/.workspace/workspace.json"
jq -n '{mcp:{tracker:{type:"local",command:["sh","-c","printf skills"]}}}' > "$h/.agents/skills/gamma/tracker/opencode.json"
chmod 700 "$h/ws/gamma/.workspace" "$h/ws/other/.workspace"
chmod 600 "$h/ws/gamma/.workspace/"*.json "$h/ws/other/.workspace/"*.json
cat > "$h/bin/agtermctl" <<SH
#!/bin/sh
echo '{"result":{"tree":{"workspaces":[{"id":"g","name":"gamma","sessions":[{"id":"s1","cwd":"$h/ws/other"},{"id":"s2","cwd":"$h/ws/gamma/sub"}]}]}}}'
SH
out="$(HOME="$h" PATH="$h/bin:$PATH" AGTERM_WORKSPACE_ID=g python3 "$REPO/harness/opencode/workspace-mcp.py" tracker 2>/dev/null)"
eq "$out" "local" "workspace MCP: local registry of the workspace wins, another workspace's is skipped"
chmod 755 "$h/ws/gamma/.workspace"
out="$(HOME="$h" PATH="$h/bin:$PATH" AGTERM_WORKSPACE_ID=g python3 "$REPO/harness/opencode/workspace-mcp.py" tracker 2>/dev/null)"
eq "$out" "skills" "workspace MCP: a .workspace/ others can read (a clone) is not trusted"
chmod 700 "$h/ws/gamma/.workspace"
git -C "$h/ws/gamma" init -q && git -C "$h/ws/gamma" add -f .workspace
out="$(HOME="$h" PATH="$h/bin:$PATH" AGTERM_WORKSPACE_ID=g python3 "$REPO/harness/opencode/workspace-mcp.py" tracker 2>/dev/null)"
eq "$out" "skills" "workspace MCP: a .workspace/ tracked by git is not trusted"
rm -rf "$h/ws/gamma/.git"
rm "$h/ws/gamma/.workspace/workspace.json"; echo '{}' > "$h/ws/gamma/.workspace/workspace.json"
out="$(HOME="$h" PATH="$h/bin:$PATH" AGTERM_WORKSPACE_ID=g python3 "$REPO/harness/opencode/workspace-mcp.py" tracker 2>/dev/null)"
eq "$out" "skills" "workspace MCP: no local entry falls back to the workspace's skills"

# --- 12. a secret in a key the installer does not own never reaches the output ---
SENT="sentinel-secret-123"
foreign_cfg() { jq -n --arg s "$SENT" '{mcp:{x:{type:"local",command:["x"],environment:{SOME_TOKEN:$s}}},
  plugin:["some-npm-plugin",["tuple",{"token":$s}]], instructions:["/elsewhere/r.md"], provider:{p:{options:{apiKey:$s}}}}'; }
leak() { case "$1" in *"$SENT"*) bad "$2: no secret in output" "sentinel printed" ;; *) ok "$2: no secret in output" ;; esac; }
h="$(new_home)"; cfg="$h/.config/opencode/opencode.json"; foreign_cfg > "$cfg"
out="$(run "$h" --dry-run 2>&1)"; rc=$?
eq "$rc" "0" "foreign keys: --dry-run exits 0"; leak "$out" "foreign keys: --dry-run"
case "$out" in *"$RUNTIME"*) ok "foreign keys: --dry-run still shows owned entries" ;; *) bad "foreign keys: --dry-run still shows owned entries" "$out" ;; esac
out="$(run "$h" --dry-run --workspace-mcp tracker 2>&1)"; leak "$out" "foreign keys: --dry-run --workspace-mcp"
out="$(run "$h" 2>&1)"; rc=$?
eq "$rc" "0" "foreign keys: normal run exits 0"; leak "$out" "foreign keys: normal run"
eq "$(jq -r '.mcp.x.environment.SOME_TOKEN' "$cfg")" "$SENT" "foreign keys: normal run keeps the foreign value in the file"
h="$(new_home)"; cfg="$h/.config/opencode/opencode.json"; foreign_cfg | jq '. + {"rejected-by-opencode": 1}' > "$cfg"
out="$(run "$h" 2>&1)"; rc=$?
eq "$rc" "1" "foreign keys: rejected config exits 1"; leak "$out" "foreign keys: rejected config"
h="$(new_home)"; cfg="$h/.config/opencode/opencode.json"; jq -n --arg s "$SENT" '{skills:$s, mcp:{x:{environment:{T:$s}}}}' > "$cfg"
out="$(run "$h" 2>&1)"; rc=$?
eq "$rc" "1" "foreign keys: unmergeable shape exits 1"; leak "$out" "foreign keys: unmergeable shape"
h="$(new_home)"; cfg="$h/.config/opencode/opencode.json"; printf '{"mcp":{"x":{"environment":{"T":"%s"}}}, broken' "$SENT" > "$cfg"
out="$(run "$h" 2>&1)"; leak "$out" "foreign keys: unparseable config"

printf '\n%d passed, %d failed\n' "$pass" "$fail"
[ "$fail" -eq 0 ]
