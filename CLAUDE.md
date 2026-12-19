@AGENTS.md

# skills — repository rules

**This repository is PUBLIC.** It is the source of truth for the skills used by
Claude Code, Codex, OpenCode and Antigravity, and it also carries a Claude Code plugin
(`plugin/`) for the hooks, which the other harnesses cannot install.
Everything committed here is world-readable, forever, including git history.

Therefore every file in `skills/`, `agents/`, `commands/`, `harness/` and `plugin/` must be **generic**: usable by
a stranger who has none of the author's workspaces, machines, accounts, or tools.
Workspace-specific knowledge lives in the private namespace repositories, never here.

Layout and install instructions are in `README.md`. Two rules follow from the
layout and are easy to get wrong:

- A skill's frontmatter `name` carries its namespace (`name: sadensmol-router` in
  `skills/router/SKILL.md`), because Codex, OpenCode and Antigravity have one flat namespace.
- `plugin/` holds no `skills/` and no `agents/` directory. Anything there is copied
  into Claude Code's plugin cache at install time, so it goes stale; skills and agents
  are linked from this repository instead, and the plugin carries only hooks.

## 1. Never commit secrets

Not now, not "temporarily", not in an example.

- No tokens, API keys, passwords, cookies, session ids, private keys, `.env`
  contents, or `kubeconfig`/`sops` material.
- Reference secrets **only by env-var name** (`$JIRA_API_TOKEN`, `$SLACK_TOKEN`).
  Show the shape (`ATATT3x…`), never a real value.
- Skills must never echo, print or log a secret. A skill that sets up a secret moves it
  unseen into its target (clipboard or file → pipe → an env file with mode 600), as
  `sadensmol-slack` → *Set up a Slack app for a bot* step 5 does. The user types only
  their own password or 2FA code.
- Placeholders only in examples: `you@example.com`, `yourorg.atlassian.net`,
  `<LIST_ID>`, `<paste your token>`.
- A leaked secret is not fixed by a follow-up commit — it stays in history. Rotate
  it, then rewrite history.

## 2. No workspace-specific knowledge in `skills/`, `agents/`, `commands/`, `harness/` or `plugin/`

The full layer model — dependency direction, hooks, where a rule goes, how a workspace skill
pairs with a generic one — is the `sadensmol` skill. Load it before any skill edit.
A workspace is one company context (its own Linear and Slack workspace and `.workspace/`
folder); a project is a project inside a workspace.

A `sadensmol-` skill is the **generic layer**. It must not contain:

