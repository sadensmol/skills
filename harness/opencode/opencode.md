# Runtime: OpenCode

You are in OpenCode. This file answers the capability contract in `harness/README.md`.

Its tool registry is: `bash`, `read`, `write`, `edit`, `patch`, `glob`, `grep`, `list`,
`webfetch`, `skill`, `task`, `question`, `todowrite`, and this repository's plugin tools
`background_shell` and `background_shell_stop`. Anything a skill asks for that is not
on that list does not exist here — do not simulate it, say so and take the stated fallback.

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
agterm* first. Run the blocking open call in the foreground `bash` with a timeout long enough
for the answer.

## track-todos

`todowrite`, and it is expected: keep the visible list synchronized with the real state of
a multi-step flow. A single read-only action does not need a list. Note that `todowrite`
can be denied by config, in which case keep the plan in your reply.

## Device statistics

The installed TUI plugin shows the remote host, CPU, GPU, memory, and working-folder disk use.
It refreshes every 15 seconds, as Claude Code's status line does. CPU means one-minute load divided by cores.
It reads Jetson GPU load from sysfs, or NVIDIA GPU use through `nvidia-smi`.
Unavailable metrics stay hidden. Linux and SSH sessions enable the display by default.
Set `OPENCODE_STATUSLINE_DEVICE=1` or `0` to force it on or off.
Rebuild `harness/opencode/tui/codex-resets` after source changes; restart OpenCode to load the rebuilt plugin.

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

The `background_shell` tool: `background_shell({ command, description })`. It has no timeout and
returns at once. When the command exits, its exit code and the end of its output arrive as a
message in this session, also while you are idle, so never poll it and never use `sleep`.
`background_shell_stop({ id })` ends one; OpenCode ends them all when it exits. Use it only in a
main session, not in a subagent: the message would not reach the main session. Never start a
command with `bash` and a trailing `&`: nothing notifies you when that exits.

## spawn-subagent

The `task` tool — "launch a new agent to handle complex, multistep tasks autonomously".
**Foreground is the default**, and the harness itself says to use it when you need the
result before continuing. The agent id is the filename of its definition, so the reviewers
in `agents/code-reviewer/` are `quality`, `security`, `testing`, `documentation`,
`implementation`, `simplification`.

## cheap-subagent

The `task` tool with `subagent_type: "runner"`. The global config defines that agent on a
small model at the `high` variant, with edits denied. If no `runner` agent exists, stop
and report the missing agent.

## planner-subagent

The `task` tool with `subagent_type: "task-planner"`. The global config defines that agent on
the planning model at the `high` variant, with edits allowed. Pass its `task_id` to
continue the same planner for a revision. The definition in `agents/task/task-planner.md`
serves the task flow and standalone plans. If it is missing, report the installation
fault; never substitute an Autopilot agent or ask permission to use `general` instead.

Autopilot roles use distinct `autopilot-*` agent ids from `agents/autopilot/`.
Their mission protocol never applies to a task-flow planner.
An autopilot run is one `opencode --auto --prompt ...` session. Its roles run as `task`
subagents of that session; pass the `task_id` of a role to continue it. The rows under the
session show the state of each item only: there is no Claude Code transcript to follow.
The remote box installs OpenCode, uses its own provider login, and keeps the caller's harness.

## main-subagent

The `task` tool with `subagent_type: "general"`. It has no model of its own, so it runs on
the model of the session that starts it: the model of the task stage. The global config
must also define the primary agent `planning` beside `main`, `runner` and `task-planner`: the
planning model at the `high` variant, with the permissions of `main`. A task session
starts on `planning` in the PLAN stage and on `main` in IMPL (task skill → *Stages*). If
`planning` does not exist, stop and report the missing agent.

## fan-out

Several `task` calls. There is no deterministic orchestration script here — no equivalent of
a workflow with phases, typed schemas or pipelines. A skill that describes one must instead
issue one `task` per unit of work and assemble the results itself, keeping each brief
self-contained so a failed branch does not poison the rest.

## background-subagent

`task` with `background: true` launches asynchronously and returns immediately, and **you
are notified automatically when it finishes**. The harness is explicit about the rest: do
not sleep, do not poll for progress, do not ask the task for status, and do not duplicate
its work while it runs.

A skill that asks for a `background-subagent` gets this mode, never a foreground `task`.

This mode requires `OPENCODE_EXPERIMENTAL_BACKGROUND_SUBAGENTS=true` in the environment. If
it is not set, treat `background-subagent` as absent and run the work in the foreground.

## stop-subagent

No tool for it in the registry. A running task is interrupted by the user from the TUI, so a
skill must not promise to cancel one — it should avoid launching work it cannot finish.

## isolate-work

No worktree tool in the registry. Create one with `bash` and plain git, and keep every path
under it for the rest of the session. There is no session fork either; `opencode session`
offers only `list` and `delete`.

## session-transcript

Full transcript export is not implemented by this capability. Use a labelled partial
snapshot from your context, and say that it is not the transcript.

## Not here at all

Hooks, plan mode, typed finding reports, scheduled runs and published artifacts have no
OpenCode counterpart. Standing instructions arrive through `AGENTS.md` and the
`instructions` list in `opencode.json` instead of a per-prompt hook, which is why the router
is loaded once per session here rather than re-injected every turn.
