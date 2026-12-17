#!/usr/bin/env bash
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd -P)"
base="${AUTOPILOT_TEST_TMPDIR:-$PWD/.scratch}"
mkdir -p "$base"
work="$(mktemp -d "$base/autopilot-test.XXXXXX")"
trap 'rm -rf "$work"' EXIT
# the fake home is no part of a git repo, also when the test folder lies inside one (the default .scratch of a checkout):
# remote.sh mirrors a skill or command whose folder is in a github.com repo, and copies only the others
export GIT_CEILING_DIRECTORIES="$(cd "$work" && pwd -P)"
export HOME="$work/home" FAKE_AUTOPILOT_TEST="$work"
mkdir -p "$HOME/.ssh" "$HOME/.local/bin" "$HOME/.agents/skills/example/one" \
  "$HOME/.config/opencode/agents" "$HOME/.config/opencode/command" "$work/bin" \
  "$work/ws/.workspace/autopilot" "$work/ws/.workspace/projects"
export PATH="$work/bin:$PATH" AGTERMCTL=agtermctl AGTERM_SESSION_ID=caller \
  AGTERM_WINDOW_ID=window AGTERM_SOCKET="$work/socket" AGTERM_PANE=left
unset AUTOPILOT_HARNESS AGTERM_PANE_ID OPENCODE_SESSION_ID ANTIGRAVITY_AGENT ANTIGRAVITY_CONVERSATION_ID
cat > "$work/bin/agtermctl" <<'SH'
#!/bin/bash
case "$1 $2" in
  'tree --json') cat "$FAKE_AUTOPILOT_TEST/tree.json" ;;
  'hooks list') echo '{"result":{"hooks":{"path":""}}}' ;;
  'zmx attach') echo '{"result":{"id":"local-box"}}' ;;
  'session new')
    while [ "$1" != --command ]; do shift; done
    printf '%s' "$2" > "$FAKE_AUTOPILOT_TEST/remote-command"
    echo '{"result":{"id":"box-main"}}' ;;
  *) echo '{"result":{}}' ;;
esac
SH
chmod +x "$work/bin/agtermctl"
cp "$work/bin/agtermctl" "$HOME/.local/bin/agtermctl"
cat > "$work/tree.json" <<'JSON'
{"result":{"tree":{"workspaces":[{"sessions":[{"id":"selected","active":true,"foreground":["claude"]},{"id":"caller","active":false,"foreground":["/bin/opencode"],"splitForeground":["claude"],"surfaces":[{"paneID":"left-id","kind":"left"},{"paneID":"right-id","kind":"right"}]}]}]}}}
JSON
[ "$(bash "$here/harness.sh")" = opencode ]
[ "$(AGTERM_PANE=right bash "$here/harness.sh")" = claude ]
[ "$(AGTERM_PANE_ID=right-id bash "$here/harness.sh")" = claude ]
cp "$work/tree.json" "$work/known-tree.json"
echo '{"result":{"tree":{"workspaces":[{"sessions":[{"id":"caller","foreground":["node","/usr/lib/node_modules/@anthropic-ai/claude-code/cli.js"]}]}]}}}' > "$work/tree.json"
[ "$(bash "$here/harness.sh")" = claude ]
echo '{"result":{"tree":{"workspaces":[{"sessions":[{"id":"caller","foreground":["vim"]}]}]}}}' > "$work/tree.json"
if bash "$here/harness.sh" >/dev/null 2>&1; then echo 'unsupported caller accepted' >&2; exit 1; fi
echo '{"result":{"tree":{"workspaces":[{"sessions":[{"id":"caller"}]}]}}}' > "$work/tree.json"
[ "$(AUTOPILOT_HARNESS=opencode bash "$here/harness.sh")" = opencode ]
# Antigravity: the pane shows `agy`; a pane with no program takes AUTOPILOT_HARNESS, else agy's own variable
[ "$(AUTOPILOT_HARNESS=antigravity bash "$here/harness.sh")" = antigravity ]
[ "$(ANTIGRAVITY_AGENT=1 bash "$here/harness.sh")" = antigravity ]
[ "$(ANTIGRAVITY_AGENT=1 AUTOPILOT_HARNESS=claude bash "$here/harness.sh")" = claude ]
if bash "$here/harness.sh" >/dev/null 2>&1; then echo 'a pane with no program and no variable was accepted' >&2; exit 1; fi
echo '{"result":{"tree":{"workspaces":[{"sessions":[{"id":"caller","foreground":["/usr/local/bin/agy","--model","gemini-4-neon-high"]}]}]}}}' > "$work/tree.json"
[ "$(bash "$here/harness.sh")" = antigravity ]
echo '{"result":{"tree":{"workspaces":[{"sessions":[{"id":"caller","foreground":["vim"]}]}]}}}' > "$work/tree.json"
if ANTIGRAVITY_AGENT=1 bash "$here/harness.sh" >/dev/null 2>&1; then echo 'agy variables won over the pane' >&2; exit 1; fi
cp "$work/known-tree.json" "$work/tree.json"
echo 'caller and pane detection: PASS'