- Workspace, company, project, repo, or service names.
- Workspace names, plugin namespaces of private workspaces, or branch/issue prefixes
  (`ABC-\d+` as a *pattern* is fine; a real workspace's prefix is not).
- Tracker sites, team names, status names, CI workflow names, environment names.
- Domain vocabulary that identifies the business (entities, currencies, partners).
- Repo layout facts ("workspace X is single-repo, workspace Y is multi-repo").

No exception, not even for the author's own workspace. A defaults section is a generic
workflow: it reads every workspace fact (workspace, projects, Linear and Slack workspace,
teams, prefixes, statuses, channels, repos) from the workspace registry
`.workspace/settings.json` plus one `.workspace/projects/<project>.json` per project, which the
user sets up once per workspace. A workspace's own skill
on the same subject replaces that defaults section whole. Workspace names and facts live only
in the registry or in that workspace's own skills, never in this repository.

**Secrets, settings and personal data never enter this repository.** MCP server names and
settings, tokens, emails, full names, user ids and home paths belong in the workspace's local
`.workspace/` folder (never committed, mode 700), next to the workspace's own folders.
Skills read them from there at runtime.

Write `<workspace>` / `<workspace>-task` / `<workspace>-<workspace>` instead. If an example
needs a name, invent a neutral one (`acme`, `myproject`, `org/…`).

**Dispatch, don't special-case.** The top-level skill resolves *which* workspace skill
to call, then forwards the request verbatim. Anything needing repository knowledge is
passed down; anything it handles itself, it handles generically from the cwd alone. If
you want to add an `if <workspace>` branch to a `sadensmol-` skill, that logic belongs in
that workspace's plugin. A defaults section is not an `if <workspace>` branch: it serves every
workspace through its registry.

**Where workspace detail actually lives**, in order:

1. The workspace's own plugin (`<workspace>-<workspace>`, `<workspace>-task`, …) — the only place
   a workspace's facts are written down in a skill. A workspace with no plugin keeps them in
   its registry (`.workspace/settings.json`, `.workspace/projects/<project>.json`). Secrets, settings, personal data and home paths
   are only in the local `.workspace/`.
2. The local, unpublished `~/.claude/sadensmol-router-routes.json` — maps cwd
   substrings to workspace skills, so names stay off GitHub.
3. Naming convention — an agterm workspace named after its plugin resolves directly
   to `<name>-task`, needing no lookup at all.

## 3. No local or machine-specific paths

Never write `/Users/<name>/…`, `/home/<name>/…`, or `~/work/…` — the home directory
layout is as identifying as a username, and `~/work` is a leak just like the absolute
form. Resolve values at runtime, in this order:

1. **Derive** — from the cwd (walk up to the marker directory), `$HOME`,
   `command -v <tool>`, `git rev-parse --show-toplevel`.
2. **Env var**, override first: `TOOL="${TOOL:-$(command -v tool || echo "$HOME/.local/bin/tool")}"`.
3. **Ask the user.** Never guess a path.

Do not invent a new contract for the workspace plugins to satisfy just to obtain a
value ("every workspace skill must declare X"). Either derive it generically, or hand
the whole request to the workspace skill and let it do the work with its own knowledge.
The generic layer routes; it does not interview.

Acceptable, because they are conventions rather than identities: `$HOME/.local/bin`,
`~/.claude`, `$CLAUDE_PLUGIN_ROOT`. Remember shell state does not survive between
`Bash` calls — repeat a resolution snippet in each command instead of relying on an
earlier assignment.

## 4. Before every commit

Run the sweep, and read the hits — do not trust a clean exit code alone:

```bash
grep -rnE '(/Users/|/home/[a-z]|~/[A-Za-z])' skills/ agents/ commands/ harness/ plugin/   # local paths
ws=$PWD; while [ "$ws" != / ] && [ ! -d "$ws/.workspace" ]; do ws=$(dirname "$ws"); done
grep -rniE -f "$ws/.workspace/private-names.txt" skills/ agents/ commands/ harness/ plugin/   # other private names
grep -rnE '[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[a-z]{2,}' skills/ agents/ commands/ harness/ plugin/   # emails
grep -rniE '(xoxb-|xoxp-|ghp_|github_pat_|ATATT|AKIA[0-9A-Z]{16}|sk-[A-Za-z0-9]{20,}|BEGIN [A-Z ]*PRIVATE KEY)' skills/ agents/ commands/ harness/ plugin/
git log --all -p -G'(xoxb-|ghp_|ATATT|AKIA[0-9A-Z]{16}|BEGIN [A-Z ]*PRIVATE KEY)' --oneline   # history too
```

The private names are listed one per line in `.workspace/private-names.txt`, never in this
repository. Read every email hit: `you@example.com` is fine, a real address is not. Check
MCP server names by hand too: they belong in `.workspace/`.

Then check the things grep cannot: does any example, failure story, or table imply a
real workspace? A skill that says "this happened — don't repeat" is valuable; write it
without naming who it happened to.

## 5. When a rule gets violated

Fix the **rule**, not just the line. If a workspace name or path slipped into a
`sadensmol-` skill, remove it *and* strengthen the guidance that let it in — the same
hole otherwise reopens in the next session.

## Conventions

- The user decides when to commit and merge. Never commit, push or merge on your own. When
  a task leaves skill changes, end with one line: the skills have uncommitted changes. When the
  user says commit (or merge), do it then, with only the paths of this session (never
  `git add -A`), and list other sessions' dirty paths without touching them.
- "Commit and merge" (or "commit and push") means the commit lands on `origin/main`: push it,
  or merge its PR. Report the pushed SHA or the PR URL. A local-only commit or merge is
  `not done:`. "Commit and merge all" (or "commit all") covers every dirty path of the repo, other
  sessions' included, once the checks pass; without "all" only this session's paths.
- Never edit `.secret-scan-allow` or another guard's configuration without the user's consent.
  When a guard blocks a commit, ask first.
- A skill never names a harness's tool. Write the intent (`fan out`, `run in the
  background`, `ask the user`) and let `harness/<harness>.md` translate it. When a harness
  gains or loses a capability, that file changes and no skill does.
- Agent files need `name` (matching the filename, and kept short — the folder already
  says what they are), `description` and `mode: subagent`.
  Never add `color:` with a named value — OpenCode rejects it and refuses to load any
  config at all.
- `commands/<name>.md` is a short slash-command alias: the filename is the command, the
  body invokes a namespaced skill and forwards `$ARGUMENTS`. **Keep `description` as the
  only frontmatter key** — it is the one both harnesses read. A command names a skill,
  never a harness tool, and must never claim a bare name that more than one namespace
  defines (`linear`, `router`); the routers decide those per session. `README.md` →
  *Adding a command* is the procedure.
- Skills are markdown with YAML frontmatter (`name`, `description`); keep the
  description trigger-rich, since it is what routes work to the skill. Quote any
  description containing a colon followed by a space — unquoted, it is invalid
  YAML and tools skip the skill silently.
- Prefer editing an existing skill over adding a near-duplicate one.
