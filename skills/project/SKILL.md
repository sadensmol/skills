---
name: sadensmol-project
description: "Use when the user wants to start, add, create or set up a new project in a workspace: 'project new <name>', 'new project', 'start a project', 'add a project', '/sadensmol project new <name>'. Covers the checks of the workspace settings, the Slack channel of the project, the Linear project or team (whatever the workspace structure maps a project to), the repository with a runnable skeleton, CI and a deployed service, the registry with an automatic deploy, the autopilot hand-over, and the explanation of how Linear and Slack work for the new project. Also use when the user says a project setup was left unfinished. Not for a new feature, task or Linear issue inside an existing project."
---

# Project

Project management for a workspace. A project is a project inside the workspace: a Linear
project or team, a Slack channel and usually a repo. The workspace structure says which.

## Subcommands

| Subcommand | What it does |
|---|---|
| `new <name>` | Start a new project: Steps 1–8 below |

No subcommand, or an unknown one: show this table and stop.

`new` takes the project name. No name: ask the user for it. Do not invent one.

## Finish the whole setup (MUST FOLLOW)

`new` is done only when the project works end to end, not when its names exist:

- the Slack channel and the Linear project or team, set up as Steps 4–5 say;
- a repository with a runnable skeleton: it builds, its tests pass, CI is green on the
  default branch, and it has the marker file of its language (Step 6);
- the running service on its target host, when the user asked for one (Step 6);
- the registry entry with an automatic deploy (`job` and `check`), and the Linear Agent
  guidance pasted (Step 7);
- when the workspace runs autopilot: the service, where it runs, accepts the project and
  its repo, so an issue of the project starts a run (Step 7).

Do every step yourself with the servers, `gh`, ssh and the browser you have. Never end with
a "left for you" list. Only these stay with the user, each with the reason: a secret only
the user knows (their own password, a 2FA code), a product decision, and a step that needs
the user's payment or legal consent. Move every other token yourself, unseen
(`sadensmol-slack` → *Set up a Slack app for a bot*, step 5). A step that failed is not done: fix it, or stop and name the blocker.

## Registry

Every workspace keeps its names in a local registry in `.workspace/` of the workspace folder.
It is local only and never committed (`.workspace/` is `chmod 700`, each file `chmod 600`).
`sadensmol-workspace new` sets it up once, when the workspace is created; `new` below adds one
project file.

```
.workspace/
├── settings.json             # the workspace
└── projects/
    ├── <project1>.json       # one file per project
    └── <project2>.json
```

