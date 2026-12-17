---
name: sadensmol-antigravity
description: "Google Antigravity CLI (`agy`) reference and setup: install or update the CLI when it is missing or old, sign in, check the plan quota (`agy usage`), list models, run it headless (`agy -p`, stream-json, resume a conversation), and the global config it reads (`~/.gemini/config/` skills.json, agents, hooks.json, mcp_config.json, plugins; `~/.gemini/GEMINI.md`). Use when: (1) the user mentions Antigravity, agy, or running skills on a Google AI plan, (2) a script or flow must start an `agy` session and needs the CLI present, (3) a Google provider stops with the third-party-app allowance error, (4) wiring this skill set into Antigravity (`harness/antigravity/install.sh`), (5) an Antigravity session, hook, subagent or quota needs debugging."
---

# Antigravity CLI (`agy`)

Antigravity is Google's agent runtime. Its CLI is `agy`. On a Google AI Pro or Ultra
plan it runs on the plan's own Antigravity quota (5-hour and weekly limits), which is
separate from the plan's allowance for third-party apps.

Never reuse an Antigravity sign-in, OAuth token or proxy in another app (OpenCode, a
plugin, a script that calls the model API). Google's terms forbid it and the account can
lose Antigravity access. Run the work in `agy` itself.

How this skill set runs inside `agy` is the harness file `harness/antigravity/antigravity.md`
(the runtime contract). This skill covers the CLI itself.

## Make sure the CLI is there (MUST FOLLOW)

Every flow that starts `agy` first runs the bundled script:

```bash
AGY="$(sh <this-skill-dir>/scripts/ensure-agy.sh)" || exit $?
```

- Missing: it installs `agy` with Google's official installer
  (`https://antigravity.google/cli/install.sh`) into `$HOME/.local/bin`.
- Present: it runs `agy update` at most once a day. `--force-update` updates now,
  `--no-update` or `AGY_SKIP_UPDATE=1` skips it. A failed update is reported and is not
  fatal.
- `--require-login` exits 3 when `agy` is not signed in. Signing in is the user's step:
  tell them to run `agy login` (or `agy login --no-browser` on a remote machine). Never
  start it for them.
- It prints the binary's path on stdout. Exit 1 means the install failed.

## Everyday commands

| Need | Command |
|---|---|
| Version, update | `agy --version`, `agy update`, `agy changelog` |
| Signed in? | `agy login --status` (exit 0 signed in, 1 not) |
| Quota left | `agy usage --json` (per model group: 5-hour and weekly percent, reset time) |
| Models | `agy models` (slugs such as `gemini-4-neon-high`, `gemini-4-carbon-high`) |
| Subagent types | `agy agents` |
| MCP servers | `agy mcp list`, `agy mcp add …` |
| Plugins | `agy plugin list`, `agy plugin validate <dir>`, `agy plugin import claude` |
| Conversations | `agy conversations list`, `agy --conversation <id>` to resume |

## Headless runs

```bash
agy -p "<prompt>" --model <slug> --output-format json --print-timeout 30m
```

- `--output-format json` prints one object: `conversation_id`, `status`, `response`,
  `num_turns`, `usage`. `stream-json` prints NDJSON events (`init` with the tool list,
  `step_update`, `result`).
- Resume with `--conversation <conversation_id>`; `--continue` takes the latest one.
- `--input-format stream-json` with `--output-format stream-json` keeps one process for
  several user messages.
- A permission prompt cannot be answered headless: it is soft-denied. Pre-approve with
  `permissions.allow` in `settings.json`, or pass `--dangerously-skip-permissions` only
  where the user allowed unattended runs (the autopilot box).
- There is no `--cwd`: start the process in the target directory, and add more with
  `--add-dir`.
- Exit 0 on success, 1 on an error such as an unknown `--model`.

## Where `agy` reads its config

| What | Where |
|---|---|
| CLI settings | `~/.gemini/antigravity-cli/settings.json` (`model`, `toolPermission`, `permissions`, `useG1Credits`, …) |
| Global rules (always on) | `~/.gemini/GEMINI.md`; a symlink is followed |
| Global skills | `~/.gemini/config/skills/<name>/SKILL.md`, or folders listed in `~/.gemini/config/skills.json` |
| Subagents | `~/.gemini/config/agents/<name>.md`, or `~/.gemini/config/agents.json` |
| Hooks | `~/.gemini/config/hooks.json` |
| MCP servers | `~/.gemini/config/mcp_config.json` |
| Plugins | `~/.gemini/config/plugins/<name>/plugin.json`, or `plugins.json` |
| Project level | `.agents/` from the cwd up to the repository root, plus `AGENTS.md` / `GEMINI.md` there |
| Transcript | `~/.gemini/antigravity-cli/brain/<conversation id>/.system_generated/logs/transcript_full.jsonl` |

Checked behaviour of `agy` 1.5 (the installer relies on it):

- A symlinked skill folder is skipped. Register a real folder through `skills.json`
  (`{"entries":[{"path":"<absolute dir>"}]}`); each entry is scanned one level deep.
- A project `.agents/skills.json` entry outside the project is ignored. Only the global
  `~/.gemini/config/skills.json` loads folders from anywhere.
- A skill's folder name need not match its frontmatter `name`.
- A skill is loaded by reading its `SKILL.md` from the path in the skill list.
- A command run by the agent sees `ANTIGRAVITY_AGENT=1` and `ANTIGRAVITY_CONVERSATION_ID`.

## Hooks in one paragraph

`hooks.json` maps a hook name to events: `SessionStart`, `PreInvocation` (before every
model call; `invocationNum` 0 is the start of a user turn), `PostInvocation`,
`PreToolUse` / `PostToolUse` (with a `matcher` on tool names such as `run_command`), and
`Stop`. A handler gets camelCase JSON on stdin and answers JSON on stdout, for example
`{"injectSteps":[{"systemMessage":{"systemMessage":"…"}}]}` or
`{"decision":"deny","reason":"…"}`. Unknown keys make the answer invalid, and a broken
user hook fails open. The full contract is in Google's `agy-customizations` skill
(below).

## Google's own skills (reference)

Google publishes no separate skills repository for Antigravity. The CLI ships its own
skills in `~/.gemini/antigravity-cli/builtin/skills/`, and they are already loaded in
every `agy` session. Read them for the details this skill leaves out:

| Built-in skill | Covers |
|---|---|
| `antigravity_guide` (+ `references/cli.md`, `plans-and-billing.md`) | CLI, app, IDE, SDK, plans and quota |
| `agy-customizations` (+ `docs/hooks.md`, `skills.md`, `rules.md`, `plugins.md`, `json_configs.md`, `mcp_servers.md`) | rules, skills, plugins, hooks, MCP |
| `migrate-agent-settings` | importing Claude Code, Codex or Gemini CLI settings into a plugin |
| `plugin` | writing and validating a plugin |
| `run-workflow` | Python workflow scripts that fan out many agents |

Live docs: `https://antigravity.google/docs/cli/reference.md`,
`https://antigravity.google/docs/cli/headless.md`,
`https://antigravity.google/docs/subagents.md`, `https://antigravity.google/docs/skills.md`.
