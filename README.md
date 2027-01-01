# skills

Source of truth for my agent skills. One copy of every skill, shared by **Claude Code**,
**Codex** and **OpenCode**.

Skills use the open [Agent Skills](https://agentskills.io) format: a folder with a
`SKILL.md` that carries YAML frontmatter (`name`, `description`) and instructions in the
body. All three harnesses read that format, so the same folder serves all of them.

## Layout

```
.
├── .claude-plugin/marketplace.json   Claude Code marketplace manifest
├── skills/                           every skill; installs as the `sadensmol` namespace
│   ├── router/SKILL.md               name: sadensmol-router
│   ├── task/SKILL.md                 name: sadensmol-task
│   └── …
├── agents/
│   ├── code-reviewer/                subagents; the filename is the id
│   ├── task/                         task-planner for task-flow and standalone plans
│   └── autopilot/                    autopilot-* agents; separate from the task flow
├── commands/                         short slash-command aliases for skills
│   ├── task.md                       /task -> the `sadensmol-task` skill
│   ├── retro.md                      /retro -> `sadensmol-retro`
│   ├── cleanup.md                    /cleanup -> `sadensmol-cleanup`
│   ├── autopilot.md                  /autopilot -> `sadensmol-autopilot`
│   └── learn.md                      /learn -> `sadensmol-learn`
├── instructions/
│   └── AGENTS.md                     standing instructions, every harness reads this one
├── harness/                          one runtime file per harness
│   ├── README.md                     the capability contract skills refer to
│   ├── model-prices.json             API price of each model, for the task budget
│   ├── prompt-cache.json             measured prompt-cache window per harness, for the autopilot warm check
│   ├── claude-code.md                injected by the plugin's hook
│   ├── claude-code/
│   │   ├── statusline.sh             status line: task mode, model, context %, effort, remote device use
│   │   ├── subagent-statusline.sh    subagent rows: tier (Runner/Planner/Main), model
│   │   ├── install.sh                points statusLine + subagentStatusLine at them
│   │   └── install.test.sh           its checks; hermetic, no Claude Code needed
│   ├── codex/
│   │   ├── codex.md                  injected by the UserPromptSubmit hook
│   │   ├── router-inject.sh          that hook — Codex reads a hook's stdout as JSON
│   │   ├── install.sh                writes the hook, links AGENTS.md and the commands,
│   │   │                             generates the agents as TOML
│   │   └── install.test.sh           its checks; hermetic, no Codex needed
│   ├── antigravity/
│   │   ├── antigravity.md            injected by the PreInvocation hook
│   │   ├── hook.py                   the hooks: router, commit secret scan, pair, autopilot, task budget
│   │   ├── statusline.py             status line: task mode, model, context %, effort, limits/resets, remote device use
│   │   ├── install.sh                installs/updates agy, writes skills.json, hooks.json, settings.json,
│   │   │                             GEMINI.md, generates the commands and agents
│   │   └── install.test.sh           its checks; hermetic, no agy needed
│   └── opencode/
│       ├── opencode.md               injected through the config's `instructions`
│       ├── install.sh                writes that entry into the config, and the
│       │                             status plugin into cli.json (OpenCode 2 only)
│       ├── install.test.sh           its checks; hermetic, a fake OpenCode stands in
│       ├── plugin/                   server plugins: task-decisions, quote-question, provider-follow,
│       │                             task-budget
│       └── tui/codex-resets/         TUI plugin: Codex limit reset countdown, context and remote device use
│                                     on the prompt's model line, its bottom row hidden;
│                                     index.js is built from the .tsx (npm run build)
├── test/                             container checks for the whole install
│   ├── Dockerfile                    both harness CLIs
│   └── run-tests.sh                  the assertions
├── plugin/                           Claude Code only — hooks, no skills, no agents
│   ├── .claude-plugin/plugin.json
│   └── hooks/                        skill activation, secret scan, guard approval, pre-commit, task budget
├── AGENTS.md                         rules for working in this repo (all harnesses)
└── CLAUDE.md                         `@AGENTS.md`: imports them for Claude Code
```

A skill folder holds `SKILL.md` plus optional `references/`, `scripts/` and `assets/`.

`sadensmol` holds the terms and the general architecture rules. The base `sadensmol-` skills
are generic: their defaults sections (for example in `sadensmol-linear` and `sadensmol-task`)
read each workspace's data from its registry (`.workspace/settings.json` plus one
`.workspace/projects/<project>.json` per project, with its tokens and secrets), which you set up once
per workspace. A workspace's own skill on a subject replaces the matching defaults section
whole. Workspace facts live only in the registry or in that workspace's own skills. Secrets, settings, personal data and home paths
stay out of this repository. They live in the local `.workspace/` folder of the workspace,
which is never committed.