| File | Keys |
|---|---|
| `settings.json` | `company` (the workspace name), `agterm_workspace`, `slack.workspace`, `linear.workspace`, `linear.team` (the shared team), `linear.statuses.<phase>`, `linear.default_label` |
| `projects/<project>.json` | `slack_channel`, `linear_team`, `linear_project` (required when projects share a team), `priority` (optional: see *Priority and memory*), `auto_merge` (optional `true` or `false`: merge each ready PR at once, with no buttons), `auto_fix` (optional: a bug that the control room files in a test thread starts its fix run at once, with no **Fix** click), `auto_test` (optional: when a run's merge is live, start the test of the default branch at once, with no **Test** click); the same three keys in `settings.json` are the defaults of every project, `repos[]` (`name`, `default_branch`, `deploy`: see *Deploy of a repo*; optional `test`, `qa_memory_mb`, `test_memory_mb`), and the project's own settings, tokens and secrets |

- `scripts/registry.py check` validates both. `registry.py products` / `repos` list the
  projects. `registry.py get <key>` reads `settings.json` only.
- Never print a project file whole, and never print a secret key's value.
- A file or key is missing: stop, name the key and the file. Never guess a value.

### Deploy of a repo

Every repo needs `deploy`. It says how a merge of the repo goes live. Autopilot ends a run
only when the merge is live.

| Key | Meaning |
|---|---|
| `job` | The CI job on the merge commit that publishes the artifact. |
| `check` | A shell command that exits 0 when the merge commit is live. `{sha}` and `{short_sha}` (7 characters) are replaced first. Example: `ssh <host> '<cmd>' \| grep -q {short_sha}`, or `curl -fsS https://<host>/version \| grep -q {short_sha}`. |
| `timeout_minutes` | Optional, default 60. How long after the merge the job and the check may take. |
| `manual` | The repo has no automatic deploy. The text says how a person deploys it. |

`manual` stands alone. Without it, `deploy` needs `job`, `check` or both. Example:
`"deploy": {"job": "deploy", "check": "curl -fsS https://<host>/version | grep -q {short_sha}"}`.

### Test of a repo

Optional. A repo that must be installed and started before a person can try it gets `test`. Autopilot then
puts a **Test** button on the PR card of the repo. `start`, `stop` and `url` are required.

| Key | Meaning |
|---|---|
| `start` | A shell command, run in a checkout of the PR head. It builds and starts the app. |
| `stop` | A shell command, run in the same checkout. It stops what `start` started. |
| `url` | Where a browser opens the started app (`http://` or `https://`). Autopilot waits until it answers. |
| `check_url` | Optional. Where autopilot itself reaches the started app, when `url` does not route from the service (for example a service in a container on the host of `url`). Autopilot then waits on `check_url`, and the browser still opens `url`. |

Example: `"test": {"start": "make run", "stop": "make stop", "url": "http://<host>:18000"}`.

### Priority and memory

Autopilot decides from measured memory which QA steps and owner tests run at the same time.

| Key | Meaning |
|---|---|
| `priority` | Store this nonsecret project policy in its registered primary/default-branch repository's `.autopilot/config.json`: `{"priority":"normal"}`. Accepted values are `highest`, `high`, `normal`, and `low`. The local registry key is a visible migration fallback only; repository policy wins and adoption removes that legacy key. Change it with `autopilot project-priority <project> <level>`. Lowering requires explicit owner intent plus `--allow-downgrade --reason "<nonsecret reason>"`. An issue-only request never changes unrelated project policy. |
| `qa_memory_mb` | Optional, on a repo: the measured peak memory in MB of its red proof, gate and QA checks. |
| `test_memory_mb` | Optional, on a repo: the measured peak memory in MB of the owner's test of the repo. |

Repository policy uses the single registered repo's primary checkout on its declared default branch, never a run branch.
Multiple registered repos require an explicit source decision; never choose the first one.
Missing or invalid adopted policy retains the last proven priority and reports an error.
Keep credentials, machine paths, and measurements local.
New or changed policy remains pending publication until the owner authorizes its commit and push.

Autopilot measures and writes both memory keys itself. A QA step is measured by the memory
of its own processes, so a repo without a figure counts as 1024 MB and runs beside other
steps. An owner's test without a figure runs alone once. The service stores each peak and
raises a figure when a later run needs more. A higher priority always wins: a waiting run
parks lower runs, gates included, when it needs their memory. Set a figure by hand only
from a real measurement.

# `new` — start a new project

## Step 1 — resolve the workspace structure

1. The agterm workspace name gives `<workspace>`.
2. Workspace `(unknown)` or no agterm: use the local routes file, as in `sadensmol-task` →
   Step 2.
3. No match: stop. Ask which workspace the project belongs to.

When a `<workspace>-<workspace>` skill exists (workspace `acme` → `acme-acme`), load it and read
its *Workspace structure* and *Add a new project* sections. Else the structure is the
defaults: the registry (`.workspace/settings.json` and `.workspace/projects/<project>.json`), read with `scripts/registry.py`,
`sadensmol-linear` → *Defaults* and `sadensmol-slack` → *Defaults*. These are the source for
every name, key and channel below. When a `<workspace>-project` skill exists and it is not this
skill, load it too: its steps replace Steps 4–8 of this skill.

## Step 2 — check the workspace settings

Walk up from the cwd to the first folder that holds `.workspace/`. Read
`.workspace/workspace.json`. Print key names and booleans only, never values.

| Key | Check |
|---|---|
| `linear.server` | its tools are in this session |
| `browser.server` | its tools are in this session |

- A key or the file is missing: stop. Name the key and the file path.
- A server is missing from the session: stop and say so. Never borrow another server.
- Call Linear `whoami`. The workspace must be the one the workspace skill names. Else stop.

## Step 3 — derive the names and check for collisions

The workspace structure says what a project is in Linear: its own **team**, or a **Linear
project in a shared team** (`linear_team` and `linear_project` of the registry's project files). Take the
Linear names (team name and key, or the shared team and the Linear project name), the channel
name and the repo name from it. Then:

- Linear, project = team: list the teams. A team with the same name or key exists: stop and
  say so.
- Linear, project = Linear project: list the Linear projects of the shared team. A Linear
  project with the same name exists: stop and say so.
- Slack: open the Slack workspace in the browser and search the channel name. It exists:
  stop and say so.
- The project's clone is `<workspace folder>/<project>`, inside the base directory (`sadensmol` →
  *One base directory per workspace*). A clone outside it is not allowed: stop and say so.
- GitHub: the repository is `github.com/<workspace>/<project>`, unless the workspace skill names
  another owner. Load `sadensmol-github`. Check the repository with `gh repo view
  <workspace>/<project>`, and the local clone `<workspace folder>/<project>` (the workspace
  folder holds `.workspace/`).
  - It exists: the project is for an existing repository. Use it, and say so in the plan.
  - It does not exist: ask the user. Create it (private or public), use another existing
    repository (the user gives `owner/name`), or no repository now.

Show the user one short plan: the Linear names (team and key, or the Linear project in the
shared team), the channel, the workspace settings it copies, and the repository (existing, to
create, or none). Ask for a yes before the
first write. The writes are visible to the whole workspace.

## Step 4 — Slack: create the project channel

Use the browser server from Step 2 only. In the workspace's Slack workspace:

1. Create the channel `#<project>`. Public, unless the workspace skill or the user asks for
   private.
2. Post `/invite @Linear` in the channel. The bot must be a member for linkbacks and routing.
3. When the workspace runs autopilot (`.workspace/autopilot/` exists), also post
   `/invite @autopilot`. The service does not start when a project channel lacks its bot.
4. Check: the channel shows in the sidebar, and each invited bot is in its member list.
5. When the workspace runs autopilot, check the scopes of its bot token. The installed app
   must grant every bot scope of the service's manifest (`sadensmol-autopilot` →
   `service/deploy/slack-manifest.yaml`). The `x-oauth-scopes` response header of
   `auth.test` lists the granted scopes; print only that header, never the token. A scope
   is missing: add it in the app's *OAuth & Permissions* → *Bot Token Scopes* with the
   browser server, click *Reinstall to <workspace>*, allow it, and check the header again
   where the service runs. A missing scope fails only the feature that needs it (a voice
   answer upload needs `files:write`), so no other check finds it.

