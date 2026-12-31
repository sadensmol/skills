# Runtime: Claude Code

You are in Claude Code. This file answers the capability contract in `harness/README.md`.

## load-skill

The `Skill` tool, with the skill's flat id: `Skill(sadensmol-programming-go)`. Reading the
`SKILL.md` file instead does not count — the skill must be invoked. An id that does not
resolve: retry the colon form `<namespace>:<name>`.

## load-deferred-tools

Some tools (most MCP tools, `Monitor`) are deferred: only their names are known. Load their
schemas with `ToolSearch` before the first call, all related tools in one call:
`ToolSearch query="select:mcp__<server>__list_issues,mcp__<server>__get_issue"`.

## ask-user

`AskUserQuestion`. Up to 4 questions per call, 2-4 options each, `multiSelect` when the
choices are not exclusive. Options carry an optional `preview` for side-by-side comparison.

**Inside agterm, a big question is an HTML question page (MUST FOLLOW).** When
`AGTERM_ENABLED=1` and the question with its context is longer than 3 lines, never use
`AskUserQuestion`, `agtermctl ask` or chat text. Read `harness/README.md` → *ask-user inside agterm* first
(`<router dir>/../../harness/README.md`; the router dir is printed above the router rules).
Open the page with the blocking call in `Bash` `run_in_background: true`: you are re-invoked
when the user answers, with no 600000 ms limit. Then read the answer from its output.

In an autopilot run worktree (a path part `.autopilot-runs`), the `autopilot-ask-guard` hook refuses `AskUserQuestion` and `agtermctl ask|pick`: decide yourself; only a critical business-logic question goes through `autopilot ask <KEY>`.

## track-todos

Not available in this build. Keep the plan in your reply text instead, and do not claim a
todo list exists.

## browser

The same Playwright MCP extension servers as OpenCode: the workspace server the workspace's browser
policy names when one is configured, otherwise `playwright-extension`. Read that policy before the
first browser call. Claude in Chrome (`mcp__claude-in-chrome__*`) is not the authenticated browser —
never use it for a workspace page.

1. The server's `browser_tabs` with `action: "list"`, then `action: "select"` an existing tab.
2. Its `browser_navigate` only when needed.
3. Never create or close a tab unless the user asks.

The named server is missing from this session → stop and say so. Never fall back to Claude in
Chrome, WebFetch, `curl` or another browser.

## run-background-shell

`Bash` with `run_in_background: true`. It keeps running across turns and re-invokes you when
it exits, so never poll it with `sleep`. Collect output with `TaskOutput`, wait on a
condition with `Monitor`, and kill it with `TaskStop`. A background shell has no timeout
(a run of 660 s passed the 600000 ms foreground limit). A `Monitor` is capped at
`timeout_ms` 1800000 and wakes you at expiry. So a wait that must never wake you on a
timeout (the pair `wait`) is a background shell that exits on its event.

`Bash` runs zsh. Quote every word that starts with `=` or holds a glob (`echo '==='`,
`--include='*.go'`): unquoted, `===` fails with `=== not found`, and `--include=*.go` fails
with `no matches found`, so a search returns nothing without an error. macOS has no GNU `timeout`:
use the tool's `timeout` parameter. In zsh, `cmd 2>&1 >/dev/null | x` also sends stdout into the pipe.
An unquoted `$var` does not split into words in zsh: loop over an array
(`repos=(a b); for r in "${repos[@]}"`) or write `${=var}`. Never name a variable `path`:
zsh ties it to `PATH`. Foreground `sleep` is blocked (`Monitor`: *load-deferred-tools*).

A permission or auto-mode classifier denial is final. Never send the same command again,
and never reach the same target another way (a temporary pod, another tool). Ask the user.

## spawn-subagent

The `Agent` tool: `subagent_type` picks the agent, `prompt` carries the work. Subagents run
in the background by default; pass `run_in_background: false` only when your next action
depends on the result and nothing else could usefully happen meanwhile.

