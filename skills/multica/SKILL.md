---
name: sadensmol-multica
description: "Use when work goes to or comes from Multica, the shared board for coding agents: delegating a task to a Multica agent (`/task delegate multica`), the state, runs, log or comments of a Multica issue (`/task multica …`), replying to or steering an agent, taking over or handing back its branch, cancelling a run, the `multica` CLI (install, login, auth status, daemon), or a Multica issue key or URL."
---

# Multica

Multica is a team board where coding agents take issues, run on a runtime host, push a
branch and open a PR. This skill holds the generic mechanics. The Multica workspace's own
skills hold its conventions, and the workspace registry holds its facts.

## Workspace data — the registry (MUST FOLLOW)

Read the `multica` object of `.workspace/settings.json` (walk up from the cwd to the first
`.workspace/`; `sadensmol` → *What a skill holds*). Keys:

| Key | Meaning |
|---|---|
| `app_url` | the web app base URL; an issue link is `<app_url>/<workspace_slug>/issues/<key>` |
| `server_url` | the API base URL the CLI calls |
| `workspace_slug`, `workspace_id` | the Multica workspace |
| `profile` | optional CLI profile; pass `--profile <profile>` on every call when set |

A missing key: ask the user once, write it, go on. Never guess. Before the first call, run
`export MULTICA_WORKSPACE_ID=<workspace_id>`, and with `profile` set add `--profile <profile>`
to every command below, the pre-flight included.

## Pre-flight — before the first `multica` call of a session

```bash
multica version && multica auth status
```

- **No CLI:** ask the user, then `brew install multica-ai/tap/multica` (no Homebrew:
  the upstream `scripts/install.sh`). Point it at the registry:
  `multica config set server_url <server_url>` and `multica config set app_url <app_url>`.
- **Not logged in:** the login is interactive. Ask the user to run `! multica login` (a
  browser opens). Never ask for a token in chat, and never print one.
- **An access-proxy block:** the error names a login host other than `server_url`, or holds
  HTML instead of JSON. Check it with `curl -s -o /dev/null -w '%{http_code} %{redirect_url}'
  <server_url>/api/config`: a 302 to another host means the API sits behind an access
  proxy that the CLI cannot pass. Stop before any push or write. Name the proxy host, and
  say the API must be reachable from this device without a browser login.
  **Never send a write through the browser session** (`sadensmol-router` →
  `references/browser-gate.md`).
- Do not start the daemon. It runs agents on this machine, and only the user decides that.

## The workspace's own skills come first (MUST FOLLOW)

Each Multica workspace keeps skills on the server. They define its issue template, its
agents and how a run ships. Before you delegate or touch a run, list them and read the
ones that match:

```bash
multica skill list --output json
multica skill get <skill-id> --with-content --output json
```

| Workspace skill | Read it before |
|---|---|
| `delegate` (the main one) | creating an issue for an agent: body template, required keys, create flags, project, issues per repo, the hand-off. It wins over every default here |
| `ship` | reporting an issue in `in_review`, judging a run's outcome, or replying to a parked run |
| any other skill an agent lists | anything that agent's run does |

Follow the workspace skill where it speaks. This skill fills only the gaps. With no
`delegate` skill, use the defaults below. Agents: `multica agent list --output json`
(name, instructions, skills).

## Operations

`<key>` is the issue key (`ABC-12`) or UUID. Add `--output json` when you parse.

| Intent | Command |
|---|---|
| delegate (default, no `delegate` skill) | body to a temp file, then `multica issue create --title "<title>" --description-file "$f" --allow-external-file --status todo --assignee "<agent>" [--project <project>] --output json`; print the link |
| state | `multica issue get <key>` → `status`, assignee, `blocked_by` |
| active run | `multica issue runs <key> --active --output json` (empty = no agent runs now) |
| all runs | `multica issue runs <key> --full-id` |
| run log | `multica issue run-messages <task-id> [--since <seq>] --output json` |
| PRs | `multica issue pull-requests <key>` |
| comments | `multica issue comment list <key> --recent 5` |
| reply (starts a follow-up run) | `multica issue comment add <key> --content-file "$f" --allow-external-file` |
| steer the running turn | the same, plus `--steer-active` |
| mention an agent | `[@Name](mention://agent/<agent-id>)`; a bare `@Name` notifies nobody |
| cancel a run | `multica issue cancel-task <run-id>`; the run id is `task_id` from `issue runs --active` |
| unassign | `multica issue assign <key> --unassign` |
| close | `multica issue status <key> done` or `cancelled` |

Statuses: `backlog`, `todo`, `in_progress`, `in_review`, `done`, `blocked`, `cancelled`,
plus workspace keys (`multica issue status` with a bad value lists them). `todo` with an
agent assignee starts a run; `backlog` parks it.

## Branch ownership (MUST FOLLOW)

The remote branch is the only state a run sees, and the only thing it leaves.

- **Before delegating** a branch with local commits: `git push -u origin HEAD`.
- **While a run is active, the agent owns the branch.** Never push to it, never rebase it.
- **Take over**, in this order: unassign the agent (a later comment then starts no run);
  cancel the active run, if any; set the issue `in_progress`; post one comment that a person
  took over. Then get the branch: in a worktree that is on it, `git pull --ff-only`;
  elsewhere `git fetch origin && git switch <branch>`. A pull that cannot fast-forward →
  stop and report both heads; never reset or force.
- **Hand back:** push, assign the agent again (`issue assign <key> --to "<agent>"`), then
  reply with a mention of the agent and the branch name. The agent resumes from that branch.
- Never merge, approve or push to the default branch on the agent's behalf. A person merges.
- **Merged** means `gh pr view <pr-url> --json state` returns `MERGED`.

## Output

Per issue, at most five lines: the issue key as a link, its status, the active run (agent,
state, start time), its PR, and the newest comment by an agent. Quote an agent's question
verbatim. Name the tracker ticket next to the issue key when the issue body links one.
