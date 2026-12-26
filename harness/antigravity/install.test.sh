#!/bin/sh
# Hermetic checks for harness/antigravity/install.sh and hook.py: a private HOME
# and AGY_HOME, no network, no real agy (the installer runs with --no-cli).
set -u
HERE="$(cd "$(dirname "$0")" && pwd -P)"
REPO="$(cd "$HERE/../.." && pwd -P)"
INSTALL="$HERE/install.sh"
HOOK="$HERE/hook.py"
STATUS="$HERE/statusline.py"
pass=0 fail=0
ok()  { pass=$((pass+1)); echo "  ok   $1"; }
bad() { fail=$((fail+1)); echo "  FAIL $1${2:+ — $2}"; }
jget() { python3 -c "import json,sys; d=json.load(open(sys.argv[1])); print(eval(sys.argv[2]))" "$@"; }

T="$(cd "$(mktemp -d "${TMPDIR:-/tmp}/agy-install-test.XXXXXX")" && pwd -P)"
trap 'rm -rf "$T"' EXIT
export HOME="$T/home" AGY_HOME="$T/home/.gemini"
mkdir -p "$HOME"
NS="$(python3 -c "import json;print(json.load(open('$REPO/.claude-plugin/marketplace.json'))['name'])")"
CFG="$AGY_HOME/config"
SET="$AGY_HOME/antigravity-cli/settings.json"
run() { sh "$INSTALL" --no-cli "$@" > "$T/out" 2>&1; }

echo "install.sh"

# 1. fresh install
run; rc=$?
[ $rc -eq 0 ] && ok "fresh install exits 0" || bad "fresh install" "$(cat "$T/out")"
[ "$(jget "$CFG/skills.json" "d['entries'][0]['path']")" = "$REPO/skills" ] \
  && ok "skills.json lists this repository's skills/ first" || bad "skills.json first entry"
[ "$(jget "$CFG/skills.json" "d['entries'][-1]['path']")" = "$AGY_HOME/$NS-commands" ] \
  && ok "skills.json lists the generated commands" || bad "commands entry"
[ "$(jget "$CFG/hooks.json" "sorted(d)")" = "['$NS']" ] \
  && ok "hooks.json holds one named hook" || bad "hooks.json names" "$(cat "$CFG/hooks.json")"
[ "$(jget "$CFG/hooks.json" "sorted(d['$NS'])")" = "['PostToolUse', 'PreInvocation', 'PreToolUse', 'SessionStart', 'Stop']" ] \
  && ok "the hook covers the five events" || bad "hook events"
grep -q 'hook.py.* pre-invocation' "$CFG/hooks.json" && [ "$(jget "$CFG/hooks.json" "d['$NS']['PreToolUse'][0]['matcher']")" = "*" ] \
  && ok "PreInvocation runs hook.py; PreToolUse matches every tool" || bad "hook commands"
want="$(find "$REPO/agents" -name '*.md' | wc -l | tr -d ' ')"; got="$(ls "$CFG/agents" | wc -l | tr -d ' ')"
[ "$want" = "$got" ] && ok "one subagent per agents/*.md ($got)" || bad "subagent count" "want $want got $got"
grep -q '^subagent: true' "$CFG/agents/quality.md" && grep -q '^mainAgent: false' "$CFG/agents/quality.md" \
  && grep -q '^tools: \[' "$CFG/agents/quality.md" && ok "subagent frontmatter has subagent, mainAgent, tools" || bad "subagent frontmatter"
# prevents subagent startup crashes from unregistered or retired agy tool names such as call_mcp_tool
python3 - "$CFG/agents" <<'PY' \
  && ok "subagent frontmatter tools match agy 1.5 registry" || bad "subagent frontmatter tools"
import pathlib, re, sys
valid = {"read_file", "write_file", "edit_file", "run_command", "manage_task", "search_web", "send_message"}
required = {"read_file", "write_file", "edit_file", "run_command", "manage_task", "send_message"}
files = sorted(pathlib.Path(sys.argv[1]).glob("*.md"))
assert files, "no generated agents"
for path in files:
    head = path.read_text().split("---", 2)[1]
    m = re.search(r"^tools:\s*\[([^\]]*)\]\s*$", head, re.M)
    assert m, f"{path.name}: missing tools line"
    tools = [t.strip() for t in m.group(1).split(",") if t.strip()]
    bad = [t for t in tools if t not in valid]
    missing = sorted(required - set(tools))
    if bad or missing:
        print(f"{path.name}: invalid={bad} missing={missing}", file=sys.stderr)
        sys.exit(1)
PY
grep -q '^effort:' "$CFG/agents/quality.md" && bad "drops keys agy does not know" || ok "drops keys agy does not know"
want="$(ls "$REPO"/commands/*.md | wc -l | tr -d ' ')"; got="$(ls "$AGY_HOME/$NS-commands" | wc -l | tr -d ' ')"
[ "$want" = "$got" ] && ok "one command skill per commands/*.md ($got)" || bad "command count" "want $want got $got"
grep -q '^name: task$' "$AGY_HOME/$NS-commands/task/SKILL.md" && ! grep -q '\$ARGUMENTS' "$AGY_HOME/$NS-commands/task/SKILL.md" \
  && ok "command skill is named after the file and has no \$ARGUMENTS" || bad "command skill shape"
[ "$(readlink "$AGY_HOME/GEMINI.md")" = "$REPO/instructions/AGENTS.md" ] && ok "GEMINI.md -> instructions/AGENTS.md" || bad "GEMINI.md link"
[ "$(jget "$SET" "d['statusLine']['type']")" = "command" ] && jget "$SET" "d['statusLine']['command']" | grep -q "statusline.py" \
  && ok "settings.json sets statusLine to statusline.py" || bad "settings.json statusLine" "$(cat "$SET" 2>/dev/null)"

# 2. idempotent
cp "$CFG/skills.json" "$T/s1"; cp "$CFG/hooks.json" "$T/h1"; cp "$SET" "$T/set1"; run
cmp -s "$CFG/skills.json" "$T/s1" && cmp -s "$CFG/hooks.json" "$T/h1" && cmp -s "$SET" "$T/set1" && ok "a second run changes nothing" || bad "idempotent"

