# Runtime: Antigravity

You are in the Antigravity CLI (`agy`). This file answers the capability contract in
`harness/README.md`. The CLI itself (install, update, sign-in, quota, headless runs) is the
`sadensmol-antigravity` skill.

Its tool surface is: `read_file`, `write_file`, `edit_file`, `run_command`, `manage_task`,
`update_steps`, `ask_question`, `invoke_subagent`, `send_message`, `manage_subagents`,
`define_subagent`, `schedule`, `run_workflow`, `search_web`, `swarm`, configured MCP tools,
and the `browser_*` tools. Anything a skill asks for that is not on that list does not exist here — do
not simulate it, say so and take the stated fallback.

## Global config locations

- Load global instructions and configuration only from `~/.gemini` (`~/.gemini/GEMINI.md`,
  `~/.gemini/config/`, `~/.gemini/antigravity-cli/settings.json`).
- The skills come from the folders that `~/.gemini/config/skills.json` lists, and from
  `~/.agents/skills` for single skills placed there.
- Never load or inspect files under `~/.claude`, `~/.codex` or `~/.config/opencode` — those trees
  belong to other harnesses.

The router and this file reach you through a `PreInvocation` hook at the start of every user
turn (`hook.py pre-invocation`, registered by `harness/antigravity/install.sh`). The same hook
runs the commit secret scan and, in a pair pane (`PAIR_BASE`, `PAIR_ROLE`), the pair hooks.
Before every tool it runs the task budget check: a `TASK BUDGET STOP` deny means show the user
its choices and end the turn. Only `task budget raise <n>%`, typed in the task's own interactive
`agy` session, raises the budget; a print-mode run, `agy acp` or a subagent never does.

## load-skill

There is no skill tool. The skill list in your context gives each skill's name, description
and `SKILL.md` path. To load a skill, **read that `SKILL.md` with `read_file` and follow it** —
here that is what invoking a skill means, and it is not optional when a skill names another
one. Skill ids are flat and namespace-prefixed (`sadensmol-programming-go`). The user can also
type `/<skill-name>`; the short commands from `commands/` arrive as skills of the same name.

## load-deferred-tools

No deferred-tool loader. Call MCP tools through `call_mcp_tool`, as *browser* shows.

## ask-user

`ask_question`: one or more multiple-choice questions, each with `options`; put the recommended
option first, prefixed with `(Recommended)`. The UI adds an "Other" answer. Use it for every
approval gate a skill demands; do not assume consent and continue. A plain yes/no may go in
chat text.

In a headless run (`agy -p`) nobody can answer: stop at the gate and report what you need.

Inside agterm (`AGTERM_ENABLED=1`), a question longer than 3 lines is an HTML question page,
not `ask_question` or `agtermctl ask` (MUST FOLLOW). Read `harness/README.md` → *ask-user inside
agterm* first. Start the blocking open call with `run_command` and `WaitMsBeforeAsync` 500: it
continues as a background task, and you are notified when the user answers.

In an autopilot run worktree (a path part `.autopilot-runs`), the `autopilot-ask-guard` hook refuses `ask_question` and `agtermctl ask|pick`: decide yourself; only a critical business-logic question goes through `autopilot ask <KEY>`.

## track-todos

No todo tool. Keep the plan in your reply text, and do not claim a todo list exists.

## browser

The same Playwright MCP extension servers as the other harnesses, through `call_mcp_tool`: the
workspace server the workspace's browser policy names when one is configured, otherwise
`playwright-extension`. List and select an existing tab with its `browser_tabs`, navigate with its
`browser_navigate` only when needed, and never create or close a tab unless the user asks.

The built-in `browser_*` tools, `/browser` and the `browser` subagent drive a Chrome that
Antigravity controls, not the user's authenticated session: never use them for a workspace page.
The named server is missing → stop and say so.

## run-background-shell

`run_command` with `WaitMsBeforeAsync` 500. A command that has not finished by then continues as
a background task, and you are notified when it exits, also while you are idle: never poll it,
never `sleep`, and end your turn to wait. Set `NotificationTimeoutSeconds` to hear about a
command that runs too long. A process meant to run forever (a server, a watcher) sets
`IsDaemon: true`. Never start a command with a trailing `&`: nothing notifies you when that
exits. `manage_task` lists the tasks, shows a task's status and recent output, sends it input
(`send_input`) and kills it. Each command runs in a new shell: `cd` and variables do not carry
over.

## spawn-subagent

`invoke_subagent` with `TypeName` (the agent), `Role` (a 2–5 word job title), `Prompt` (the whole
brief, including what to return) and optional `Model` (`inherit`, `flash_lite`, `flash`, `pro`).
**It always runs in the background**: the call returns the child's conversation id at once, and
the child sends you a message when it is done or blocked. End your turn to wait; do not poll it
or do its work meanwhile.