Create the channels that the workspace structure gives a project. Create none for a feature
unless the structure says so.

## Step 5 — Linear: create and set up the project

Follow the variant the workspace structure names.

### Project = Linear project in a shared team

1. Create the Linear project with the Linear MCP (`save_project`): name = project name, team =
   the shared team, status started, lead `"me"`. The summary names the repo and the channel.
2. Project page > bell (*Setup project notifications*) > Slack: send the notifications to
   `#<project>`. Use the browser server from Step 2. The shared team itself keeps no team
   Slack channel, or it would get every project's issues.
3. Settings > Integrations > Slack > *Project channels*: it must be off, so Linear creates no
   extra channel for the Linear project.
4. Check with the Linear MCP: the Linear project exists in the shared team.
5. Check the statuses of the shared team (list issue statuses): every name in
   `linear.statuses` of `settings.json` exists. A gap: add it in Team settings > Workflow
   with the browser, or name it to the user. Autopilot does not start with a missing status.

### Project = team

Linear MCP cannot create a team. Use the browser server from Step 2.

1. Settings > Teams > create team. Name = project name, key = the key from Step 3.
   When the form offers to copy settings from a team, pick the reference team the workspace
   skill names.
2. Team settings > Notifications > Slack: send the notifications to `#<project>`.
3. Settings > Integrations > Slack > *Project channels*: set it as the workspace structure says.
   When features get no channel, it must be off. Else Linear creates a `p-<project>` channel
   for each new Linear project.