# 3. the user's own entries, hooks, settings and agents survive
python3 - "$CFG" "$SET" <<'PY'
import json, sys
c, st = sys.argv[1], sys.argv[2]
s = json.load(open(c + "/skills.json")); s["entries"].insert(0, {"path": "/opt/mine"}); json.dump(s, open(c + "/skills.json", "w"))
h = json.load(open(c + "/hooks.json")); h["my-lint"] = {"PostToolUse": []}; json.dump(h, open(c + "/hooks.json", "w"))
cfg = json.load(open(st)); cfg["colorScheme"] = "tokyo night"; cfg["statusLine"] = {"type": "command", "command": "~/old.sh"}; json.dump(cfg, open(st, "w"))
open(c + "/agents/mine.md", "w").write("---\nname: mine\ndescription: x\n---\nbody\n")
PY
run
jget "$CFG/skills.json" "[e['path'] for e in d['entries']]" | grep -q "/opt/mine" && ok "keeps the user's skills.json entry" || bad "user skills entry"
jget "$CFG/hooks.json" "sorted(d)" | grep -q "my-lint" && ok "keeps the user's hook" || bad "user hook"
[ "$(jget "$SET" "d.get('colorScheme')")" = "tokyo night" ] && jget "$SET" "d['statusLine']['command']" | grep -q "statusline.py" \
  && ok "keeps user settings.json keys and updates statusLine" || bad "user settings.json"
[ -f "$CFG/agents/mine.md" ] && ok "keeps the user's own subagent" || bad "user agent"
[ -f "$CFG/skills.json.bak" ] && [ -f "$CFG/hooks.json.bak" ] && [ -f "$SET.bak" ] && ok "backs up skills.json, hooks.json and settings.json" || bad "backups"

# 4. a moved clone leaves no stale entry; stale generated files go
python3 - "$CFG" "$NS" <<'PY'
import json, sys
c, ns = sys.argv[1], sys.argv[2]
st = json.load(open(f"{c}/.{ns}-install.json")); st["skills_entries"].append("/old/clone/skills"); json.dump(st, open(f"{c}/.{ns}-install.json", "w"))
s = json.load(open(c + "/skills.json")); s["entries"].append({"path": "/old/clone/skills"}); json.dump(s, open(c + "/skills.json", "w"))
PY
cp "$CFG/agents/quality.md" "$CFG/agents/gone.md"; mkdir -p "$AGY_HOME/$NS-commands/gone"; cp "$AGY_HOME/$NS-commands/task/SKILL.md" "$AGY_HOME/$NS-commands/gone/SKILL.md"
run
jget "$CFG/skills.json" "[e['path'] for e in d['entries']]" | grep -q "/old/clone" && bad "drops the old clone's entry" || ok "drops the old clone's entry"
[ ! -e "$CFG/agents/gone.md" ] && ok "removes a stale generated subagent" || bad "stale subagent"
[ ! -e "$AGY_HOME/$NS-commands/gone" ] && ok "removes a stale generated command" || bad "stale command"

# 5. namespace folders linked in ~/.agents/skills are registered; another clone of this namespace is not
mkdir -p "$T/ws/skills/thing" "$T/clone/skills/x" "$T/clone/.claude-plugin" "$HOME/.agents/skills"
printf -- '---\nname: acme-thing\ndescription: x\n---\n' > "$T/ws/skills/thing/SKILL.md"
printf -- '---\nname: x\ndescription: x\n---\n' > "$T/clone/skills/x/SKILL.md"
printf '{"name":"%s"}' "$NS" > "$T/clone/.claude-plugin/marketplace.json"
ln -s "$T/ws/skills" "$HOME/.agents/skills/acme"; ln -s "$T/clone/skills" "$HOME/.agents/skills/$NS"
run
paths="$(jget "$CFG/skills.json" "[e['path'] for e in d['entries']]")"
echo "$paths" | grep -q "$(cd "$T/ws/skills" && pwd -P)" && ok "registers a linked workspace namespace by its real path" || bad "workspace namespace" "$paths"
mkdir -p "$T/ws/commands"
printf -- '---\ndescription: Acme commands\ndisable-model-invocation: true\n---\nRun acme: $ARGUMENTS\n' > "$T/ws/commands/acme.md"
printf -- '---\ndescription: acme task\n---\nacme task body\n' > "$T/ws/commands/task.md"
run
A="$AGY_HOME/$NS-commands/acme/SKILL.md"
[ -f "$A" ] && grep -q '^name: acme$' "$A" && grep -q "everything the user typed after \`/acme\`" "$A" && ! grep -q 'ARGUMENTS' "$A" \
  && ok "generates a linked namespace's own commands (/acme)" || bad "namespace command" "$(cat "$A" 2>/dev/null)"
grep -q "acme task body" "$AGY_HOME/$NS-commands/task/SKILL.md" && bad "a namespace command never replaces this repository's" || ok "a namespace command never replaces this repository's"
echo "$paths" | grep -q "$(cd "$T/clone/skills" && pwd -P)" && bad "skips another clone of $NS" || ok "skips another clone of $NS"

# 6. a hand-written GEMINI.md is kept as .bak
rm "$AGY_HOME/GEMINI.md"; echo mine > "$AGY_HOME/GEMINI.md"; run
[ "$(cat "$AGY_HOME/GEMINI.md.bak")" = mine ] && [ -L "$AGY_HOME/GEMINI.md" ] && ok "keeps a hand-written GEMINI.md as GEMINI.md.bak" || bad "GEMINI.md backup"

# 7. --dry-run writes nothing; broken JSON is refused
rm -rf "$AGY_HOME"; sh "$INSTALL" --no-cli --dry-run > "$T/out" 2>&1; rc=$?
[ $rc -eq 0 ] && [ ! -e "$AGY_HOME" ] && grep -q '"hooks.json"' "$T/out" && grep -q '"settings.json.statusLine"' "$T/out" && ok "--dry-run prints the plan and writes nothing" || bad "--dry-run" "rc=$rc"
mkdir -p "$CFG"; echo '{broken' > "$CFG/hooks.json"; run; rc=$?
[ $rc -ne 0 ] && [ "$(cat "$CFG/hooks.json")" = '{broken' ] && ok "refuses an unparseable hooks.json" || bad "broken hooks.json" "rc=$rc"
rm -f "$CFG/hooks.json"; mkdir -p "$AGY_HOME/antigravity-cli"; echo '{broken' > "$SET"; run; rc=$?
[ $rc -ne 0 ] && [ "$(cat "$SET")" = '{broken' ] && ok "refuses an unparseable settings.json" || bad "broken settings.json" "rc=$rc"
sh "$INSTALL" --bogus >/dev/null 2>&1; [ $? -eq 2 ] && ok "unknown argument exits 2" || bad "unknown argument"