# provider.sh reads the model of the calling OpenCode session from the background service, without the password
# of a private server; FAKE_SESSION_PROVIDER is the provider of the fake session's stored model (empty: no stored
# model, as an OpenAI control room of `autopilot opencode` has). Without one, the session runs on its agent's model
# (FAKE_SESSION_AGENT, "-" for none; FAKE_AGENT_PROVIDER, empty for an agent with no model), else on the config's
# default model (FAKE_CONFIG_MODEL); FAKE_AGENT_LATE answers that many reads of the agent with a 404 first, as a cold
# location does. An earlier config document sets FAKE_EARLY_MODEL (default other/early), which a later one overrides.
# Every read but the session's must name the session's location.
cat > "$work/bin/opencode" <<'SH'
#!/bin/bash
[ -z "${OPENCODE_PASSWORD:-}" ] || { echo 'the password of a private server went to the service' >&2; exit 7; }
[ "$1" = api ] || exit 9; shift
# FAKE_NO_SERVICE: no background service answers; a standalone server still reads the store
if [ "$1" = --standalone ]; then shift; elif [ -n "${FAKE_NO_SERVICE:-}" ]; then echo 'no service' >&2; exit 1; fi
header=""
if [ "$1" = -H ]; then header="$2"; shift 2; fi
[ "$1" = GET ] || exit 9
if [ "$2" = "/api/session/$FAKE_SESSION_ID" ]; then
  jq -cn --arg id "$FAKE_SESSION_ID" --arg p "${FAKE_SESSION_PROVIDER:-}" --arg a "${FAKE_SESSION_AGENT:-main}" \
    '{data: ({id: $id, location: {directory: "/work/the room"}}
      + (if $a == "-" then {} else {agent: $a} end)
      + (if $p == "" then {} else {model: {id: "m", providerID: $p, variant: "high"}} end))}'
  exit 0
