#!/bin/sh
# Hermetic checks for harness/antigravity/install.sh and hook.py: a private HOME
# and AGY_HOME, no network, no real agy (the installer runs with --no-cli).
set -u
HERE="$(cd "$(dirname "$0")" && pwd -P)"
REPO="$(cd "$HERE/../.." && pwd -P)"
INSTALL="$HERE/install.sh"
HOOK="$HERE/hook.py"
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
run() { sh "$INSTALL" --no-cli "$@" > "$T/out" 2>&1; }

echo "install.sh"

# 1. fresh install
run; rc=$?
[ $rc -eq 0 ] && ok "fresh install exits 0" || bad "fresh install" "$(cat "$T/out")"
[ "$(jget "$CFG/skills.json" "d['entries'][0]['path']")" = "$REPO/skills" ] \
  && ok "skills.json lists this repository's skills/ first" || bad "skills.json first entry"
[ "$(jget "$CFG/skills.json" "d['entries'][-1]['path']")" = "$AGY_HOME/$NS-commands" ] \
  && ok "skills.json lists the generated commands" || bad "commands entry"
[ "$(jget "$CFG/hooks.json" "sorted(d)")" = "['$NS-router', '$NS-secret-scan']" ] \
  && ok "hooks.json holds the two named hooks" || bad "hooks.json names" "$(cat "$CFG/hooks.json")"
grep -q "hook.py.* router" "$CFG/hooks.json" && ok "router hook runs hook.py router" || bad "router hook command"
want="$(find "$REPO/agents" -name '*.md' | wc -l | tr -d ' ')"; got="$(ls "$CFG/agents" | wc -l | tr -d ' ')"
[ "$want" = "$got" ] && ok "one subagent per agents/*.md ($got)" || bad "subagent count" "want $want got $got"
grep -q '^subagent: true' "$CFG/agents/quality.md" && grep -q '^mainAgent: false' "$CFG/agents/quality.md" \
  && grep -q '^tools: \[view_file' "$CFG/agents/quality.md" && ok "subagent frontmatter has subagent, mainAgent, tools" || bad "subagent frontmatter"
grep -q '^effort:' "$CFG/agents/quality.md" && bad "drops keys agy does not know" || ok "drops keys agy does not know"
want="$(ls "$REPO"/commands/*.md | wc -l | tr -d ' ')"; got="$(ls "$AGY_HOME/$NS-commands" | wc -l | tr -d ' ')"
[ "$want" = "$got" ] && ok "one command skill per commands/*.md ($got)" || bad "command count" "want $want got $got"
grep -q '^name: task$' "$AGY_HOME/$NS-commands/task/SKILL.md" && ! grep -q '\$ARGUMENTS' "$AGY_HOME/$NS-commands/task/SKILL.md" \
  && ok "command skill is named after the file and has no \$ARGUMENTS" || bad "command skill shape"
[ "$(readlink "$AGY_HOME/GEMINI.md")" = "$REPO/instructions/AGENTS.md" ] && ok "GEMINI.md -> instructions/AGENTS.md" || bad "GEMINI.md link"

# 2. idempotent
cp "$CFG/skills.json" "$T/s1"; cp "$CFG/hooks.json" "$T/h1"; run
cmp -s "$CFG/skills.json" "$T/s1" && cmp -s "$CFG/hooks.json" "$T/h1" && ok "a second run changes nothing" || bad "idempotent"

# 3. the user's own entries, hooks and agents survive
python3 - "$CFG" <<'PY'
import json, sys
c = sys.argv[1]
s = json.load(open(c + "/skills.json")); s["entries"].insert(0, {"path": "/opt/mine"}); json.dump(s, open(c + "/skills.json", "w"))
h = json.load(open(c + "/hooks.json")); h["my-lint"] = {"PostToolUse": []}; json.dump(h, open(c + "/hooks.json", "w"))
open(c + "/agents/mine.md", "w").write("---\nname: mine\ndescription: x\n---\nbody\n")
PY
run
jget "$CFG/skills.json" "[e['path'] for e in d['entries']]" | grep -q "/opt/mine" && ok "keeps the user's skills.json entry" || bad "user skills entry"
jget "$CFG/hooks.json" "sorted(d)" | grep -q "my-lint" && ok "keeps the user's hook" || bad "user hook"
[ -f "$CFG/agents/mine.md" ] && ok "keeps the user's own subagent" || bad "user agent"
[ -f "$CFG/skills.json.bak" ] && [ -f "$CFG/hooks.json.bak" ] && ok "backs up skills.json and hooks.json" || bad "backups"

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
echo "$paths" | grep -q "$(cd "$T/clone/skills" && pwd -P)" && bad "skips another clone of $NS" || ok "skips another clone of $NS"