echo "hook.py"
H() { python3 -I "$HOOK" "$@"; }

# 8. router: injects at the start of a user turn only; output parses as the strict schema
echo '{"invocationNum":0,"lastUserInput":"hi","conversationId":"c1","rootConversationId":"c1"}' | H pre-invocation > "$T/h"
jget "$T/h" "d['injectSteps'][0]['systemMessage']['systemMessage']" > "$T/msg" \
  && grep -q "name: $NS-router" "$T/msg" && grep -q "Runtime: Antigravity" "$T/msg" && grep -q "QUOTE THE QUESTION" "$T/msg" \
  && ok "turn start injects router, runtime file and quote rule" || bad "router injection"
[ "$(echo '{"invocationNum":3,"conversationId":"c1"}' | H pre-invocation)" = "{}" ] && ok "later model calls inject nothing" || bad "invocationNum>0"
[ "$(echo '{"invocationNum":0,"conversationId":"sub","rootConversationId":"c1"}' | H pre-invocation)" = "{}" ] && ok "a subagent gets no router" || bad "subagent router"
echo '{"invocationNum":0,"lastUserInput":"Task: your context was cleared on purpose"}' | H pre-invocation > "$T/h"
jget "$T/h" "d['injectSteps'][0]['systemMessage']['systemMessage']" > "$T/msg"
grep -q "TASK FRESH START" "$T/msg" && ! grep -q "name: $NS-router" "$T/msg" && ok "a task fresh start skips the router" || bad "fresh start"

# 8b. workspace router: the agterm workspace, else the routes file; full once per segment, then a reminder
mkdir -p "$T/ws/skills/router" "$T/stub"
printf -- '---\nname: acme-router\ndescription: x\n---\nacme rules\n' > "$T/ws/skills/router/SKILL.md"
printf '[{"cwd":"/acme","skill":"acme-acme"},{"cwd":"/acme/deep","skill":"%s-programming-go"}]' "$NS" > "$HOME/.agents/sadensmol-router-routes.json"
printf '#!/bin/sh\nprintf %s "$STUB_WS"\n' "'{\"result\":{\"tree\":{\"workspaces\":[{\"id\":\"W1\",\"name\":\"%s\"}]}}}'" > "$T/stub/agtermctl"; chmod +x "$T/stub/agtermctl"
turn() { printf '{"invocationNum":0,"lastUserInput":"hi","conversationId":"%s","rootConversationId":"%s","cwd":"%s","transcriptPath":"%s"}' "$1" "$1" "$2" "${3:-}"; }
HN() { (unset AGTERM_WORKSPACE_ID; H "$@"); }
msg() { jget "$T/h" "d.get('injectSteps',[{}])[0].get('systemMessage',{}).get('systemMessage','')" > "$T/msg"; }
turn w1 "$T/x/acme/deep/y" | HN pre-invocation > "$T/h"; msg
grep -q "name: acme-router" "$T/msg" && grep -q "acme-router rules are reproduced IN FULL" "$T/msg" && grep -q "name: $NS-router" "$T/msg" \
  && ok "a routed cwd gets its workspace router in full, beside the base router" || bad "workspace router" "$(head -c 300 "$T/msg")"
printf '%s\n' '{"type":"SYSTEM_MESSAGE","step_index":1,"content":"x acme-router rules are reproduced IN FULL x"}' > "$T/wtr.jsonl"
turn w2 "$T/x/acme/y" "$T/wtr.jsonl" | HN pre-invocation > "$T/h"; msg
grep -q "WORKSPACE: the acme-router rules are in context" "$T/msg" && ! grep -q "name: acme-router" "$T/msg" \
  && ok "…and a reminder while the segment holds it" || bad "workspace reminder" "$(head -c 300 "$T/msg")"
printf '%s\n' '{"type":"CHECKPOINT","step_index":2,"content":"summary"}' >> "$T/wtr.jsonl"
turn w3 "$T/x/acme/y" "$T/wtr.jsonl" | HN pre-invocation > "$T/h"; msg
grep -q "name: acme-router" "$T/msg" && ok "…and in full again after a compaction" || bad "workspace router after checkpoint"
turn w6 "$T/x/acme/.autopilot-runs/ABC-1" | HN pre-invocation > "$T/h"; msg
grep -q "AUTOPILOT RUN: no routing pass" "$T/msg" && ! grep -q "name: $NS-router" "$T/msg" && ! grep -q "name: acme-router" "$T/msg" \
  && grep -q "Runtime: Antigravity" "$T/msg" && grep -q "QUOTE THE QUESTION" "$T/msg" \
  && ok "a run worktree gets no router, only the run line, runtime file and quote rule" || bad "run worktree router" "$(head -c 300 "$T/msg")"
turn w4 "$T/x/other" | HN pre-invocation > "$T/h"; msg
grep -q "acme" "$T/msg" && bad "an unrouted cwd gets no workspace router" || ok "an unrouted cwd gets no workspace router"
turn w5 "$T/x/acme/y" | AGTERM_WORKSPACE_ID=W1 STUB_WS=other PATH="$T/stub:$PATH" H pre-invocation > "$T/h"; msg
grep -q "acme" "$T/msg" && bad "another agterm workspace stays silent in a routed cwd" || ok "another agterm workspace stays silent in a routed cwd"
turn w6 "$T/x/other" | AGTERM_WORKSPACE_ID=W1 STUB_WS=acme PATH="$T/stub:$PATH" H pre-invocation > "$T/h"; msg
grep -q "detected: agterm workspace \`acme\`" "$T/msg" && grep -q "name: acme-router" "$T/msg" \
  && ok "the agterm workspace decides, whatever the cwd" || bad "agterm workspace router" "$(head -c 300 "$T/msg")"
rm -f "$HOME/.agents/sadensmol-router-routes.json"

