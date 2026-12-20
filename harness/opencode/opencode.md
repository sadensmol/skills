# Runtime: OpenCode

You are in OpenCode. This file answers the capability contract in `harness/README.md`.

Its tool registry (OpenCode 2) is: `read`, `write`, `edit`, `glob`, `grep`, `shell`, `webfetch`,
`websearch`, `skill`, `question`, `subagent`, and `execute` (code mode: a script that calls tools).
`cancel` and `todowrite` exist only behind a flag (see *run-background-shell* and *track-todos*).
Anything a skill asks for that is not on that list or in the file-edit note below does not exist here — do not simulate it,
say so and take the stated fallback. A turn ends with `session.execution.succeeded`, `failed` or
`interrupted`; there is no `session.idle` event.

File edits depend on the model: a GPT-5 or newer model (id contains `gpt-`, not oss, not `gpt-4`)
has `write` and `edit` hidden and edits only with `patch` (input `patchText`, with `*** Add File:` and
`*** Update File:` sections); every other model, such as Gemini, has `patch` hidden and uses `edit`
and `write`. Use the file-edit tools your own registry shows.

## Global config locations

- Load global instructions and configuration only from `~/.config/opencode`.
- Load global skills only from `~/.agents` and `~/.config/opencode`.
- Never load or inspect files under `~/.claude` — that tree belongs to another harness.

`~/.config/opencode/AGENTS.md` is a symlink to `instructions/AGENTS.md` in the skills repository,
the same file Claude Code reads as `~/.claude/CLAUDE.md`, so the standing instructions are
identical in both harnesses. Anything that holds only for OpenCode belongs in this file,
never in that shared one.

## load-skill

The `skill` tool: `skill({ name: "sadensmol-programming-go" })`. Skill ids are flat and
namespace-prefixed; there is no colon form. Reading the `SKILL.md` file is not a
substitute.

The tool does not deduplicate calls. Before calling it, check whether a prior
`<skill_content name="…">` block for that skill is still present in the current context.
If present, do not call the tool again; apply those instructions to the current request.
Reload only when the block is absent, such as in a fresh subagent or after compaction.

## ask-user

The `question` tool — for clarifying questions and for weighing tradeoffs. The global
OpenCode config must explicitly set `"question": "allow"` under `permission`; otherwise
the tool may not be exposed. Use it for every approval gate a skill demands; do not assume
consent and continue.

If `question` is absent from the live tool registry, use the same flat numbered choice in
chat and wait for the user's selection. Never claim that the capability is unavailable
when the chat fallback can perform the same gate.

Inside agterm (`AGTERM_ENABLED=1`), a question longer than 3 lines is an HTML question page,
not `question` or `agtermctl ask` (MUST FOLLOW). Read `harness/README.md` → *ask-user inside
agterm* first. Run the blocking open call in the foreground `shell` with a timeout long enough
for the answer.

## track-todos

`todowrite` exists only when the `todo` flag is on (`experimental.todo: true` in the config, or
`OPENCODE_FLAGS=todo`). When the tool is in the registry, keep the visible list synchronized
with the real state of a multi-step flow. When it is not, keep the list in your reply. A single
read-only action does not need a list.

## Device statistics

The installed TUI plugin appends CPU, GPU, memory, and working-folder disk use to the prompt footer (`prompt.footer.status`).
It refreshes every 15 seconds, as Claude Code's status line does. CPU means one-minute load divided by cores.
It reads Jetson GPU load from sysfs, or NVIDIA GPU use through `nvidia-smi`.
Unavailable metrics stay hidden. Linux and SSH sessions enable the display by default.
Set `OPENCODE_STATUSLINE_DEVICE=1` or `0` to force it on or off.
The same line shows the weekly ChatGPT limit and the Codex reset countdown, only while the prompt's model is an OpenAI one.
On any other provider those two parts stay empty and make no request.
OpenCode 2 loads the plugin from `tui.js`; rebuild it in `harness/opencode/tui/codex-resets` after source changes and restart OpenCode.

## browser