## Naming

Claude Code namespaces plugin skills with a colon. Codex and OpenCode have one flat
namespace, so a bare `router` from two namespaces would collide. The namespace therefore
goes into the frontmatter `name`:

```yaml
# skills/router/SKILL.md
---
name: sadensmol-router
description: "…"
---
```

The skill is `sadensmol-router` in every harness. The folder is called `skills/`, not
`sadensmol/`: nothing derives the namespace from it. Claude Code takes the name from the
frontmatter, and Codex and OpenCode see the namespace as the symlink's name under
`~/.agents/skills`. No skills CLI option can add the prefix at install time, so it lives
in `name`.

Quote any `description` that contains a colon followed by a space — an unquoted one is
invalid YAML and tools skip the skill without failing.

Agent ids also share a flat namespace. Task planning uses `task-planner`; Autopilot
uses `autopilot-builder`, `autopilot-qa` and `autopilot-reviewer`. Keep each filename and frontmatter `name`
equal. Never define an Autopilot worker under a generic task capability name.
The OpenCode installer migrates the known legacy task `planner` config to `task-planner`
and keeps its model. Restart OpenCode after changing agent definitions or config.

## Install

Clone this repository, then run the commands below once, from the clone. They create
symlinks, so the clone stays the only copy of every skill.

### Claude Code

Claude Code reads `~/.claude/skills/<dir>/SKILL.md`, one directory per skill, and the
directory has to be named after the frontmatter `name`: the plugin's
`skill-activation.sh` looks the router up as `~/.claude/skills/sadensmol-router/SKILL.md`.
So link every skill folder under its own name.

```bash
mkdir -p ~/.claude/skills
for d in "$PWD"/skills/*/; do                          # 24 skills -> ~/.claude/skills
  name=$(sed -n 's/^name: *//p' "$d/SKILL.md" | head -1 | tr -d "\"'")
  rm -rf "$HOME/.claude/skills/$name"                  # replaces the link from last time
  ln -s "${d%/}" "$HOME/.claude/skills/$name"
done
ln -s "$PWD/agents" ~/.claude/agents                   # 5 subagents
rm -f ~/.claude/CLAUDE.md                              # replaces any existing copy
ln -s "$PWD/instructions/AGENTS.md" ~/.claude/CLAUDE.md  # standing instructions
claude plugin marketplace add "$PWD"                   # hooks
claude plugin install sadensmol@sadensmol
```

**Do not install these with `npx skills add … --agent claude-code --global`.** As of
skills CLI 1.7.0 that *copies* a local source tree into `~/.claude/skills` — the output
says `(copied)` — which forks every skill: edits in the clone then never reach Claude
Code, and the hook injects a stale router. The `--copy` flag reads as though linking
were the default, but a local path is copied regardless.

The read-only `npx skills` commands stay useful, and `npx skills list --global` does see
links made by hand. Point them at `skills/`, not at the repository root: from the root
they also find the NVIDIA sub-skills bundled inside
`skills/jetson-orin-nano/references/`, which are not skills of this namespace.

### Codex and OpenCode

Both find skills in the same tree, so that link is made once:

```bash
mkdir -p ~/.agents/skills
ln -s "$PWD/skills" ~/.agents/skills/sadensmol
```

One link per namespace. Codex reads `~/.agents/skills` on its own, and OpenCode searches
`.agents/skills` at project and global level. Everything else differs, and each harness has
an installer for its own side:

```bash
harness/codex/install.sh       # hook, AGENTS.md, commands, agents
harness/opencode/install.sh    # instructions, skills.paths, the server plugins, the status plugin in cli.json
harness/claude-code/install.sh # statusLine, subagentStatusLine, awaySummaryEnabled
ln -s "$PWD/agents" ~/.config/opencode/agents            # OpenCode reads the markdown ones
rm -f ~/.config/opencode/AGENTS.md
ln -s "$PWD/instructions/AGENTS.md" ~/.config/opencode/AGENTS.md
```

OpenCode needs the router in its config because it has no hook to inject one; the installer
writes that entry and points the skills tree out explicitly at the same time. Codex does
have hooks, so its installer writes one, and covers three more things Codex cannot work out
for itself: `~/.codex/AGENTS.md` -> `instructions/AGENTS.md`, `commands/*.md` linked into
`~/.codex/prompts/`, and `agents/` generated into `~/.codex/agents/*.toml`, because a Codex
custom agent is TOML (`name`, `description`, `developer_instructions`) and cannot be the
markdown file the other two read.

**Codex skips a new or changed hook until it is trusted.** After the first run, and after
any edit to `router-inject.sh`, open Codex and run `/hooks` to trust the entry — until then
the router is not injected and nothing says so.

See [The always-on router](#the-always-on-router) for what the installers do and do not
touch.

### Antigravity

The Antigravity CLI (`agy`) runs the same skills on a Google AI plan's own Antigravity
quota. Its installer also installs `agy` when it is missing and updates it once a day
(`skills/antigravity/scripts/ensure-agy.sh`, Google's official installer):

```bash
harness/antigravity/install.sh # agy itself, skills.json, commands, agents, GEMINI.md, hooks
agy login                      # once, in a terminal: the sign-in is yours
```

Everything it writes is under `~/.gemini`:

- `config/skills.json` lists this repository's `skills/` and every other namespace folder
  linked in `~/.agents/skills/<ns>`, by real path: `agy` skips a symlinked skill folder.
- `<ns>-commands/<name>/SKILL.md` is generated from `commands/*.md`; `agy` offers each skill
  as `/<name>`.
- `config/agents/<name>.md` is generated from `agents/`, with the frontmatter `agy` reads
  (`subagent`, `mainAgent`, `tools`).
- `GEMINI.md` -> `instructions/AGENTS.md`.
- `config/hooks.json` gets one named hook, `<ns>`, which runs `harness/antigravity/hook.py` on
  `SessionStart`, `PreInvocation`, `PreToolUse`, `PostToolUse` and `Stop`: the router and
  `harness/antigravity/antigravity.md` at the start of every user turn, the commit secret scan,
  the pair-mode and autopilot hooks of the Claude Code plugin (adapted to `agy`'s payloads), and
  the conversation id in `$AGY_SESSION_FILE` for a launcher that set it.
- `antigravity-cli/settings.json` sets `statusLine` to `harness/antigravity/statusline.py`, keeping
  every other key: task mode, model, context %, effort, 5-hour and weekly quota limits with reset
  times, and remote device stats on Linux or over SSH (`AGY_STATUSLINE_DEVICE=1|0`).

Re-run it after adding an agent or a command, or after moving the clone. `--dry-run` prints
the plan; `--no-cli` leaves the CLI alone. The `sadensmol-antigravity` skill covers the CLI
itself.

### Short commands

Skill ids stay namespaced (`sadensmol-task`), so typing `/sadensmol-task new …` is what a
bare skill invocation costs. `commands/` fixes that without un-prefixing anything: one
markdown file per short name, linked into each harness's command directory.

```bash
mkdir -p ~/.claude/commands ~/.config/opencode/command
for f in "$PWD"/commands/*.md; do                      # /task, /retro, /learn, /autopilot
  n=$(basename "$f")
  ln -sf "$f" "$HOME/.claude/commands/$n"              # Claude Code
  ln -sf "$f" "$HOME/.config/opencode/command/$n"      # OpenCode
done
```

Codex's copies are linked by `harness/codex/install.sh`, into `~/.codex/prompts/`, and
Antigravity's are generated as skills by `harness/antigravity/install.sh`, so they are not in
the loop above.

All three take the command name from the **filename**, read `description` from the
frontmatter for the `/` menu, and substitute the user's arguments for `$ARGUMENTS` in the
body. So one file serves all of them, the same way one `SKILL.md` does. Codex offers them
under a prefix — `task.md` is `/prompts:task` there, `/task` in the other two.

See [Adding a command](#adding-a-command) for how to add the next one.

### Standing instructions

`instructions/AGENTS.md` is the one copy of the standing instructions. Every harness
reads it through a symlink — Claude Code as `~/.claude/CLAUDE.md`, Codex as
`~/.codex/AGENTS.md`, OpenCode as `~/.config/opencode/AGENTS.md`, Antigravity as
`~/.gemini/GEMINI.md` — so an edit lands in all of them at once and none can drift.
It holds nothing harness-specific: rules that apply to only one runtime go in that
harness's file under `harness/`, which is in context there anyway.
Its harness-parity rule requires Claude Code, OpenCode and Antigravity changes and checks together.

The file lives in `instructions/`, not at the repository root: a root `AGENTS.md` is what Codex,
OpenCode and Antigravity read as the *project* rules for this repository, and Claude Code
reads it through the root `CLAUDE.md` (`@AGENTS.md`).

### The always-on router

`skills/router/` is not an ordinary skill. It has to be in context before the model
decides anything, because it is what tells the model which other skills to load — nothing
here loads automatically. Each harness delivers it differently, and both are set up above:

| Harness | Mechanism | Frequency |
| --- | --- | --- |
| Claude Code | the plugin's `UserPromptSubmit` hook runs `skill-activation.sh`, which prints the router **and `harness/claude-code.md`** | every prompt |
| Codex | the `UserPromptSubmit` hook in `~/.codex/hooks.json` runs `harness/codex/router-inject.sh`, which prints the router **and `harness/codex/codex.md`** | every prompt |
| OpenCode | `instructions` in `~/.config/opencode/opencode.json`, listing the router **and `harness/opencode/opencode.md`** | once per session, in the system prompt |
| Antigravity | the `<ns>` hook in `~/.gemini/config/hooks.json` runs `harness/antigravity/hook.py pre-invocation`, which injects the router **and `harness/antigravity/antigravity.md`** as a system message | every user turn (`invocationNum` 0) |

Codex's hook is the same event as Claude Code's, but not the same contract, and
`skill-activation.sh` does **not** work there unchanged: Codex parses a hook's stdout as
JSON and takes the model-visible text from `hookSpecificOutput.additionalContext`, so plain
text is a parse error rather than context. It also caps that text at ~2500 tokens and
spills the rest to a file, which would cut the router in half — the installed handler
therefore sets `additionalContextLimit: 0`. Hence a second injector,
`harness/codex/router-inject.sh`, rather than a shared one.

Its installer owns one handler and nothing else: other hook events, anyone else's
`UserPromptSubmit` hook, and every other key in `hooks.json` are carried through untouched,
a `.bak` is kept, and an unparseable file is refused rather than rewritten. A real
`~/.codex/AGENTS.md` you wrote yourself is moved to `AGENTS.md.bak` rather than destroyed,
and a hand-written `~/.codex/agents/*.toml` is never removed — only the files the generator
stamped as its own.

There is no hook on the OpenCode side, so that entry has to be in the config. Write it with
the installer, which is why `harness/opencode/` is a folder:

```bash
harness/opencode/install.sh            # --dry-run prints the merged config instead
harness/opencode/install.test.sh       # its checks: every case runs against a throwaway HOME
harness/codex/install.sh               # --dry-run prints the merged hooks.json instead
harness/codex/install.test.sh          # the same, for the Codex side and its injector
harness/claude-code/install.test.sh    # the status line merge and both status line scripts
harness/antigravity/install.test.sh    # the Antigravity side: skills.json, hooks.json, agents, commands, hook.py
skills/antigravity/scripts/ensure-agy.test.sh  # installing and updating the agy CLI
```

It owns two keys of the config — `instructions` and `skills.paths` — the same ground the
plugin's hook covers on the Claude Code side, and the server plugin entries (`plugin/task-decisions`, `plugin/quote-question`,
`plugin/provider-follow`: a subagent runs on its parent session's provider, written as
plugin directories into the list the file already uses, `plugin` or `plugins`, else `plugins`).
The per-role models of each provider are in `harness/opencode/provider-models.json`. Its entry
key (`openai`, `google`) is the name the task skill takes (`pair.py --provider`); its
`providerID` (`openai`, `google-ai-plan`) is the name autopilot records and takes.
It needs OpenCode 2 and exits with a one-line message on OpenCode 1. Your `agent`, `agents`, `permission`, `model` and `mcp`
blocks are left alone, other namespaces' routers already in `instructions` are kept, and an
entry from an earlier location of the runtime file is replaced rather than duplicated. It
edits whichever of `opencode.jsonc` / `opencode.json` already exists, keeps a `.bak`, and
refuses to touch a `.jsonc` that has real comments in it, since `jq` cannot parse one. It
only warns when the `planning` or `main` agent the task skill starts on is missing. It also
appends the repository's status plugin (`tui/codex-resets`) to the plugin list of `cli.json`,
keeping every other plugin there. OpenCode 2 no longer reads `tui.json`, so an old entry the
installer wrote there stays unused; remove it by hand. After writing, it asks
`opencode debug config --standalone` to read the config; when OpenCode rejects the file, it
restores the backups and exits 1. Only the config file is checked this way: OpenCode does not
list `cli.json` there.

All three harnesses show remote device statistics on Linux and in SSH sessions: CPU, GPU, memory,
and working-folder disk use, omitting unavailable metrics (Claude Code and OpenCode refresh every
15 seconds; Antigravity updates on each status line refresh).
CPU means one-minute load divided by cores. GPU use comes from Jetson sysfs or `nvidia-smi`.
Force the display on or off with `CLAUDE_STATUSLINE_DEVICE=1|0`, `OPENCODE_STATUSLINE_DEVICE=1|0`,
or `AGY_STATUSLINE_DEVICE=1|0`.
OpenCode uses the existing prompt TUI plugin. After editing its source, run `npm ci`, `npm run build`,
and `npm test` in `harness/opencode/tui/codex-resets`, then restart OpenCode.

To register one MCP that selects its settings from the active agterm workspace:

```bash
harness/opencode/install.sh --workspace-mcp <server-name>
```

The helper reads `opencode.mcp.<server-name>` of the workspace's local `.workspace/workspace.json`:
the `.workspace/` above a session of that agterm workspace whose `settings.json` names it
(`agterm_workspace`). Without that entry it reads `~/.agents/skills/<workspace>/<server-name>/opencode.json`
(key `mcp.<server-name>`) from the workspace's private skills. Either holds an OpenCode `mcp`
object with a local server command.
Use separate `MCP_REMOTE_CONFIG_DIR` values for accounts that share a remote URL.
The helper expands `{env:NAME}` in the server's environment and uses the workspace,
never the current folder. An unknown workspace stops instead of using another account.
Keep credentials in the auth store, not the settings. Restart OpenCode after installation.

The result is the two entries below. The router goes in through the symlink, not the clone,
so it keeps working across updates:

```json
{
  "instructions": [
    "~/.agents/skills/sadensmol/router/SKILL.md",
    "<clone>/harness/opencode/opencode.md"
  ],
  "skills": { "paths": ["~/.agents/skills"] }
}
```

## Harness differences

Skills are harness-neutral prose. What differs between harnesses is mechanical — how to run
something in the background, launch and stop a subagent, fan out, ask the user, keep a todo
list, isolate work — and those are properties of the harness, not of the skill. They are
written once each in `harness/claude-code.md`, `harness/codex/codex.md`,
`harness/opencode/opencode.md` and `harness/antigravity/antigravity.md`, against the capability contract in
[harness/README.md](harness/README.md).

A skill therefore says "fan out one reviewer per area" or "run this as a background
subagent", never `Agent` or `task`. Whichever runtime file is in context is the harness you
are in, so nothing has to detect anything.

The differences are real, not cosmetic. Claude Code fans out with concurrent `Agent` calls
or an opted-in `Workflow` script, backgrounds by default, stops work with `TaskStop` and
isolates it with `isolation: "worktree"`. OpenCode 2 has `subagent`, which always runs in the
background and reports back when the child goes idle, stops a child with `cancel` only behind
a flag, offers no orchestration script and no worktree tool, and has `todowrite` only when its
`todo` flag is on.

Codex is a third shape again. It has no skill tool at all: skills arrive as a catalog of
names, descriptions and paths, and loading one means reading that `SKILL.md` and following
it. It delegates with `spawn_agent` / `wait_agent` / `interrupt_agent`, asks with
`request_user_input` (absent in `codex exec`), keeps a plan with `update_plan`, backgrounds
a command through unified exec rather than a job flag, and has no worktree tool. It also
tells the model not to delegate unless the user, `AGENTS.md`, or a skill asks — which a
skill saying "fan out" does.

### Task budget

Every task role (`single`, or the writer and the reviewer of a pair) gets a budget in USD at
API prices (`harness/model-prices.json`). `skills/task/scripts/budget.py` holds every rule; each
harness calls it before every tool and on every prompt: the Claude Code plugin's `PreToolUse`
and `UserPromptSubmit` hooks, `harness/antigravity/hook.py`, and the OpenCode server plugin
`harness/opencode/plugin/task-budget`. A role over its budget gets every tool refused with a `TASK BUDGET STOP`
message, which lists the raise steps. Only the user raises it, by typing
`task budget raise <n>%` in the task's own interactive session; a headless run, a subagent or a
posted prompt never does. Only a session that started in the task worktree, or that a task
launcher recorded, counts; every other session is never checked. `pair.py` sends a stopped role
no prompt. `task new` and `task status` show the budget line of each role.

### Agents

`agents/` works the same way for two of the three, and subfolders are free: Claude Code
scans `~/.claude/agents` recursively and takes a subagent's identity from the frontmatter
`name`, OpenCode scans `{agent,agents}/**/*.md` and takes it from the filename. Keep the two
equal and the id is the same in both — `agents/code-reviewer/quality.md` with `name:
quality` is the agent `quality`. The folder groups them for humans and never enters the id. `agents/autopilot/` holds the
roles of an autopilot run (`builder`, `qa`, `reviewer`); the
`sadensmol-autopilot` skill starts them. The `~/.claude/agents` link in *Install* already
covers them, so installing them needs no extra step.

Codex is the exception: a custom agent there is a TOML file in `~/.codex/agents/` with
`name`, `description` and `developer_instructions`, so the markdown cannot simply be linked.
`harness/codex/install.sh` generates one TOML per markdown agent, keeping the same id, and
drops the frontmatter keys that mean nothing there (`mode`, and `model` — a Claude model
slug is not a Codex one). They are generated files: after editing an agent, re-run that
installer.

Antigravity is generated too: `harness/antigravity/install.sh` writes one
`~/.gemini/config/agents/<name>.md` per markdown agent with the same id, the same body, and the
frontmatter `agy` reads (`subagent: true`, `mainAgent: false`, and an explicit `tools` list,
because an omitted one gives a subagent only read-only tools). Re-run it after editing an agent.

Two frontmatter rules, both verified against the harnesses:

- **No `color:` with a named value.** Claude Code accepts `red`; OpenCode rejects it and
  fails the whole config load with *Configuration is invalid*. A hex value passes OpenCode,
  but Claude Code documents an enum, so the portable answer is to omit the field.
- **Keep `mode: subagent`.** OpenCode needs it or the agent is offered as a primary agent
  too; Claude Code ignores the field and still validates.

## Adding a command

A command is a **prompt template**, not a skill. The harness expands it into the
conversation, and the text then tells the model which skill to invoke. That indirection is
the whole point: the skill keeps its namespaced id, and the user types a short name.

| Harness | Command directory | Name comes from | Arguments |
| --- | --- | --- | --- |
| Claude Code | `~/.claude/commands/` | the filename (`task.md` -> `/task`) | `$ARGUMENTS` |
| Codex | `~/.codex/prompts/` | the filename (`task.md` -> `/prompts:task`) | `$ARGUMENTS` |
| OpenCode | `~/.config/opencode/command/` | the filename (`task.md` -> `/task`) | `$ARGUMENTS` |
| Antigravity | `~/.gemini/<ns>-commands/<name>/SKILL.md`, generated by its installer | the filename, as the skill `name` (`task.md` -> `/task`) | the installer replaces `$ARGUMENTS` with a pointer to the text after `/<name>` |

Same filename, same frontmatter key, same placeholder — so one file in `commands/` is
linked into all three and there is nothing per-harness to keep in sync. Codex scans only
the top level of `prompts/`, which the flat `commands/` folder already satisfies.

To add `/<name>` for the skill `sadensmol-<skill>`:

1. Write `commands/<name>.md`:

   ```markdown
   ---
   description: One line, shown in the `/` menu
   ---

   Ensure the `sadensmol-<skill>` skill is loaded. If its full instructions are already
   present in the current conversation context, do not invoke it again; apply those
   instructions to this request. Otherwise, invoke it now. Your harness runtime file
   answers `load-skill` and says how to invoke a skill here; reading the `SKILL.md` file
   is not a substitute.

   Forward the argument string below to it **verbatim**:

   $ARGUMENTS
   ```

2. Re-run the command link loop from [Short commands](#short-commands). `ln -sf` is
   idempotent, so it costs nothing to run it again.

Five rules, each of them load-bearing:

- **Frontmatter is `description` plus `disable-model-invocation: true`.** Claude Code accepts
  more (`argument-hint`, `allowed-tools`, `model`); Codex reads `description` and
  `argument-hint`; OpenCode has its own set (`agent`, `subtask`). `description` is the one key
  all of them read. `disable-model-invocation: true` keeps the thin alias out of the model's
  skill listing; the OpenCode command parser and the Antigravity command generator ignore it.
  Add no other key.
- **Name the skill, never a tool.** The body says "invoke the skill" and points at the
  runtime file for `load-skill`, exactly as a `SKILL.md` would — a command is not exempt
  from the no-harness-tool-names rule.
- **Do not reload an already-loaded skill.** Commands run on every invocation, but a skill's
  full instructions persist across requests while they remain in context. Ensure the skill
  is loaded, then reuse it; a new command invocation alone is not a reload trigger.
- **Say what not to do before the skill loads.** A command is text the model may act on
  directly; without that line it will happily start the work itself and skip the skill.
- **Do not claim a name another namespace owns.** `/task` is safe because
  `sadensmol-task` is the dispatcher that resolves the workspace. A `/linear` or `/router`
  alias would hard-code one namespace's answer to a name three plugins define, which is
  what the router's disambiguation rules exist to decide per session.

### Namespace commands

`/<namespace>` lists the commands of one skill namespace, and `/<namespace> <command> [args]`
runs the skill `<namespace>-<command>`, never one from another namespace. `commands/sadensmol.md`
is the one for this repository; each private namespace repository carries its own
`commands/<namespace>.md` with the same body. All of them call
`skills/general/scripts/list-commands.py`, which reads the installed `SKILL.md` frontmatter:
a skill counts unless it says `user-invocable: false`, so a new skill needs no edit anywhere.
In Claude Code the `sadensmol` skill answers `/sadensmol`; `commands/sadensmol.md` still
serves Codex and OpenCode, so it stays.

## Refresh

Editing a skill needs no refresh: every harness reads through a symlink into this clone,
so the change is live in the next session. Only these cases need an action.

| What changed | Claude Code | Codex | OpenCode | Antigravity |
| --- | --- | --- | --- | --- |
| A `SKILL.md` or a reference file | nothing | nothing | nothing | nothing |
| A new skill folder | re-run the link loop from *Install* — it is idempotent | nothing | nothing | nothing — `skills.json` lists the folder |
| A skill renamed or deleted | re-run the loop, then `rm ~/.claude/skills/<old-name>` | nothing | nothing | nothing |
| An agent in `agents/` | nothing | re-run `harness/codex/install.sh` — the TOML is generated | nothing | re-run `harness/antigravity/install.sh` — the agent is generated |
| A new agent file | nothing — the whole directory is linked | re-run `harness/codex/install.sh` | nothing | re-run `harness/antigravity/install.sh` |
| `instructions/AGENTS.md` | nothing — the destination is a symlink | nothing — same symlink | nothing — same symlink | nothing — same symlink |
| A `commands/*.md` body | nothing — the destination is a symlink | nothing — same symlink | nothing — same symlink | re-run `harness/antigravity/install.sh` — the skill is generated |
| A new command file | re-run the command link loop from *Install* — `ln -sf` is idempotent | re-run `harness/codex/install.sh` | re-run the same loop | re-run `harness/antigravity/install.sh` |
| A command renamed or deleted | re-run the loop, then `rm ~/.claude/commands/<old>.md` | re-run the installer, then `rm ~/.codex/prompts/<old>.md` | re-run the loop, then `rm ~/.config/opencode/command/<old>.md` | re-run `harness/antigravity/install.sh` — it removes the old one |
| `harness/codex/router-inject.sh` | not applicable | re-run the installer if it moved, then trust it again with `/hooks` | not applicable | not applicable |
| `plugin/hooks/` | bump `version` in `plugin/.claude-plugin/plugin.json`, then `claude plugin marketplace update sadensmol` and `claude plugin update sadensmol` | not applicable | not applicable | not applicable; `harness/antigravity/hook.py` is read live |

After `git pull`, apply the rows that match what the commits changed. Nothing else is
needed, because the working tree is what every harness reads.

Check what is installed:

```bash
npx skills list --global      # links per agent
claude plugin list            # plugin version Claude Code is running
```

## Where each harness looks

Skills:

| Harness | Global | Project |
| --- | --- | --- |
| Claude Code | `~/.claude/skills` | `.claude/skills` |
| Codex | `~/.agents/skills`, `~/.codex/skills` | `.agents/skills` |
| OpenCode | `~/.config/opencode/skills`, `~/.agents/skills` | `.opencode/skills`, `.claude/skills`, `.agents/skills` |
| Antigravity | `~/.gemini/config/skills`, the folders in `~/.gemini/config/skills.json`, `~/.agents/skills` (real folders only, one level) | `.agents/skills`, `.agents/skills.json` (folders inside the project only) |

Commands:

| Harness | Global | Project |
| --- | --- | --- |
| Claude Code | `~/.claude/commands` | `.claude/commands` |
| Codex | `~/.codex/prompts` (top level only) | — |
| OpenCode | `~/.config/opencode/command` | `.opencode/command` |
| Antigravity | skills, offered as `/<skill-name>` | skills, offered as `/<skill-name>` |

## Checking your work

```bash
npx skills add ./skills --list   # lists all 24; a missing one has broken frontmatter
claude plugin validate .           # marketplace manifest
claude plugin validate ./plugin    # plugin manifest
```

For the whole install rather than one file, run the container checks:

```bash
docker compose -f test/compose.yaml run --rm test
```

They install this repository into a throwaway container the way *Install* above
says to, then assert that all three harnesses resolve every skill from this
repository and that an edit made through a harness's install path lands
back here. The repository is mounted read-only and copied inside first, so a run
cannot write to your working tree. No login and no model calls are involved —
the CLIs are driven through their offline introspection commands (`opencode debug
skill`, `codex debug prompt-input`, the Claude Code hook itself). Details and
the full check list: [test/README.md](test/README.md).

## Rules for this repo

This repository is **public**. Every file must be usable by a stranger who has none of my
workspaces, machines or accounts.

- No secrets. Reference them by environment variable name only.
- No local paths (`/Users/…`, `/home/…`, `~/work/…`). Derive paths at runtime or ask.
- No workspace-specific knowledge, the author's own workspace included — it lives in the
  workspace's local registry (`.workspace/settings.json`, `.workspace/projects/`) or in private namespace repos of the same shape.
- No secrets, settings, MCP server names, emails or names of people: they live in the local
  `.workspace/` folder of the workspace, never in this repository.
- Keep `SKILL.md` under ~500 lines. Move detail into `references/`.
- Write a trigger-rich `description`: it is the only thing an agent sees until the skill loads.

The root `AGENTS.md` holds the long form of these rules.