# 8c. decisions: the first model call after a CHECKPOINT gets the task's decisions log back
DB="$T/dec/.worktrees/b1"; mkdir -p "$DB"; printf -- '- decided: keep the cache\n' > "$DB/.task-user-decisions.md"
mid() { printf '{"invocationNum":2,"conversationId":"d1","rootConversationId":"d1","cwd":"%s","transcriptPath":"%s"}' "$DB" "$T/dtr.jsonl"; }
printf '%s\n' '{"type":"USER_INPUT","step_index":1,"content":"go"}' > "$T/dtr.jsonl"
[ "$(mid | H pre-invocation)" = "{}" ] && ok "no compaction: no decisions" || bad "decisions without compaction"
printf '%s\n' '{"type":"CHECKPOINT","step_index":2,"content":"summary"}' >> "$T/dtr.jsonl"
mid | H pre-invocation > "$T/h"; msg
grep -q "keep the cache" "$T/msg" && grep -q "logged decisions" "$T/msg" && ok "after a compaction, mid-turn: the decisions log is back" || bad "decisions after compaction" "$(cat "$T/h")"
printf '%s\n' '{"type":"SYSTEM_MESSAGE","step_index":3,"content":"These are the user'"'"'s logged decisions for this task (x)"}' >> "$T/dtr.jsonl"
[ "$(mid | H pre-invocation)" = "{}" ] && ok "…once per compaction" || bad "decisions repeated"
out="$(echo 'not json' | H pre-invocation)"; printf '%s' "$out" | python3 -c 'import json,sys;json.load(sys.stdin)' && ok "malformed input still prints valid JSON" || bad "malformed input"
[ "$(echo '{}' | H nope)" = "{}" ] && ok "unknown mode prints {}" || bad "unknown mode"

# 9. secret scan: only a git commit is scanned; a staged finding denies it
G="$T/git"; mkdir -p "$G"; (cd "$G" && git init -q && git config user.email t@example.com && git config user.name t)
printf 'path = "/ho%s/alice/notes"\n' me > "$G/leak.txt"; (cd "$G" && git add leak.txt)
payload() { printf '{"toolCall":{"name":"run_command","args":{"CommandLine":"%s"}},"cwd":"%s"}' "$1" "$G"; }
[ "$(payload 'ls -la' | H pre-tool)" = "{}" ] && ok "a non-commit command is allowed" || bad "non-commit"
payload 'git commit -m x' | H pre-tool > "$T/h"
[ "$(jget "$T/h" "d.get('decision')")" = deny ] && ok "a commit with a staged finding is denied" || bad "commit deny" "$(cat "$T/h")"
(cd "$G" && git reset -q && printf 'clean\n' > ok.txt && git add ok.txt)
[ "$(payload 'git commit -m x' | H pre-tool)" = "{}" ] && ok "a clean commit is allowed" || bad "clean commit"
payload 'opencode debug config' | H pre-tool > "$T/h"
[ "$(jget "$T/h" "d.get('decision')")" = deny ] && ok "a secret-bearing config dump is denied" || bad "config dump deny" "$(cat "$T/h")"
# autopilot-ask-guard: ask_question inside an autopilot run worktree is denied, elsewhere allowed
AR="$T/repo/.autopilot-runs/abc-1"; mkdir -p "$AR"
printf '{"toolCall":{"name":"ask_question","args":{}},"cwd":"%s"}' "$AR" | H pre-tool > "$T/h"
[ "$(jget "$T/h" "d.get('decision')")" = deny ] && grep -q "never ask the owner here" "$T/h" \
  && ok "ask_question in an autopilot run is denied" || bad "autopilot ask deny" "$(cat "$T/h")"
[ "$(printf '{"toolCall":{"name":"ask_question","args":{}},"cwd":"%s"}' "$G" | H pre-tool)" = "{}" ] \
  && ok "…and allowed outside a run" || bad "ask_question outside a run"
# guard-approval: a write to the scan's allow file needs an answered ask_question this turn
TR="$T/agy-turn.jsonl"
allow_write() { printf '{"toolCall":{"name":"write_file","args":{"Path":"%s/.secret-scan-allow"}},"cwd":"%s","transcriptPath":"%s"}' "$G" "$G" "$TR"; }
printf '%s\n' '{"type":"USER_INPUT","step_index":1,"content":"fix the scan"}' > "$TR"
allow_write | H pre-tool > "$T/h"
[ "$(jget "$T/h" "d.get('decision')")" = deny ] && grep -q "guard skip" "$T/h" \
  && ok "an allow-file write with no answer this turn is denied" || bad "allow-file deny" "$(cat "$T/h")"
printf '%s\n' '{"type":"PLANNER_RESPONSE","step_index":2,"tool_calls":[{"name":"ask_question","args":{}}]}' \
  '{"type":"GENERIC","step_index":3,"status":"DONE","content":"yes"}' >> "$TR"
[ "$(allow_write | H pre-tool)" = "{}" ] && ok "…and allowed after an answered ask_question" || bad "allow-file after answer"
printf '%s\n' '{"type":"USER_INPUT","step_index":4,"content":"thanks"}' >> "$TR"
allow_write | H pre-tool > "$T/h"
[ "$(jget "$T/h" "d.get('decision')")" = deny ] && ok "…but an answer from an earlier turn does not count" || bad "stale answer" "$(cat "$T/h")"

# 10. AGY_SESSION_FILE keeps the main conversation id, never a subagent's
SF="$T/sess/agy.session"
echo '{"conversationId":"c1","rootConversationId":"c1"}' | AGY_SESSION_FILE="$SF" H session-start >/dev/null
[ "$(cat "$SF")" = c1 ] && ok "SessionStart writes the conversation id" || bad "session file write"
echo '{"invocationNum":1,"conversationId":"sub","rootConversationId":"c1"}' | AGY_SESSION_FILE="$SF" H pre-invocation >/dev/null
[ "$(cat "$SF")" = c1 ] && ok "a subagent does not overwrite it" || bad "subagent overwrite"

# 11. pair mode: the pair.py hooks run with Claude Code payloads; their answers become agy answers
FP="$T/pair.py"; PB="$T/pairbase"; mkdir -p "$PB"
cat > "$FP" <<'PYEOF'
import json, sys
cmd, role = sys.argv[1], sys.argv[sys.argv.index("--role") + 1]
p = json.load(sys.stdin)
open(sys.argv[sys.argv.index("--base") + 1] + "/calls", "a").write(json.dumps([cmd, role, p]) + "\n")
if cmd == "user-prompt":
    print("PAIR NOTE for " + p["prompt"])
elif cmd == "edit-guard" and p["tool_input"]["file_path"].endswith("locked.txt"):
    print(json.dumps({"hookSpecificOutput": {"hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": "thread open"}}))