# 6. a hand-written GEMINI.md is kept as .bak
rm "$AGY_HOME/GEMINI.md"; echo mine > "$AGY_HOME/GEMINI.md"; run
[ "$(cat "$AGY_HOME/GEMINI.md.bak")" = mine ] && [ -L "$AGY_HOME/GEMINI.md" ] && ok "keeps a hand-written GEMINI.md as GEMINI.md.bak" || bad "GEMINI.md backup"

# 7. --dry-run writes nothing; broken JSON is refused
rm -rf "$AGY_HOME"; sh "$INSTALL" --no-cli --dry-run > "$T/out" 2>&1; rc=$?
[ $rc -eq 0 ] && [ ! -e "$AGY_HOME" ] && grep -q '"hooks.json"' "$T/out" && ok "--dry-run prints the plan and writes nothing" || bad "--dry-run" "rc=$rc"
mkdir -p "$CFG"; echo '{broken' > "$CFG/hooks.json"; run; rc=$?
[ $rc -ne 0 ] && [ "$(cat "$CFG/hooks.json")" = '{broken' ] && ok "refuses an unparseable hooks.json" || bad "broken hooks.json" "rc=$rc"
sh "$INSTALL" --bogus >/dev/null 2>&1; [ $? -eq 2 ] && ok "unknown argument exits 2" || bad "unknown argument"

echo "hook.py"

# 8. router: injects at the start of a user turn only; output parses as the strict schema
echo '{"invocationNum":0,"lastUserInput":"hi"}' | python3 -I "$HOOK" router > "$T/h"
jget "$T/h" "list(d)" | grep -q injectSteps && jget "$T/h" "d['injectSteps'][0]['systemMessage']['systemMessage']" > "$T/msg" \
  && grep -q "name: $NS-router" "$T/msg" && grep -q "Runtime: Antigravity" "$T/msg" && grep -q "QUOTE THE QUESTION" "$T/msg" \
  && ok "turn start injects router, runtime file and quote rule" || bad "router injection"
[ "$(echo '{"invocationNum":3}' | python3 -I "$HOOK" router)" = "{}" ] && ok "later model calls inject nothing" || bad "invocationNum>0"
echo '{"invocationNum":0,"lastUserInput":"Task: your context was cleared on purpose"}' | python3 -I "$HOOK" router > "$T/h"
jget "$T/h" "d['injectSteps'][0]['systemMessage']['systemMessage']" > "$T/msg"
grep -q "TASK FRESH START" "$T/msg" && ! grep -q "name: $NS-router" "$T/msg" && ok "a task fresh start skips the router" || bad "fresh start"
out="$(echo 'not json' | python3 -I "$HOOK" router)"; printf '%s' "$out" | python3 -c 'import json,sys;json.load(sys.stdin)' && ok "malformed input still prints valid JSON" || bad "malformed input"
[ "$(echo '{}' | python3 -I "$HOOK" nope)" = "{}" ] && ok "unknown mode prints {}" || bad "unknown mode"

# 9. secret-scan: only a git commit is scanned; a staged finding denies it
G="$T/git"; mkdir -p "$G"; (cd "$G" && git init -q && git config user.email t@example.com && git config user.name t)
printf 'path = "/ho%s/alice/notes"\n' me > "$G/leak.txt"; (cd "$G" && git add leak.txt)
payload() { printf '{"toolCall":{"name":"run_command","args":{"CommandLine":"%s"}},"cwd":"%s"}' "$1" "$G"; }
[ "$(payload 'ls -la' | python3 -I "$HOOK" secret-scan)" = "{}" ] && ok "a non-commit command is allowed" || bad "non-commit"
payload 'git commit -m x' | python3 -I "$HOOK" secret-scan > "$T/h"
[ "$(jget "$T/h" "d.get('decision')")" = deny ] && ok "a commit with a staged finding is denied" || bad "commit deny" "$(cat "$T/h")"
(cd "$G" && git reset -q && printf 'clean\n' > ok.txt && git add ok.txt)
[ "$(payload 'git commit -m x' | python3 -I "$HOOK" secret-scan)" = "{}" ] && ok "a clean commit is allowed" || bad "clean commit"

echo "$pass passed, $fail failed"
[ "$fail" -eq 0 ]
