#!/bin/sh
# UserPromptSubmit hook — router injector.
#
# Fires on EVERY request. Injects the sadensmol-router SKILL.md (in full) into
# context every turn, so the routing rules are ALWAYS present regardless of
# whether the Skill tool was ever invoked. This closes the failure mode where
# Claude assumes "a router already ran" and skips the routing pass — leaving
# downstream skills (programming-go, programming-typescript, …) unloaded.
#
# The skills no longer live inside this plugin: they are installed as Agent
# Skills, shared with the other harnesses. So the router is resolved from the
# install locations, in order, and every one of them is a symlink back to the
# skills repository — the injected text is never a stale copy.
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

if [ -n "$FRESH" ]; then
  printf '%s\n' 'TASK FRESH START: no routing pass for this prompt (sadensmol-router → Rules → Task fresh start). Load only the skills this prompt names, and any other skill only when a step of its work needs it.'
  [ -n "$ROUTER" ] && RUNTIME="$(cd "$(dirname "$ROUTER")" 2>/dev/null && pwd -P)/../../harness/claude-code.md"
  if [ -n "${RUNTIME:-}" ] && [ -f "$RUNTIME" ]; then
    printf '\n%s\n\n' '--- Runtime contract for this harness (how to background, spawn, ask, isolate) ---'
    cat "$RUNTIME"
  fi
  printf '\n%s\n' "$QUOTE_RULE"
  exit 0
fi

printf '%s\n\n' '<SKILL_ACTIVATION_REQUIRED priority="override-default-behavior">'
printf '%s\n\n' 'EXTREMELY IMPORTANT: The sadensmol-router rules are reproduced IN FULL below and are therefore ALWAYS in context. Evaluate them against the current cwd and prompt NOW, and invoke (via the Skill tool) EVERY downstream skill they name that is not already loaded — BEFORE reading files, editing, running tools, or answering. A different router having run is NOT this router having run; never assume routing is already handled or was cached.'

if [ -n "$ROUTER" ]; then
  # The router points at on-demand files by relative path; say where they resolve.
  printf '%s\n\n' "(\`references/…\` paths below are relative to $(cd "$(dirname "$ROUTER")" 2>/dev/null && pwd -P))"
  cat "$ROUTER"
else
  printf '%s\n' 'router SKILL.md not found in any install location — invoke the `sadensmol-router` skill now if it is not already loaded.'
fi

# The runtime file sits beside the skills in the same repository the router came from.
# Every install location is a symlink, so resolve to the real directory first (pwd -P)
# instead of walking the link path, which would land in ~/.claude or ~/.agents.
if [ -n "$ROUTER" ]; then
  RUNTIME="$(cd "$(dirname "$ROUTER")" 2>/dev/null && pwd -P)/../../harness/claude-code.md"
  if [ -f "$RUNTIME" ]; then
    printf '\n%s\n\n' '--- Runtime contract for this harness (how to background, spawn, ask, isolate) ---'
    cat "$RUNTIME"
  fi
fi

printf '\n%s\n' '</SKILL_ACTIVATION_REQUIRED>'
printf '\n%s\n' "$QUOTE_RULE"