elif cmd == "guard" and p["hook_event_name"] == "Stop" and not p.get("stop_hook_active"):
    print(json.dumps({"decision": "block", "reason": "WAITER DOWN"}))
elif cmd == "guard" and p["hook_event_name"] == "PostToolUse":
    print(json.dumps({"hookSpecificOutput": {"hookEventName": "PostToolUse", "additionalContext": "LANDED NOTE"}}))
elif cmd == "session-start":
    print("RESUMED AFTER CLEAR")
PYEOF
PE() { AGY_HOOK_PAIR_PY="$FP" PAIR_BASE="$PB" PAIR_ROLE="${ROLE:-writer}" AGY_SESSION_FILE="$T/pair.session" H "$@"; }
echo '{"invocationNum":0,"lastUserInput":"do it","conversationId":"p1","rootConversationId":"p1","cwd":"'"$PB"'"}' | PE pre-invocation > "$T/h"
jget "$T/h" "d['injectSteps'][0]['systemMessage']['systemMessage']" | grep -q "PAIR NOTE for do it" && ok "user-prompt output reaches the model" || bad "pair user-prompt"
grep -q '"user-prompt", "writer", {"session_id": "p1"' "$PB/calls" && ok "user-prompt gets a Claude Code payload" || bad "user-prompt payload" "$(cat "$PB/calls")"
echo '{"conversationId":"p1","rootConversationId":"p1","transcriptPath":"/t/transcript_full.jsonl"}' | PE stop >/dev/null
grep -q '"Stop".*"transcript_path": "/t/transcript_full.jsonl"' "$PB/calls" && ok "Stop passes agy's transcript path" || bad "stop transcript_path" "$(tail -1 "$PB/calls")"
echo '{"toolCall":{"name":"edit_file","args":{"Path":"'"$PB"'/locked.txt"}},"conversationId":"p1","rootConversationId":"p1"}' | PE pre-tool > "$T/h"
[ "$(jget "$T/h" "d.get('decision')")" = deny ] && ok "edit-guard deny becomes an agy deny" || bad "edit-guard" "$(cat "$T/h")"
[ "$(echo '{"toolCall":{"name":"edit_file","args":{"Path":"'"$PB"'/free.txt"}},"conversationId":"p1"}' | PE pre-tool)" = "{}" ] && ok "a free file is not blocked" || bad "free file"
[ "$(echo '{"toolCall":{"name":"edit_file","args":{"Path":"'"$PB"'/locked.txt"}},"conversationId":"p1"}' | ROLE=reviewer PE pre-tool)" = "{}" ] && ok "the reviewer has no edit guard" || bad "reviewer edit guard"
echo '{"toolCall":{"name":"run_command","args":{"CommandLine":"ls"}},"conversationId":"p1","rootConversationId":"p1"}' | PE post-tool >/dev/null
echo '{"invocationNum":2,"conversationId":"p1","rootConversationId":"p1"}' | PE pre-invocation > "$T/h"
jget "$T/h" "d['injectSteps'][0]['systemMessage']['systemMessage']" | grep -q "LANDED NOTE" && ok "a PostToolUse note goes out with the next model call" || bad "post-tool note" "$(cat "$T/h")"
[ "$(echo '{"invocationNum":3,"conversationId":"p1","rootConversationId":"p1"}' | PE pre-invocation)" = "{}" ] && ok "a note goes out once" || bad "note once"
echo '{"conversationId":"p1","rootConversationId":"p1","continuationActive":false}' | PE stop > "$T/h"
[ "$(jget "$T/h" "d.get('decision')")" = continue ] && grep -q "WAITER DOWN" "$T/h" && ok "a guard block on Stop keeps the agent going" || bad "stop block" "$(cat "$T/h")"
[ "$(echo '{"conversationId":"p1","rootConversationId":"p1","continuationActive":true}' | PE stop)" = "{}" ] && ok "never blocks twice in one turn" || bad "stop loop"
rm -f "$T/pair.session"
echo '{"conversationId":"p1","rootConversationId":"p1"}' | PE session-start > "$T/h"
[ "$(cat "$T/h")" = "{}" ] && ok "the first SessionStart is no /clear" || bad "first session start"
echo '{"conversationId":"p2","rootConversationId":"p2"}' | PE session-start > "$T/h"
grep -q "RESUMED AFTER CLEAR" "$T/h" && ok "a new conversation in the same pane runs session-start" || bad "clear session start" "$(cat "$T/h")"
# a background task's wake-up is a new turn with the old input and no new USER_INPUT step
TR="$T/transcript.jsonl"; printf '{"step_index":0,"type":"USER_INPUT"}\n' > "$TR"
turn() { printf '{"invocationNum":0,"lastUserInput":"go","conversationId":"w1","rootConversationId":"w1","transcriptPath":"%s"}' "$TR" | PE pre-invocation; }
n0="$(grep -c '"user-prompt"' "$PB/calls")"
turn | grep -q "name: $NS-router" && ok "a user turn gets the router" || bad "user turn router"
printf '{"step_index":1,"type":"PLANNER_RESPONSE"}\n{"step_index":2,"type":"SYSTEM_MESSAGE"}\n' >> "$TR"
[ "$(turn)" = "{}" ] && ok "a background wake-up gets no router" || bad "wake-up router"
[ "$(grep -c '"user-prompt"' "$PB/calls")" = "$((n0 + 1))" ] && ok "a background wake-up is no user prompt for pair.py" || bad "wake-up user-prompt" "$(grep -c '"user-prompt"' "$PB/calls")"
printf '{"step_index":3,"type":"USER_INPUT"}\n' >> "$TR"
turn | grep -q "name: $NS-router" && ok "the next user input is a user turn again" || bad "next user turn"
# the router is injected once per conversation segment: a SYSTEM_MESSAGE carrying it means a reminder
printf '{"step_index":4,"type":"SYSTEM_MESSAGE","content":"The %s-router rules are reproduced IN FULL below"}\n{"step_index":5,"type":"USER_INPUT"}\n' "$NS" >> "$TR"
out="$(turn)"
printf '%s' "$out" | grep -q "ROUTER: the $NS-router rules" && ! printf '%s' "$out" | grep -q "name: $NS-router" \
  && printf '%s' "$out" | grep -q "QUOTE THE QUESTION" && ok "a router already in context gets a reminder" || bad "router reminder" "$out"