The agents in `agents/` are installed as subagent types of the same name: the reviewers
`quality`, `security`, `testing`, `documentation`, `implementation`, `simplification`, the
`task-planner`, and the `autopilot-*` roles. A skill's general lane is the built-in type `self`
(all tools, the session's model). `send_message` with the child's conversation id continues it
with its context; a new `invoke_subagent` starts fresh. The child does not see your
conversation, so the brief must stand alone.

## cheap-subagent

`invoke_subagent` with `TypeName: "self"` and `Model: "flash_lite"` (the `agy_model` alias
returned by `harness/model_eval.py` for `capability: "execute"`). Use it for exact commands,
bounded log extraction and completion reporting. Prefer a background command when no reasoning
is needed.

## planner-subagent

`invoke_subagent` with `TypeName: "task-planner"` and `Model: "pro"` (the `agy_model` alias
returned by `harness/model_eval.py` for `capability: "plan"`). `send_message` continues
the same planner for a revision. If the type is missing, report the installation fault
(`harness/antigravity/install.sh` generates it).

## main-subagent

`invoke_subagent` with `TypeName: "self"` and `Model: "inherit"` (or the `agy_model` alias
`flash_lite` / `flash` / `pro` from `harness/model_eval.py`; subagents accept only those four
aliases, while main-session launches take full `<slug>-<effort>` names). A running session
cannot switch its model, so a stage change restarts the session (task skill → *Stages*). In
Autopilot, `harness/model_eval.py` supports cross-harness `harness: "auto"` evaluation (with
Antigravity as tie-breaker for Google work) and `autopilot switch-harness <KEY|auto-main>`
switches between Claude Code, OpenCode, and Antigravity at clean boundaries. The single-harness
evaluator itself runs on `gemini-4-hydrogen-low` (`agy -p --effort low --json-schema` with
`side_env()`) and falls back to rules on failure.

## fan-out

Several `invoke_subagent` calls in one turn, then end the turn. A message arrives from each child
as it finishes; assemble the results when all have arrived, and keep each brief self-contained so
a failed branch does not poison the rest. `run_workflow` runs a Python script that orchestrates
many agents (Google's built-in `run-workflow` skill documents it); like Claude Code's `Workflow`,
use it only when the user asked for that orchestration.

## background-subagent

Every `invoke_subagent` call is a background subagent. Never fabricate or predict a pending
child's result, and never poll for it.

## stop-subagent

`manage_subagents` with `Action: "kill"` and the child's conversation id. It also kills the
child's own children and deletes their branched workspaces, so integrate their edits first.

## warm-subagent

Run `python3 <autopilot skill>/scripts/run_cost.py warm --harness antigravity --worker <child conversation id>`. It prints
`warm <id> idle <n>s window <m>s` or `cold <id> …` from the child's last model call and the
measured window in `harness/prompt-cache.json`; a child with no record or no window is `cold`.
The window depends on the provider of the child's model: `google` 4440 seconds; any other
provider (a Claude model in agy) is not measured and counts as cold. Warm → `send_message` with
the child's conversation id; cold → `invoke_subagent` with the same `TypeName` starts a fresh
child.

## write-file

A native file write is `write_file`, or `edit_file` on a file that exists. A file written by `run_command` is no native write.

## isolate-work

`invoke_subagent` with `Workspace: "branch"` gives that child an isolated workspace branched from
yours. For the session itself, create a git worktree with `run_command` and keep every path under
it for the rest of the session.

## session-transcript

The id of this conversation is `ANTIGRAVITY_CONVERSATION_ID` in the environment of
`run_command`. Its transcript is
`~/.gemini/antigravity-cli/brain/$ANTIGRAVITY_CONVERSATION_ID/.system_generated/logs/transcript_full.jsonl`:
one JSON object per step (`step_index`, `type` such as `USER_INPUT`, `PLANNER_RESPONSE`,
`SYSTEM_MESSAGE`, `content`, `tool_calls`). Variable unset or no file → a blocker: say so and stop.
Read the file; do not paste it into the reply.

## Also here

Hooks (`SessionStart`, `PreInvocation`, `PreToolUse`, `PostToolUse`, `Stop`), which is how the
router reaches you each turn and how a `git commit` is secret-scanned. `schedule` sets a one-shot
timer or a cron job that wakes you with a prompt. Plan mode is a launch setting (`--mode plan`).
`agy usage` shows the plan quota.
The `run_command` sandbox blocks the agterm socket and outbound network such as `ssh`. Run
`agtermctl`, `ssh` and the scripts that call them with `BypassSandbox: true` on the first try.

## Not here at all

Typed finding reports and published artifacts. The Claude Code approval guard (an answered
question before `gh pr merge` on failing checks or a secret-scan bypass) has no hook here: ask
with `ask_question` yourself before either step. Custom agents are generated by
`harness/antigravity/install.sh`, so an edit in `agents/` needs that installer re-run.