fi
case "$2" in /api/session/*) echo '{"_tag":"SessionNotFoundError"}'; exit 1 ;; esac
[ "$header" = "x-opencode-directory:%2Fwork%2Fthe%20room" ] || { echo "no location: $header $2" >&2; exit 9; }
case "$2" in
  /api/config)
    jq -cn --arg m "${FAKE_CONFIG_MODEL:-}" --arg d "${FAKE_DEFAULT_AGENT:-}" --arg e "${FAKE_EARLY_MODEL-other/early}" \
      '[{type: "document", info: (if $e == "" then {} else {model: $e} end)},
        {type: "document", info: ((if $m == "" then {} elif ($m | startswith("{")) then {model: ($m | fromjson)} else {model: $m} end)
          + (if $d == "" then {} else {default_agent: $d} end))},
        {type: "directory"}]' ;;
  /api/agent/*)
    agent="${2#/api/agent/}"
    echo "$agent" >> "$FAKE_AUTOPILOT_TEST/agent-reads"
    [ -z "${FAKE_AGENT_ERROR:-}" ] || { echo '{"_tag":"ServiceUnavailableError"}'; exit 1; }
    late="$(cat "$FAKE_AUTOPILOT_TEST/agent-late" 2>/dev/null || echo "${FAKE_AGENT_LATE:-0}")"
    if [ "$late" -gt 0 ]; then
      echo $((late - 1)) > "$FAKE_AUTOPILOT_TEST/agent-late"
      echo "{\"_tag\":\"AgentNotFoundError\",\"agentID\":\"$agent\"}"; exit 1
    fi
    jq -cn --arg a "$agent" --arg p "${FAKE_AGENT_PROVIDER:-}" \
      '{data: ({id: $a, mode: "primary"} + (if $p == "" then {} else {model: {id: "m", providerID: $p}} end))}' ;;
  *) exit 9 ;;
esac
SH
chmod +x "$work/bin/opencode"
export FAKE_SESSION_ID=ses_caller FAKE_SESSION_PROVIDER=google-ai-plan
[ "$(OPENCODE_SESSION_ID=ses_caller OPENCODE_PASSWORD=private bash "$here/provider.sh")" = google-ai-plan ]
[ "$(OPENCODE_SESSION_ID=ses_caller OPENCODE_PASSWORD=private bash "$here/provider.sh" --model)" = google-ai-plan/m#high ]
[ "$(FAKE_SESSION_PROVIDER=openai OPENCODE_SESSION_ID=ses_caller bash "$here/provider.sh")" = openai ]
[ "$(FAKE_NO_SERVICE=1 OPENCODE_SESSION_ID=ses_caller bash "$here/provider.sh")" = google-ai-plan ]
if bash "$here/provider.sh" >/dev/null 2>&1; then echo 'a caller without a session was given a provider' >&2; exit 1; fi
if OPENCODE_SESSION_ID=ses_other bash "$here/provider.sh" >/dev/null 2>&1; then echo 'an unknown session was given a provider' >&2; exit 1; fi
if OPENCODE_SESSION_ID='ses_x;rm' bash "$here/provider.sh" >/dev/null 2>&1; then echo 'a bad session id was used' >&2; exit 1; fi
if FAKE_SESSION_PROVIDER="x'y" OPENCODE_SESSION_ID=ses_caller bash "$here/provider.sh" >/dev/null 2>&1; then
  echo 'a provider with quotes was printed' >&2; exit 1
fi
# --record: a failed detection keeps the previous record; a detection replaces it, with no temp file left
rec="$work/record/provider"; mrec="$work/record/model"; srec="$work/record/control-session"; mkdir -p "$work/record"; echo google-ai-plan > "$rec"
if bash "$here/provider.sh" --record "$rec" --record-model "$mrec" >/dev/null 2>&1; then echo 'a failed detection wrote the record' >&2; exit 1; fi
[ "$(cat "$rec")" = google-ai-plan ] || { echo "a failed detection changed the record: $(cat "$rec")" >&2; exit 1; }
[ ! -e "$mrec" ] || { echo 'a failed detection wrote the model record' >&2; exit 1; }
FAKE_SESSION_PROVIDER=openai OPENCODE_SESSION_ID=ses_caller bash "$here/provider.sh" --record "$rec" --record-model "$mrec" --record-session "$srec"
[ "$(cat "$rec")" = openai ] || { echo "the detection did not replace the record" >&2; exit 1; }
[ "$(cat "$mrec")" = openai/m#high ] || { echo "the detection did not write the model record: $(cat "$mrec")" >&2; exit 1; }
[ "$(cat "$srec")" = ses_caller ] || { echo "the detection did not write the session record: $(cat "$srec")" >&2; exit 1; }
[ "$(ls -1 "$work/record" | wc -l | tr -d ' ')" = 3 ] || { echo "the record write left a temp file" >&2; exit 1; }
echo 'caller provider detection: PASS'
# a session with no stored model: its agent's model, else the config's default model, read at its location
nomodel() { rm -f "$work/agent-reads" "$work/agent-late"; FAKE_SESSION_PROVIDER= OPENCODE_SESSION_ID=ses_caller \
  PROVIDER_AGENT_WAIT=0 PROVIDER_AGENT_POLLS=3 bash "$here/provider.sh" "$@"; }
[ "$(FAKE_AGENT_PROVIDER=openai nomodel)" = openai ] || { echo 'the agent model did not give openai' >&2; exit 1; }
[ "$(cat "$work/agent-reads")" = main ] || { echo "the session agent was not read: $(cat "$work/agent-reads")" >&2; exit 1; }
[ "$(FAKE_AGENT_PROVIDER=google-ai-plan FAKE_CONFIG_MODEL=openai/gpt nomodel)" = google-ai-plan ] \
  || { echo 'the config model won over the agent model' >&2; exit 1; }
[ "$(FAKE_CONFIG_MODEL=openai/gpt nomodel)" = openai ] || { echo 'a config model string did not give openai' >&2; exit 1; }
[ "$(FAKE_CONFIG_MODEL='{"providerID":"openai","model":"gpt"}' nomodel)" = openai ] \
  || { echo 'a config model object did not give openai' >&2; exit 1; }
[ "$(FAKE_SESSION_AGENT=- FAKE_DEFAULT_AGENT=planning FAKE_AGENT_PROVIDER=openai nomodel)" = openai ]
[ "$(cat "$work/agent-reads")" = planning ] || { echo "the default agent was not read: $(cat "$work/agent-reads")" >&2; exit 1; }
[ "$(FAKE_SESSION_AGENT=- FAKE_AGENT_PROVIDER=openai nomodel)" = openai ]
[ "$(cat "$work/agent-reads")" = build ] || { echo "the fallback agent was not build: $(cat "$work/agent-reads")" >&2; exit 1; }
[ "$(FAKE_AGENT_LATE=2 FAKE_AGENT_PROVIDER=openai nomodel)" = openai ] || { echo 'a late agent was not waited for' >&2; exit 1; }
if FAKE_AGENT_LATE=10 FAKE_AGENT_PROVIDER=openai FAKE_CONFIG_MODEL=openai/gpt nomodel >/dev/null 2>&1; then
  echo 'an agent that never loaded fell back to the config model' >&2; exit 1
fi
if FAKE_AGENT_ERROR=1 FAKE_CONFIG_MODEL=openai/gpt nomodel >/dev/null 2>&1; then
  echo 'a failed agent read fell back to the config model' >&2; exit 1
fi
if FAKE_EARLY_MODEL= nomodel >/dev/null 2>&1; then echo 'a session with no model anywhere was given a provider' >&2; exit 1; fi
if FAKE_SESSION_AGENT='a/b' FAKE_AGENT_PROVIDER=openai nomodel >/dev/null 2>&1; then echo 'a bad agent id was used' >&2; exit 1; fi
[ "$(FAKE_NO_SERVICE=1 FAKE_AGENT_PROVIDER=openai nomodel)" = openai ] || { echo 'the standalone chain failed' >&2; exit 1; }
FAKE_AGENT_PROVIDER=openai nomodel --record "$rec"
[ "$(cat "$rec")" = openai ] || { echo "a session with no model did not record openai" >&2; exit 1; }
echo 'caller provider detection, session with no stored model: PASS'


cat > "$work/bin/ssh" <<'SH'
#!/bin/bash
cmd="${!#}"
case "$cmd" in
  true|'test -x '*) exit 0 ;;
  'printf %s "$HOME"') printf '%s' "$FAKE_AUTOPILOT_TEST/box-home" ;;
  'cat /etc/autopilot-remote-image'*) printf '%s\n' "$FAKE_IMAGE_HASH" ;;
  'cat $HOME/.autopilot-remote-'*)
    if [ -f "$FAKE_AUTOPILOT_TEST/sent" ]; then echo done; else echo connected; fi ;;
  *'agtermctl tree --json'*)
    if [ -f "$FAKE_AUTOPILOT_TEST/box-tree.json" ]; then cat "$FAKE_AUTOPILOT_TEST/box-tree.json"
    else echo '{"result":{"tree":{"workspaces":[]}}}'; fi ;;
  'cat '*'/.workspace/autopilot/harness'*) echo "$FAKE_BOX_HARNESS" ;;
  'cat '*'/.workspace/autopilot/provider'*) if [ -n "${FAKE_BOX_PROVIDER+set}" ]; then echo "$FAKE_BOX_PROVIDER"; else echo missing; fi ;;
  'cat '*'/.workspace/autopilot/model'*) if [ -n "${FAKE_BOX_MODEL+set}" ]; then echo "$FAKE_BOX_MODEL"; else echo missing; fi ;;
  'bash -s -- '*) bash -c "$cmd" ;;
  'tar -C '*)
    mkdir -p "$FAKE_AUTOPILOT_TEST/payload"
    tar -xf - -C "$FAKE_AUTOPILOT_TEST/payload"
    touch "$FAKE_AUTOPILOT_TEST/sent" ;;
  'rm -rf '*) exit 0 ;;
  *) echo "unexpected fake ssh command: $cmd" >&2; exit 1 ;;
esac
SH
cat > "$work/bin/nohup" <<'SH'
#!/bin/sh
exit 0
SH
chmod +x "$work/bin/ssh" "$work/bin/nohup"
cat > "$HOME/.ssh/config" <<'CONF'
# autopilot-remote box begin
Host box
  ProxyJump host
  Port 2222
# autopilot-remote box end
CONF
echo '{"agterm_workspace":"example"}' > "$work/ws/.workspace/settings.json"
echo '{"repos":[]}' > "$work/ws/.workspace/projects/example.json"
printf 'service:\n  source_dir: "%s/service"\n' "$(cd "$here/.." && pwd -P)" > "$work/ws/.workspace/autopilot/config.yaml"
touch "$work/ws/.workspace/autopilot/secrets.env"
echo '{"model":"provider/model"}' > "$HOME/.config/opencode/opencode.json"
echo '---' > "$HOME/.config/opencode/agents/custom.md"
echo 'Load the autopilot skill.' > "$HOME/.config/opencode/command/autopilot.md"
echo '---' > "$HOME/.agents/skills/example/one/SKILL.md"
export FAKE_IMAGE_HASH="$(bash -c 'source "$1/box-image.sh"; box_image_hash' sh "$here")"
if ! (cd "$work/ws" && bash "$here/remote.sh") > "$work/remote.log" 2>&1; then
  cat "$work/remote.log" >&2
  exit 1
fi
payload="$work/payload"
[ "$(jq -r .model "$payload/home/.config/opencode/opencode.json")" = provider/model ]
[ -f "$payload/home/.config/opencode/agents/custom.md" ]
[ -f "$payload/home/.config/opencode/commands/autopilot.md" ]
[ ! -e "$payload/home/.claude" ]
tar -tf "$payload/copies.tar" | grep -q 'example/one/SKILL.md'
grep -q '/harness/opencode/install.sh' "$payload/manifest"
if grep -q '/harness/claude-code/install.sh' "$payload/manifest"; then exit 1; fi
grep -q '^harness: "opencode"$' "$work/ws/.workspace/autopilot/remote.yaml"
grep -q opencode "$work/remote-command"
grep -q 'AUTO_MAIN=local-box' "$work/remote.log"
echo 'remote OpenCode transfer and launch: PASS'

# run_remote <args>: the remote script again, with no data sent yet; remote-command holds the box session's command
run_remote() {
  rm -rf "$work/sent" "$payload" "$work/remote-command"
  (cd "$work/ws" && bash "$here/remote.sh" "$@") > "$work/remote.log" 2>&1 || { cat "$work/remote.log" >&2; exit 1; }
}
session_file="$work/ws/.workspace/autopilot/remote-session.json"
# the arguments after the script's name: mode, workspace, token, size, harness, old auto main
box_args() { tr -d '\\' < "$work/remote-command" | sed -n "s/.* box-session \(.*\)/\1/p"; }
fail() { echo "FAIL: $*" >&2; cat "$work/remote.log" >&2; exit 1; }

echo '{"result":{"tree":{"workspaces":[{"sessions":[{"id":"caller","foreground":["claude"]}]}]}}}' > "$work/tree.json"
mkdir -p "$HOME/.claude/skills/one" && echo '---' > "$HOME/.claude/skills/one/SKILL.md"
run_remote
grep -q '^harness: "opencode"$' "$work/ws/.workspace/autopilot/remote.yaml" || fail 'a box on OpenCode left it for a Claude Code caller'
echo 'a box on OpenCode keeps it: PASS'

run_remote --harness claude
grep -q '^harness: "claude"$' "$work/ws/.workspace/autopilot/remote.yaml" || fail '--harness claude did not win'
echo '--harness wins: PASS'

echo '{"result":{"tree":{"workspaces":[{"name":"example","sessions":[{"id":"old-main","name":"auto main"}]}]}}}' > "$work/box-tree.json"
export FAKE_BOX_HARNESS=claude
run_remote
case "$(box_args)" in "sync example "*) ;; *) fail "the same harness is not a sync: $(box_args)" ;; esac
[ "$(jq -r .box_session_id "$session_file")" = old-main ] || fail 'a sync changed auto main'
echo 'the same harness syncs: PASS'

run_remote --harness opencode
case "$(box_args)" in "switch example "*" opencode old-main "*) ;; *) fail "the other harness is not a switch: $(box_args)" ;; esac
[ "$(jq -r .box_session_id "$session_file")" = box-main ] || fail 'the switch did not record the new auto main'
grep -q '^harness: "opencode"$' "$work/ws/.workspace/autopilot/remote.yaml" || fail 'the switch did not record OpenCode'
echo 'the other harness switches: PASS'

if (cd "$work/ws" && bash "$here/remote.sh" --harness vim) >/dev/null 2>&1; then fail 'an unknown harness was accepted'; fi

# the box takes the provider and model of an OpenCode caller; a new provider or model is a switch, the same one a sync
export FAKE_BOX_HARNESS=opencode
# (the Google provider stays on OpenCode only with --harness opencode)
OPENCODE_SESSION_ID=ses_caller FAKE_SESSION_PROVIDER=google-ai-plan run_remote --harness opencode
case "$(box_args)" in "switch example "*" opencode old-main google-ai-plan google-ai-plan/m#high ") ;; *) fail "a Google caller did not switch an OpenAI box: $(box_args)" ;; esac
FAKE_BOX_PROVIDER=google-ai-plan FAKE_BOX_MODEL=google-ai-plan/m#high OPENCODE_SESSION_ID=ses_caller FAKE_SESSION_PROVIDER=google-ai-plan run_remote --harness opencode
case "$(box_args)" in "sync example "*" opencode old-main google-ai-plan google-ai-plan/m#high ") ;; *) fail "the same provider and model is not a sync: $(box_args)" ;; esac
FAKE_BOX_PROVIDER=google-ai-plan FAKE_BOX_MODEL=google-ai-plan/other#high OPENCODE_SESSION_ID=ses_caller FAKE_SESSION_PROVIDER=google-ai-plan run_remote --harness opencode
case "$(box_args)" in "switch example "*" opencode old-main google-ai-plan google-ai-plan/m#high ") ;; *) fail "a new model on the same provider did not switch: $(box_args)" ;; esac
FAKE_BOX_PROVIDER=google-ai-plan FAKE_BOX_MODEL=google-ai-plan/m#high OPENCODE_SESSION_ID=ses_caller FAKE_SESSION_PROVIDER=openai run_remote
case "$(box_args)" in "switch example "*" opencode old-main openai openai/m#high ") ;; *) fail "an OpenAI caller did not switch a Google box: $(box_args)" ;; esac
FAKE_BOX_MODEL=openai/m#high OPENCODE_SESSION_ID=ses_caller FAKE_SESSION_PROVIDER=openai run_remote
case "$(box_args)" in "sync example "*" opencode old-main openai openai/m#high ") ;; *) fail "an OpenAI caller switched a box with the same model: $(box_args)" ;; esac
FAKE_BOX_PROVIDER=google-ai-plan FAKE_BOX_MODEL=google-ai-plan/m#high run_remote
case "$(box_args)" in "sync example "*" opencode old-main '' '' ") ;; *) fail "a caller outside OpenCode changed the provider of the box: $(box_args)" ;; esac
FAKE_BOX_PROVIDER= OPENCODE_SESSION_ID=ses_caller FAKE_SESSION_PROVIDER=openai run_remote
case "$(box_args)" in "switch example "*" opencode old-main openai openai/m#high ") ;; *) fail "an empty box record was read as openai: $(box_args)" ;; esac
FAKE_BOX_PROVIDER=google-ai-plan OPENCODE_SESSION_ID=ses_caller FAKE_SESSION_PROVIDER= FAKE_AGENT_PROVIDER=openai run_remote
case "$(box_args)" in "switch example "*" opencode old-main openai openai/m ") ;; *) fail "an OpenAI caller with no stored model did not switch a Google box: $(box_args)" ;; esac
if (cd "$work/ws" && OPENCODE_SESSION_ID=ses_other bash "$here/remote.sh") >/dev/null 2>&1; then fail 'an OpenCode caller whose provider is unknown went on'; fi
echo 'the box takes the provider and model of an OpenCode caller: PASS'

# the Google provider runs on Antigravity: a Google caller that does not ask for OpenCode gets an Antigravity box,
# with the skill links, the Antigravity installer and its CLI script, and no OpenCode or Claude Code files
OPENCODE_SESSION_ID=ses_caller FAKE_SESSION_PROVIDER=google-ai-plan run_remote
case "$(box_args)" in "switch example "*" antigravity old-main '' '' ") ;; *) fail "a Google caller did not get Antigravity: $(box_args)" ;; esac
grep -q '^harness: "antigravity"$' "$work/ws/.workspace/autopilot/remote.yaml" || fail 'the switch did not record Antigravity'
grep -q '/harness/antigravity/install.sh$' "$payload/manifest" || fail 'the Antigravity installer is not in the manifest'
grep -q '^ensure_agy	.*/skills/antigravity/scripts/ensure-agy.sh$' "$payload/manifest" || fail 'the agy CLI script is not in the manifest'
! grep -qE '/harness/(opencode|claude-code)/install.sh|^(command|link|market|plugin)	' "$payload/manifest" || fail 'the Antigravity manifest holds files of another harness'
[ ! -e "$payload/home/.config/opencode" ] && [ ! -e "$payload/home/.claude" ] || fail 'the Antigravity box got harness files'
tar -tf "$payload/copies.tar" | grep -q 'example/one/SKILL.md' || fail 'the skills of ~/.agents/skills did not go to the box'
grep -q antigravity "$work/remote-command" || fail 'the box session does not start Antigravity'
echo 'a Google caller gets Antigravity: PASS'