`ListAgents` shows what is running, and `SendMessage` continues one with its context intact
— a new `Agent` call always starts fresh. A skill's lane is `subagent_type:
"general-purpose"` on the default model unless it names another agent. `subagent_type: "fork"` instead inherits the
whole conversation, and every one of its turns re-reads it: never use it for a skill's
lane or branch; give a fresh agent a brief instead.

## cheap-subagent

`Agent` with `subagent_type: "general-purpose"`, `model: "haiku"` and `effort: "high"` (or
the `effective` target from `harness/model_eval.py` with `capability: "execute"`).
Use it for exact commands, bounded log extraction and completion reporting. Prefer a
background shell when no reasoning is needed. A failed command alone never justifies
starting a larger-model agent; return its exit code and relevant log lines first.

## planner-subagent

`Agent` with `subagent_type: "general-purpose"`, `model: "opus"` and `effort: "high"` (or
the `effective` target from `harness/model_eval.py` with `capability: "plan"`).
`SendMessage` continues the same planner for a revision.

## main-subagent

`Agent` with `subagent_type: "general-purpose"`, no `model:` (it runs on the session
model, the model of the task stage) and `effort: "medium"` (or the `effective` target from
`harness/model_eval.py` for the task's `capability` and `risk`). `--model` and `--effort` are
launch flags: a running session cannot switch its model, so a stage change restarts the
session (task skill → *Stages*). In Autopilot, `harness/model_eval.py` also supports
cross-harness `harness: "auto"` evaluation and `autopilot switch-harness <KEY|auto-main>`
cleanly switches between Claude Code, OpenCode, and Antigravity at safe boundaries. The
single-harness evaluator itself runs on `claude-haiku-5-5` (`claude -p --json-schema`) with
deterministic fallback.

## fan-out

Two ways, in order of preference:

1. Several `Agent` calls in a **single message**, which run concurrently. This is the
   default and needs no opt-in.
2. The `Workflow` tool, for deterministic orchestration: `agent()`, `parallel()`,
   `pipeline()`, `phase()`, with typed `schema` results. It is powerful but **requires the
   user to have opted in explicitly** — a skill may not reach for it on its own. Load the
   `workflow-authoring` skill before writing a script.

## background-subagent

The default for `Agent`. You are notified when it completes; never fabricate or predict a
pending agent's result, and never poll for it.

## stop-subagent

`TaskStop`.

## warm-subagent

Run `python3 <autopilot skill>/scripts/run_cost.py warm --harness claude-code --worker <agentId>`. It prints
`warm <id> idle <n>s window <m>s` or `cold <id> …` from the child's last model call and the
measured window in `harness/prompt-cache.json`; a child with no record or no window is `cold`.
Subagents use the 5-minute prompt cache: the measured window is 240 seconds. Warm → `SendMessage`
continues the child; cold → a new `Agent` call with the same `subagent_type` starts a fresh one.
A 1-hour subagent cache (`CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL`) makes every write 1.6 times
dearer and saved less on the measured runs, so it stays off.

## write-file

A native file write is the `Write` tool, or `Edit` on a file that exists. A file written by
`Bash` is no native write.

## isolate-work

`isolation: "worktree"` on an `Agent` call gives that agent its own git worktree, cleaned up
automatically if unchanged. `EnterWorktree` / `ExitWorktree` move the session itself.

## session-transcript

The JSONL file of this session, found by its id only:

```bash
ls "${CLAUDE_CONFIG_DIR:-$HOME/.claude}"/projects/*/"$CLAUDE_CODE_SESSION_ID".jsonl
```

- Never take the newest file, and never build the path from the cwd.
- `CLAUDE_CODE_SESSION_ID` unset, no file, or more than one file → a blocker: say so and
  stop.
- Check that the `sessionId` of its records is that id.
- A `parentUuid` chain that stops at a parent missing from the file → the result is
  partial: mark it so.

## Task budget

The plugin's `PreToolUse` hook asks `budget.py check` before every tool of a task session and
its subagents. A deny that starts `TASK BUDGET STOP` means: show the user its choices and end
the turn. The `UserPromptSubmit` hook gives the typed prompt to `budget.py prompt`. Only
`task budget raise <n>%`, typed in the task's own interactive session, raises the budget; a
headless run (`claude -p`, the SDK) or a subagent never does.

## Also here, with no OpenCode equivalent

Hooks (`UserPromptSubmit`, `PreToolUse`, …) from the plugin, plan mode
(`EnterPlanMode` / `ExitPlanMode`), `ReportFindings` for typed review output, scheduled work
(`CronCreate`, `ScheduleWakeup`). Published pages (`Artifact`) exist, but the no-publishing
rule bans them. A skill that depends on
one of these states that it is Claude-Code-only.
