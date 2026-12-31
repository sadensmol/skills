#!/bin/sh
# UserPromptSubmit hook — router injector.
#
# Fires on EVERY request and makes sure the sadensmol-router rules are in the model's
# context, so Claude never assumes "a router already ran" and skips the routing pass.
#
# It no longer pastes the whole router and runtime file into every prompt. Claude Code shows
# only a 2 KB preview of a hook output above about 10 KB, so that paste (about 24 KB) cost
# tokens on every prompt and still never reached the model whole. Instead:
#   - router not loaded in the current context (skill-loaded.py reads the transcript: a skill
#     call, or a re-attach after the last compaction) -> a short directive to load the
#     `sadensmol-router` skill now and run its routing pass;
#   - router loaded -> a short reminder to apply its always-on and drift rules.
# Both name the harness runtime file to read. An unknown state (no transcript, no python3)
# gets the directive, so a failure never hides the rules.
#
# The skills no longer live inside this plugin: they are installed as Agent Skills, shared
# with the other harnesses. So the router is resolved from the install locations, in order,
# and every one of them is a symlink back to the skills repository.
#
# The first prompt of a `task fresh` restart (`<label>: your context was cleared on
# purpose`, sadensmol-task references/fresh.md) gets no routing pass: the new
# conversation loads only what that prompt's action needs. The runtime contract
# still goes in — the task skill speaks in its capability names.

input=""
[ -t 0 ] || input="$(cat 2>/dev/null)"
# every turn, also a fresh start: the standing rule that a long context loses (instructions/AGENTS.md)
QUOTE_RULE='QUOTE THE QUESTION (HARD RULE, instructions/AGENTS.md): start your chat reply with a quote of the user message it answers: > <their words, verbatim; shorten a long one with "…">.'
FRESH=""
printf '%s' "$input" | grep -qE '"prompt"[[:space:]]*:[[:space:]]*"[A-Za-z ]+: your context was cleared on purpose' && FRESH=1
# the autopilot control room's ten-minute timer wakes the session with a task notification:
# that turn answers no one, so it gets no quote rule (retro 2026-12-26: 473 visible no-change replies)
if printf '%s' "$input" | grep -q 'task-notification' \
   && printf '%s' "$input" | grep -qE 'AUTOPILOT_CONTROL_ROOM_HEARTBEAT|autopilot heartbeat|stuck-check reminder'; then
  QUOTE_RULE='AUTOPILOT HEARTBEAT: this turn is the timer of the control room, not a user message: write no quote. Restart the timer and do the stuck check; when nothing is stuck or cleared, end the turn with no chat text.'
  HEARTBEAT=1
fi
# any other task notification (a pair waiter, a test run, a page answer) is no user message:
# no routing pass and no quote of it (retro 2026-12-27: 342 hook outputs, ~314k chars a week)
NOTIFICATION=""
printf '%s' "$input" | grep -qE '"prompt"[[:space:]]*:[[:space:]]*"(\\n|[[:space:]])*(<task-notification>|\\[pair#[0-9]+ )' \
  && [ -z "${HEARTBEAT:-}" ] && NOTIFICATION=1

for candidate in \
  "${CLAUDE_PLUGIN_ROOT}/../skills/router/SKILL.md" \
  "${HOME}/.claude/skills/sadensmol-router/SKILL.md" \
  "${HOME}/.agents/skills/sadensmol/router/SKILL.md"
do
  if [ -f "$candidate" ]; then
    ROUTER="$candidate"
    break
  fi
done

[ -n "$ROUTER" ] && RUNTIME="$(cd "$(dirname "$ROUTER")/../../harness" 2>/dev/null && pwd -P)/claude-code.md"
RUNTIME_LINE=""
HELPER="$(dirname "$0")/skill-loaded.py"
if [ -n "${RUNTIME:-}" ] && [ -f "$RUNTIME" ]; then
  RUNTIME_LINE="Runtime contract: read $RUNTIME once per context, before a step that names one of its capabilities."
  # read since the last compaction: the line costs every prompt and says nothing new
  if [ -f "$HELPER" ] && command -v python3 >/dev/null 2>&1 \
     && printf '%s' "$input" | python3 -I "$HELPER" --read "$RUNTIME" >/dev/null 2>&1; then
    RUNTIME_LINE=""
  fi
fi

if [ -n "$NOTIFICATION" ]; then
  printf '%s\n' 'BACKGROUND EVENT: not a user message. No routing pass for it. A reply to the user quotes the user request it answers; when nothing is for the user, write no chat text.'
  [ -n "$RUNTIME_LINE" ] && printf '\n%s\n' "$RUNTIME_LINE"
  exit 0
fi

# an autopilot run worktree gets no routing pass: run.md names every skill it loads
if printf '%s' "$input" | grep -qE '"cwd"[[:space:]]*:[[:space:]]*"[^"]*/\.autopilot-runs(/|")'; then
  printf '%s\n' 'AUTOPILOT RUN: no routing pass in a run worktree (sadensmol-router → Rules → Autopilot run worktree). Load only the skills that sadensmol-autopilot and its run.md name.'
  [ -n "$RUNTIME_LINE" ] && printf '\n%s\n' "$RUNTIME_LINE"
  printf '\n%s\n' "$QUOTE_RULE"
  exit 0
fi

if [ -n "$FRESH" ]; then
  printf '%s\n' 'TASK FRESH START: no routing pass for this prompt (sadensmol-router → Rules → Task fresh start). Load only the skills this prompt names, and any other skill only when a step of its work needs it.'
  [ -n "$RUNTIME_LINE" ] && printf '\n%s\n' "$RUNTIME_LINE"
  printf '\n%s\n' "$QUOTE_RULE"
  exit 0
fi

state=2
if [ -f "$HELPER" ] && command -v python3 >/dev/null 2>&1; then
  printf '%s' "$input" | python3 -I "$HELPER" sadensmol-router sadensmol:router >/dev/null 2>&1
  state=$?
fi

if [ "$state" -eq 0 ]; then
  printf '%s\n' 'ROUTER: sadensmol-router is loaded in this context. Apply its ALWAYS-ON and Re-route on drift rules: load every skill they name that is not loaded yet.'
else
  printf '%s\n\n' '<SKILL_ACTIVATION_REQUIRED priority="override-default-behavior">'
  if [ -n "$ROUTER" ]; then
    printf '%s\n' 'sadensmol-router is NOT loaded in this context. Invoke the `sadensmol-router` skill NOW with the skill tool, before reading files, editing, running tools, or answering. Then run its routing pass and load EVERY downstream skill it names that is not already loaded. A different router having run is NOT this router having run.'
  else
    printf '%s\n' 'router SKILL.md not found in any install location — invoke the `sadensmol-router` skill now if it is not already loaded.'
  fi
  printf '\n%s\n' '</SKILL_ACTIVATION_REQUIRED>'
fi
[ -n "$RUNTIME_LINE" ] && printf '\n%s\n' "$RUNTIME_LINE"
printf '\n%s\n' "$QUOTE_RULE"