printf '{"step_index":6,"type":"CHECKPOINT","content":"# Resuming from a compaction"}\n{"step_index":7,"type":"USER_INPUT"}\n' >> "$TR"
turn | grep -q "name: $NS-router" && ok "after a compaction the router is injected again" || bad "router after compaction"

calls_before="$(wc -l < "$PB/calls")"
echo '{"invocationNum":0,"lastUserInput":"x","conversationId":"q"}' | AGY_HOOK_PAIR_PY="$FP" H pre-invocation >/dev/null
[ "$(wc -l < "$PB/calls")" = "$calls_before" ] && ok "no pair call without PAIR_BASE and PAIR_ROLE" || bad "pair without env"

# 12. task budget: budget.py check before every tool, budget.py prompt on a user turn
FB="$T/budget.py"; BC="$T/budget.calls"
cat > "$FB" <<'PYEOF'
import json, os, sys, time
req = json.load(sys.stdin)
open(os.environ["BUDGET_CALLS"], "a").write(json.dumps([sys.argv[1:], req]) + "\n")
open(os.environ["BUDGET_CALLS"] + ".isolated", "w").write(str(sys.flags.isolated))
time.sleep(float(os.environ.get("BUDGET_SLEEP", "0")))
print(os.environ.get("BUDGET_ANSWER", "{}"))
PYEOF
# TMPDIR: the hook keeps its handled user steps there
B() { TMPDIR="$T" AGY_HOOK_BUDGET_PY="$FB" BUDGET_CALLS="$BC" H "$@"; }
last() { tail -1 "$BC"; }
STOP='{"decision": "deny", "reason": "TASK BUDGET STOP (single): spent $61"}'
# a conversation that can belong to no task never starts budget.py (plugin/hooks/budget_gate.py)
echo '{"toolCall":{"name":"read_file","args":{}},"conversationId":"free","cwd":"/w"}' | BUDGET_ANSWER="$STOP" B pre-tool > "$T/h"
[ "$(cat "$T/h")" = "{}" ] && [ ! -e "$BC" ] && ok "no task: budget.py never starts" || bad "gate outside a task" "$(cat "$T/h")"
echo '{"toolCall":{"name":"read_file","args":{}},"conversationId":"free","cwd":"/t/.worktrees/x"}' | BUDGET_ANSWER="$STOP" B pre-tool > "$T/h"
[ "$(jget "$T/h" "d.get('decision')")" = deny ] && ok "a conversation in a task worktree is checked" || bad "gate in a worktree" "$(cat "$T/h")"
# the tests below run in /w: the machine index makes their conversations task sessions
mkdir -p "$HOME/.local/state/task-budget"
echo '{"b1":"/t","b2":"/t","b3":"/t","b4":"/t","b5":"/t","b6":"/t","b7":"/t","b8":"/t","sub":"/t","send":"/t"}' \
  > "$HOME/.local/state/task-budget/sessions.json"
echo '{"toolCall":{"name":"search_web","args":{"query":"x"}},"conversationId":"b1","rootConversationId":"b1","cwd":"/w"}' \
  | BUDGET_ANSWER="$STOP" B pre-tool > "$T/h"
[ "$(jget "$T/h" "d.get('decision')")" = deny ] && [ "$(jget "$T/h" "d.get('reason')")" = 'TASK BUDGET STOP (single): spent $61' ] \
  && ok "a budget deny stops a tool no other guard covers" || bad "budget deny" "$(cat "$T/h")"
[ "$(last)" = '[["check", "--harness", "antigravity"], {"session": "b1", "cwd": "/w", "start_cwd": "/w", "parent": null, "tool": "search_web", "command": null, "path": null}]' ] \
  && ok "check gets the conversation, cwd, start folder and tool name" || bad "check request" "$(last)"
[ "$(cat "$BC.isolated")" = 1 ] && ok "budget.py runs isolated" || bad "budget.py not isolated"
echo '{"toolCall":{"name":"run_command","args":{"CommandLine":"ls -la"}},"conversationId":"sub","rootConversationId":"b1"}' \
  | BUDGET_ANSWER='{"decision": "allow"}' B pre-tool > "$T/h"
[ "$(cat "$T/h")" = "{}" ] && [ "$(last | python3 -c 'import json,sys; r=json.load(sys.stdin)[1]; print(r["command"], r["parent"])')" = "ls -la b1" ] \
  && ok "an allow prints no decision; a subagent's check names its root as parent" || bad "allow and parent" "$(cat "$T/h") $(last)"
cwds=""
for run_in in sub/dir /t/.worktrees/x ""; do
  echo '{"toolCall":{"name":"run_command","args":{"CommandLine":"ls","Cwd":"'"$run_in"'"}},"conversationId":"b1","cwd":"/w"}' | B pre-tool >/dev/null
  cwds="$cwds $(last | python3 -c 'import json,sys; r=json.load(sys.stdin)[1]; print(r["cwd"] + ":" + r["start_cwd"])')"
done
[ "$cwds" = " /w/sub/dir:/w /t/.worktrees/x:/w /w:/w" ] && ok "check gets the folder a command runs in; the start folder stays" || bad "check cwd" "$cwds"
paths=""
for tool in edit_file write_to_file replace_file_content mcp_fs_write read_file; do
  echo '{"toolCall":{"name":"'"$tool"'","args":{"Path":"/w/.task-budget.json","TargetFile":"/w/.task-budget.json"}},"conversationId":"b1"}' | B pre-tool >/dev/null
  paths="$paths $(last | python3 -c 'import json,sys; print(json.load(sys.stdin)[1]["path"])')"
done
[ "$paths" = " /w/.task-budget.json /w/.task-budget.json /w/.task-budget.json /w/.task-budget.json None" ] \
  && ok "check gets the target of a file-writing tool only" || bad "check path" "$paths"
broken=""
for answer in 'not json' '{"decision": "deny"}' '[1]'; do
  [ "$(echo '{"toolCall":{"name":"read_file","args":{}},"conversationId":"b1"}' | BUDGET_ANSWER="$answer" B pre-tool)" = "{}" ] \
    || broken="$broken $answer"
done
[ -z "$broken" ] && ok "a broken budget answer allows" || bad "broken answer" "$broken"
start=$(date +%s)
out="$(echo '{"toolCall":{"name":"read_file","args":{}},"conversationId":"b1"}' | BUDGET_ANSWER="$STOP" BUDGET_SLEEP=8 B pre-tool)"
[ "$out" = "{}" ] && [ $(( $(date +%s) - start )) -lt 6 ] && ok "a slow budget check allows within its bound" || bad "slow check" "$out"
[ "$(echo '{"toolCall":{"name":"read_file","args":{}},"conversationId":"b1"}' | TMPDIR="$T" AGY_HOOK_BUDGET_PY="$T/none.py" H pre-tool)" = "{}" ] \
  && ok "no budget.py allows" || bad "missing budget.py"