Use Playwright MCP with `--extension` to access the user's open browser tabs and their
authenticated sessions. Choose the workspace-specific server when one is configured
(for example, `playwright-<workspace>`, named by the workspace's own skill); otherwise use `playwright-extension`. Call its
`browser_tabs` tool to list and select an existing tab, then navigate that tab with its
`browser_navigate` tool. Do not create or close a tab unless the user explicitly requests
it. A profile-specific `PLAYWRIGHT_MCP_EXTENSION_TOKEN` bypasses connection approval but
does not install the extension. Never fall back to Chrome DevTools or a separate browser
profile for an authenticated page.

## run-background-shell

`shell({ command, description, background: true })` returns at once with a shell ID and a PID.
When the command exits, its exit code and the end of its output arrive as a message in this
session, also while you are idle, so never poll it and never use `sleep`. A command that
outlives its `timeout` also moves to the background. Never start a command with a trailing `&`:
nothing notifies you when that exits. Use it only in a main session, not in a subagent: the
message would not reach the main session.

To stop one: call `cancel({ ids: ["<shell id>"] })` when the tool is in the registry (it is
only there with the `full_codemode` flag). Without it, run `kill <PID>` with `shell`, using the
PID from the start result.

## spawn-subagent

The `subagent` tool: `subagent({ agent, description, prompt, model?, sessionID? })`. **It always
runs in the background.** The call returns at once with the child `sessionID`. When the child
goes idle, a `<background-result kind="subagent">` message arrives in this session, and again
after each later round of work. There is no foreground mode and no result in the call.

A flow that needs the result ends its turn after launching and continues on the notice. Do not
sleep, poll or ask the child for status, and do not do its work meanwhile. The agent id is the
filename of its definition, so the reviewers in `agents/code-reviewer/` are `quality`,
`security`, `testing`, `documentation`, `implementation`, `simplification`. Pass `model` only
when the user asks for one (`provider/model#variant`).

To continue a child, call `subagent` again with its `sessionID`: a follow-up to a running child
joins its run, and to a finished one starts a new round. Continuing with another `agent` switches
the child to it.

## cheap-subagent

The `subagent` tool with `agent: "runner"`. The global config defines that agent on a small
model at the `high` variant, with edits denied. If no `runner` agent exists, stop and report
the missing agent.

## planner-subagent

The `subagent` tool with `agent: "task-planner"`. The global config defines that agent on
the planning model at the `medium` variant (the OpenAI variant: under a parent on another
provider, provider-follow gives it that provider's model and variant from
`harness/opencode/provider-models.json`), with edits allowed. Pass its `sessionID` to
continue the same planner for a revision. The definition in `agents/task/task-planner.md`
serves the task flow and standalone plans. If it is missing, report the installation
fault; never substitute an Autopilot agent or ask permission to use `general` instead.

Autopilot roles use distinct `autopilot-*` agent ids from `agents/autopilot/`.
Their mission protocol never applies to a task-flow planner.
An autopilot run is one unattended session on a private server (`autopilot opencode`). Its roles run as `subagent` children of that
session; pass the `sessionID` of a role to continue it. The rows under the session show the
state of each item only: there is no Claude Code transcript to follow.
The remote box installs OpenCode, uses its own provider login, and keeps the caller's harness.

## main-subagent

The `subagent` tool with `agent: "general"`. It has no model of its own, so it runs on the
model of the session that starts it: the model of the task stage. The global config
must also define the primary agent `planning` beside `main`, `runner` and `task-planner`: the
planning model at the `medium` variant (OpenAI; a task session on another provider runs the
model of `harness/opencode/provider-models.json`), with the permissions of `main`. A task session
starts on `planning` in the PLAN stage and on `main` in IMPL (task skill → *Stages*). If
`planning` does not exist, stop and report the missing agent.

## fan-out

Several `subagent` calls in one turn, then end the turn. The notices arrive one per child as
each goes idle; assemble the results when all have arrived. There is no deterministic
orchestration script here — no equivalent of a workflow with phases, typed schemas or pipelines.
Issue one `subagent` per unit of work and keep each brief self-contained so a failed branch does
not poison the rest.

## background-subagent

Every `subagent` call is a background subagent: the same mode as *spawn-subagent*. No flag or
environment variable is needed. Do not sleep, poll for progress, ask the child for status, or
duplicate its work while it runs.

## stop-subagent

`cancel({ ids: ["<child sessionID>"] })` stops a child and the work under it, and its report
never arrives. The tool is in the registry only with the `full_codemode` flag. Without it,
interrupt the child with `shell`: `opencode api POST /api/session/<child sessionID>/interrupt`
(add `-H "x-opencode-directory:<dir>"` outside the server's folder). Do not promise a stop when
neither is available.

## write-file

A native file write is `write` or `edit`, or one `patch` operation that adds exactly that file,
as the model family allows. A file written by `shell` is no native write.

## isolate-work

No worktree tool in the registry. Create one with `shell` and plain git, and keep every path
under it for the rest of the session. `opencode session {list,delete,export,import}` exist; there is no session fork.

## session-transcript

`opencode session export <session id>` prints the whole session as JSON (`{info, messages}`, oldest
first). The id of the current session is in the `OPENCODE_SESSION_ID` environment variable of
`shell`. Read the file it prints; do not paste it into the reply.

## Task budget

The `task-budget` server plugin asks `budget.py check` before every tool of a task session and
its subagents. A tool that fails with `TASK BUDGET STOP` means: show the user its choices and end
the turn. The plugin also gives each prompt to `budget.py prompt`. Only `task budget raise <n>%`,
typed as plain text in the full terminal of the task's own session, raises the budget. The same
holds for `task fresh` and `task switch --single` while a role is stopped. The `/task` form goes
through the command route, which sends the command's template instead, so it does neither.
`opencode run`, `opencode mini`, ACP, a subagent or a prompt posted to the server never raises it.

## Not here at all

Claude Code hook events, plan mode, typed finding reports, scheduled runs and published artifacts
have no OpenCode counterpart; server plugins (`execute.before`, the prompt and context session
hooks) do the work of hooks here. Standing instructions arrive through `AGENTS.md` and the
`instructions` list in `opencode.json` instead of a per-prompt hook, which is why the router
is loaded once per session here rather than re-injected every turn.