4. Check with the Linear MCP: the team exists with the key. Its statuses (list issue statuses)
   match the reference team. A gap: fix it in the browser, or name it to the user.

## Step 6 — GitHub: the project repository

Do what the user chose in Step 3:

- Existing repository: when the local clone is missing, clone it to
  `<workspace folder>/<project>`.
- Create: `gh repo create <workspace>/<project>` with the visibility the user chose. Then clone
  it to `<workspace folder>/<project>`. When the name or the visibility is in doubt, ask the
  user before you create it. A repo under the user's own account follows
  `sadensmol-github` → *Repository names and visibility*.
- No repository: skip it, and say so in Step 8.

Check: `gh repo view` finds the repository, and the `origin` of the local clone points to it.

### Make the repository runnable (MUST FOLLOW)

A new or empty repository (no commit on its default branch, or no build, tests or CI) gets
a runnable skeleton now. Autopilot refuses every run on a repo without the marker file of its
language (`go.mod`, `package.json`, `pyproject.toml`, `setup.py` or `requirements*.txt`).

1. **Pick the template.** The user names a project to copy ("like <other project>"): use
   its language, layout, `Makefile`, container build, CI workflow and deploy files. Else take
   the closest project of the workspace. None: ask the user for the language and the target
   host.
2. **Write the skeleton.** The entry point with a `version` command and a version endpoint
   when it is a service, the config, tests, the `Makefile` targets of the template, the
   container build, CI (test, secret scan, the artifact on the default branch), the deploy
   files of the target host, the ignore files and a short `README` (run, test, deploy,
   where the secrets live). Keep only the parts the skeleton uses: the features come as
   issues.
   Add the project memory: `AGENTS.md` says what the project is and holds every lasting rule
   of the user's request (a style, the music, the language of the texts, the platforms), one
   line each. `CLAUDE.md` starts with the line `@AGENTS.md`. Autopilot keeps both up to date
   (`sadensmol-autopilot` → `references/run.md` → *Project memory*), and its first run adds
   them to an existing repo that lacks them.
3. **Check it locally.** Build, test, build the container image and call its version
   endpoint, run the secret scan.
4. **Commit and push** the skeleton as the first commit of the default branch. The user's
   setup request is the consent for this one commit. Wait until CI is green.
5. **Deploy it** to the target host the way the template does, with the secrets folder
   (mode 700) and an empty env file (mode 600) that the deploy needs. Check that the
   running service answers with the pushed commit.

## Step 7 — register the project and hand it to autopilot

Find out how each repo deploys (MUST FOLLOW). A repo from Step 6's skeleton uses its CI
artifact job and its version check. For an existing repo, read its CI workflows (for example
`.github/workflows/`), its `Makefile`, its compose files and deploy scripts, and its `README`.
Find the job that publishes the merge commit, and a command that proves the commit is live (a
version endpoint, an image tag, a file on the host). Write them as `job` and `check`
(*Deploy of a repo*). Run the `check` once from the place where it runs (the host of the
autopilot service, which can be a remote box), with the current commit: it must exit 0.
Write `manual` only for an existing repo that has no automatic deploy and that the user does
not want one for. Never write `manual` for a new repo. You cannot tell: ask the user.

Then register the project. A workspace skill's *Add a new project* names its own places. The
default is one registry entry, `registry.py add-product`, with one `--deploy
<repo>=<deploy JSON>` for each `--repo`. The task scripts and the autopilot
service read the registry, so no skill or script changes. Add a line to the router's local
routes file only when the new repo needs its own route.

Then render the Linear Agent guidance (`registry.py render-guidance`) and paste each block
into its Linear field yourself, with the browser server from Step 2. Reload the page and
check that it saved.

Then, when the workspace runs autopilot (`.workspace/autopilot/` exists), make the service
accept the new project where it runs. When it runs on a remote box (`sadensmol-autopilot` →
`references/remote.md`), the box holds its own registry copy and its own clones, and run
every command below on the box:

- **Copy the project file to the box yourself (MUST FOLLOW).** `/autopilot remote` moves
  `.workspace/` into the box only when the box has none. A project file added later never
  reaches the box by itself, and the service then ignores every message in the channel. Copy
  `projects/<project>.json` into the box's `.workspace/projects/` (mode 600), and copy it again
  after every later change to it.
- Clone the repo into the box's workspace folder.
- Any text in the project file that a run reads (a `manual` deploy, a `check`) names no path
  of one machine only. A `check` runs on the box.

`<settings>` is `<workspace folder>/.workspace/autopilot`:

1. `autopilot check-config --settings "<settings>"` → `OK`.
2. `autopilot check-linear --settings "<settings>"` → the team, the Linear project and the
   statuses exist.
3. `autopilot check-products --settings "<settings>"` → a `#<project>` line, with every part
   `ok`: the channel exists and has the bot, and each repo is a checkout with a usable
   profile. No `#<project>` line: the registry where the service runs lacks the project file.
   `no usable profile`: intake refuses every request of the project, because the gate cannot
   test the repo. Add the marker file and test setup the repo lacks (Step 6). A repo whose
   code and marker file are in one subfolder: set `"profile_overrides": {"dir":
   "<subfolder>"}` on the repo (`sadensmol-autopilot` → `references/testing.md`). A repo with
   no code at all: ask the user how its runs are tested.

A check fails: fix the cause it names, then run it again. The service reads the registry only
at start: when it runs (`autopilot ping` → `pong`), restart it yourself with `autopilot
restart` where it runs (`sadensmol-autopilot` → `references/control-room.md` → *Restart from
another session*). Wait for `pong` from the new process. Its log line `serving <n>
channel(s)` must count every project file of that registry.

Last, when the user's request names work for the project, or the setup created issues for
it, start the first one with `autopilot start <KEY>` and check that the run starts.

## Step 8 — explain how the new project works

End with a short answer in chat. Build it from the workspace structure, with the real names:

- What the project is in Linear, in Slack and in git (for example: a Linear project in team
  `<TEAM>`, a channel, a repo).
- What a feature is in Linear (for example: a milestone inside the Linear project), and
  where issues go.
- Where a feature is discussed in Slack (for example: the thread under its feature-request
  message in the project channel, with no channel of its own).
- The issue key format `<KEY>-<n>`, and the branch rule of the Linear skill (when projects
  share a team, the key does not name the project: the issue's Linear project does).
- Every user links their personal Slack account in Linear, or `@Linear` refuses them.

List what you created, with links. Name only the items that *Finish the whole setup* leaves
with the user, each with its reason.

## Browser notes

- A click that times out while "waiting for element to be stable", and
  `document.visibilityState` is `hidden`: the browser window is hidden, and the page stops
  its animation frames. Add an init script that makes `visibilityState` return `visible`
  and runs `requestAnimationFrame` callbacks on a timer, reload the page, then click from a
  page script with pointer events. Never ask the user to show the window.
- Linear settings toggles are hidden checkboxes. When a click on the toggle fails, click the
  input from a page script. Reload the page and read the state again to check it was saved.
- Never take a token, cookie or session value from a page.

## Common mistakes

| Mistake | Fix |
|---|---|
| A Slack channel per feature | Follow the workspace structure. It usually has one channel per project. |
| Linear *Project channels* left on | Check it in Step 5. It creates a `p-` channel per Linear project. |
| A team without the copied statuses | Compare the statuses with the reference team in Step 5. |
| The guidance edited in Linear only | Change the registry or `references/agent-guidance.md`, render, then paste. |
| The claude.ai Linear connector used | Use only `linear.server` from `.workspace/workspace.json`. |
| An empty repo left with `deploy: manual` | Write the skeleton (Step 6), then register its CI job and version check |
| Autopilot checks pass on the Mac only | Run them where the service runs; a remote box has its own registry and clones |
| The project file written on the Mac only | Copy it to the box registry; `check-products` there must print the `#<project>` line |
| `check-products` with no line for the new project counted as a pass | A missing line is a failure: the service does not serve that channel |
| A "left for you" list of steps you can do | Do them: paste the guidance, restart the service, deploy, start the first issue |