# up <conversation> <prompt> [root]: the PreInvocation payload of a user turn, with its transcript
up() {
  printf '{"step_index":0,"type":"USER_INPUT"}\n' > "$T/tr-$1.jsonl"
  python3 -c 'import json, sys; c, text, root, tr = sys.argv[1:]; print(json.dumps({"invocationNum": 0, "lastUserInput": text, "conversationId": c, "rootConversationId": root or c, "cwd": "/w", "transcriptPath": tr}))' \
    "$1" "$2" "${3:-}" "$T/tr-$1.jsonl"
}
NOTE='{"context": "TASK BUDGET RAISED (single): new limit $80"}'
up b2 "task budget raise 50%" | BUDGET_ANSWER="$NOTE" B pre-invocation > "$T/h"
jget "$T/h" "d['injectSteps'][0]['systemMessage']['systemMessage']" | grep -q 'TASK BUDGET RAISED (single): new limit \$80' \
  && ok "the prompt note joins the injected text" || bad "prompt note" "$(cat "$T/h")"
[ "$(last)" = '[["prompt", "--harness", "antigravity"], {"session": "b2", "cwd": "/w", "start_cwd": "/w", "parent": null, "prompt": "task budget raise 50%", "interactive": true}]' ] \
  && ok "prompt gets the typed text as interactive" || bad "prompt request" "$(last)"
n="$(wc -l < "$BC")"
echo '{"invocationNum":2,"lastUserInput":"task budget raise 50%","conversationId":"b2","rootConversationId":"b2"}' | B pre-invocation >/dev/null
up sub "task budget raise 50%" b2 | B pre-invocation >/dev/null
TB="$T/budget-transcript.jsonl"; printf '{"step_index":0,"type":"USER_INPUT"}\n' > "$TB"
wake() { printf '{"invocationNum":0,"lastUserInput":"task budget raise 50%%","conversationId":"b3","rootConversationId":"b3","transcriptPath":"%s"}' "$TB" | B pre-invocation >/dev/null; }
wake; printf '{"step_index":1,"type":"SYSTEM_MESSAGE"}\n' >> "$TB"; wake
[ "$(wc -l < "$BC")" -eq "$((n + 1))" ] && ok "a later model call, a subagent and a background wake-up send no prompt" || bad "prompt only on a user turn" "$(tail -3 "$BC")"
# a headless `agy -p --conversation` run wrote the same step index as the typed turn after it
n="$(wc -l < "$BC")"
printf '{"step_index":4,"type":"USER_INPUT","created_at":"2026-12-20T10:00:00Z"}\n' > "$TB"; wake
printf '{"step_index":4,"type":"USER_INPUT","created_at":"2026-12-20T10:05:00Z"}\n' >> "$TB"; wake; wake
[ "$(wc -l < "$BC")" -eq "$((n + 2))" ] && ok "a typed turn at an index a headless run used still sends its prompt" || bad "same index" "$(tail -3 "$BC")"
n="$(wc -l < "$BC")"
echo '{"invocationNum":0,"lastUserInput":"task budget raise 50%","conversationId":"b7","rootConversationId":"b7"}' | B pre-invocation >/dev/null
printf '{"invocationNum":0,"lastUserInput":"task budget raise 50%%","conversationId":"b7","transcriptPath":"%s/gone.jsonl"}' "$T" | B pre-invocation >/dev/null
[ "$(wc -l < "$BC")" -eq "$n" ] && ok "a turn with no readable transcript sends no prompt" || bad "unreadable transcript" "$(last)"
interactive() { last | python3 -c 'import json,sys; print(json.load(sys.stdin)[1]["interactive"])'; }
up b4 "task budget raise 50% --- STANDING INSTRUCTIONS FROM THE LAUNCHER, NOT TYPED BY THE USER --- be brief" | B pre-invocation >/dev/null
[ "$(interactive)" = False ] && ok "a launcher's first prompt is not typed" || bad "launcher prompt" "$(last)"
# a stand-in agy process: the hook reads the flags of the process that runs it
printf '#!/bin/sh\nTMPDIR="%s" AGY_HOOK_BUDGET_PY="%s" BUDGET_CALLS="%s" python3 -I "%s" pre-invocation\nexit $?\n' "$T" "$FB" "$BC" "$HOOK" > "$T/agy"
up b5 "task budget raise 50%" | sh "$T/agy" --model m -p "task budget raise 50%" >/dev/null
[ "$(interactive)" = False ] && ok "a print-mode agy is not typed" || bad "print mode" "$(last)"
up b6 "task budget raise 50%" | sh "$T/agy" --model m -i "go on -p x" >/dev/null
[ "$(interactive)" = True ] && ok "a -p inside the first prompt of an interactive agy is typed" || bad "interactive -i" "$(last)"
# `sh -s acp` reads its script from stdin, so `acp` is its first word that is no flag, as in `agy acp`
up b8 "task budget raise 50%" > "$T/b8.json"
printf 'TMPDIR="%s" AGY_HOOK_BUDGET_PY="%s" BUDGET_CALLS="%s" python3 -I "%s" pre-invocation < "%s"\nexit $?\n' \
  "$T" "$FB" "$BC" "$HOOK" "$T/b8.json" | sh -s acp >/dev/null
[ "$(interactive)" = False ] && ok "an agy acp server is not typed" || bad "acp" "$(last)"

echo "statusline.py"
plain() { python3 -c "import re, sys; sys.stdout.write(re.sub(r'\x1b\[[0-9;]*m', '', sys.stdin.read()))"; }
SL() { TZ=UTC AGY_STATUSLINE_DEVICE="${AGY_STATUSLINE_DEVICE:-0}" python3 -I "$STATUS"; }

W="$T/wt"
mkdir -p "$W/.worktrees/pair/.pair" "$W/.worktrees/old/.pair" "$W/.worktrees/single/repo" "$W/.worktrees/none"
printf '{"stage":"impl","claude_session":{"writer":"w1","reviewer":"r1"}}\n' > "$W/.worktrees/pair/.pair/config.json"
printf '{"claude_session":{"writer":"w2"}}\n' > "$W/.worktrees/old/.pair/config.json"
printf '{"stage":"plan"}\n' > "$W/.worktrees/single/.task-stage"