# a box on Antigravity stays there for another caller; --harness moves it
export FAKE_BOX_HARNESS=antigravity
run_remote
case "$(box_args)" in "sync example "*" antigravity old-main '' '' ") ;; *) fail "a box on Antigravity left it: $(box_args)" ;; esac
OPENCODE_SESSION_ID=ses_caller FAKE_SESSION_PROVIDER=openai run_remote
case "$(box_args)" in "sync example "*" antigravity old-main '' '' ") ;; *) fail "an OpenCode caller moved a box on Antigravity: $(box_args)" ;; esac
run_remote --harness claude
case "$(box_args)" in "switch example "*" claude old-main '' '' ") ;; *) fail "--harness claude did not move a box on Antigravity: $(box_args)" ;; esac
echo 'a box on Antigravity keeps it: PASS'

# an agy caller gets an Antigravity box; --harness antigravity asks for one from any caller
rm -f "$work/ws/.workspace/autopilot/remote.yaml"
export FAKE_BOX_HARNESS=claude
echo '{"result":{"tree":{"workspaces":[{"sessions":[{"id":"caller","foreground":["/usr/local/bin/agy"]}]}]}}}' > "$work/tree.json"
run_remote
case "$(box_args)" in "switch example "*" antigravity old-main '' '' ") ;; *) fail "an agy caller did not get Antigravity: $(box_args)" ;; esac
rm -f "$work/ws/.workspace/autopilot/remote.yaml"
echo '{"result":{"tree":{"workspaces":[{"sessions":[{"id":"caller","foreground":["claude"]}]}]}}}' > "$work/tree.json"
run_remote --harness antigravity
case "$(box_args)" in "switch example "*" antigravity old-main '' '' ") ;; *) fail "--harness antigravity was not taken: $(box_args)" ;; esac
echo 'an agy caller and --harness antigravity get Antigravity: PASS'