got="$(printf '{"conversation_id":"x","cwd":"/tmp","model":{"id":"Gemini 4 Neon (High)","display_name":"Gemini 4 Neon (High)","effort":"high"},"context_window":{"used_percentage":41.6}}' | SL | plain)"
[ "$got" = "Main · Gemini 4 Neon · 42% · high" ] && ok "model strips duplicate effort suffix and rounds context" || bad "model/context/effort" "$got"

got="$(printf '{"conversation_id":"r1","cwd":"%s/.worktrees/pair","model":{"display_name":"Gemini 4 Neon"}}' "$W" | SL | plain)"
[ "$got" = "Review · Gemini 4 Neon" ] && ok "pair reviewer id renders Review" || bad "pair reviewer" "$got"

got="$(printf '{"conversation_id":"","cwd":"%s/.worktrees/pair","model":{"display_name":"Gemini 4 Neon"}}' "$W" | PAIR_ROLE=reviewer SL | plain)"
[ "$got" = "Review · Gemini 4 Neon" ] && ok "PAIR_ROLE renders Review before first conversation id" || bad "PAIR_ROLE review" "$got"

got="$(printf '{"conversation_id":"w1","cwd":"%s/.worktrees/pair","model":{"display_name":"Gemini 4 Neon"}}' "$W" | SL | plain)"
[ "$got" = "Main · Gemini 4 Neon" ] && ok "pair writer in impl renders Main" || bad "pair writer impl" "$got"

got="$(printf '{"conversation_id":"w2","cwd":"%s/.worktrees/old","model":{"display_name":"Gemini 4 Carbon"}}' "$W" | SL | plain)"
[ "$got" = "Planning · Gemini 4 Carbon" ] && ok "pair without stage renders Planning" || bad "pair no stage" "$got"

got="$(printf '{"conversation_id":"z","cwd":"%s/.worktrees/single/repo","model":{"display_name":"Gemini 4 Carbon"}}' "$W" | SL | plain)"
[ "$got" = "Planning · Gemini 4 Carbon" ] && ok "single session below worktree base renders Planning" || bad "single plan" "$got"

got="$(printf '{"conversation_id":"z","cwd":"%s/.worktrees/none","model":{"display_name":"Gemini 4 Neon"},"cycle_mode":"plan","sandbox":{"enabled":true}}' "$W" | SL | plain)"
[ "$got" = "Main · Gemini 4 Neon · plan · sandbox" ] && ok "cycle_mode and sandbox render when active" || bad "cycle_mode/sandbox" "$got"

got="$(printf '{"cwd":"/tmp","model":{"id":"Gemini 4 Neon (High)","display_name":"Gemini 4 Neon (High)","effort":"high"},"quota":{"gemini-5h":{"remaining_fraction":0.861,"reset_time":"2026-12-17T19:29:22Z"},"gemini-weekly":{"remaining_fraction":0.698,"reset_time":"2026-12-24T09:29:22Z"},"3p-5h":{"remaining_fraction":1},"3p-weekly":{"remaining_fraction":1}}}' | SL | plain)"
[ "$got" = "Main · Gemini 4 Neon · high · 5h 86% left ↻ 19:29 · wk 70% left ↻ Thu 09:29" ] && ok "Gemini model picks gemini 5h and weekly limits with reset times" || bad "gemini quota" "$got"

got="$(printf '{"cwd":"/tmp","model":{"id":"claude-opus-5-5","display_name":"Claude Opus 5.5"},"quota":{"gemini-5h":{"remaining_fraction":0.5,"reset_time":"2026-12-17T19:29:22Z"},"3p-5h":{"remaining_fraction":1},"3p-weekly":{"remaining_fraction":0.9,"reset_time":"2026-12-24T09:29:22Z"}}}' | SL | plain)"
[ "$got" = "Main · Claude Opus 5.5 · 5h 100% left · wk 90% left ↻ Thu 09:29" ] && ok "Claude model picks 3p buckets and omits missing reset clock" || bad "3p quota" "$got"

D="$T/dev"
mkdir -p "$D/proc" "$D/sys/devices/platform/gpu.0"
printf '3.00 2.00 1.00 1/100 42\n' > "$D/proc/loadavg"
printf 'processor\t: 0\nprocessor\t: 1\nprocessor\t: 2\nprocessor\t: 3\n' > "$D/proc/cpuinfo"
printf 'MemTotal:        1000 kB\nMemAvailable:      80 kB\n' > "$D/proc/meminfo"
printf '420\n' > "$D/sys/devices/platform/gpu.0/load"
raw_dev="$(printf '{"cwd":"/tmp","model":{"display_name":"Gemini 4 Neon"}}' | AGY_STATUSLINE_DEVICE=1 AGY_STATUSLINE_ROOT="$D" SL)"
dev="$(printf '%s' "$raw_dev" | plain)"
case "$dev" in
  "Main · Gemini 4 Neon · cpu 75% gpu 42% mem 92% disk "*%) ok "remote device stats show cpu, gpu, mem and disk" ;;
  *) bad "remote device stats" "$dev" ;;
esac
# POSIX sh has no $'…' quoting (the container suite runs this file with dash): build ESC with printf
esc="$(printf '\033')"
printf '%s' "$raw_dev" | grep -qF "${esc}[33m75%${esc}[0m" && printf '%s' "$raw_dev" | grep -qF "${esc}[31m92%${esc}[0m" \
  && ok "device stats color 70%+ yellow and 90%+ red" || bad "device stat colors" "$raw_dev"
got="$(printf '{"cwd":"/nowhere","model":{"display_name":"Gemini 4 Neon"}}' | AGY_STATUSLINE_DEVICE=1 AGY_STATUSLINE_ROOT="$D/none" SL 2>&1 | plain)"
[ "$got" = "Main · Gemini 4 Neon" ] && ok "unreadable device paths omit stats with no error" || bad "missing device paths" "$got"
got="$(printf 'not json' | SL 2>&1 | plain)"; rc=$?
[ $rc -eq 0 ] && [ "$got" = "Main · ?" ] && ok "malformed stdin still exits 0" || bad "malformed statusline stdin" "rc=$rc got=$got"

echo "$pass passed, $fail failed"
[ "$fail" -eq 0 ]
