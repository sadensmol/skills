# `new` — shared behaviour (the workspace skill adds its layout and hooks)

**Triggers:** "task new", "new task", "start task", "task <branch-name>", "create
worktree(s)", "task new <branch> --pair".

`new <branch>` and a bare `<branch>` are the same. The workspace's `new-task.sh` does the
work:

```bash
bash <workspace-skill-dir>/scripts/new-task.sh <branch> [--base <branch> | --base <repo>:<branch>]... [--harness claude|antigravity] [--pair [--provider openai|google|claude|google-opencode] | --single]
```

**Harness.** The task session runs Claude Code or Antigravity (`agy`). `--harness` picks
it. Without it, a re-opened pair keeps the writer it recorded, a caller inside `agy`
(`ANTIGRAVITY_AGENT=1`) gets `agy`, and every other caller gets Claude Code.

- **Branch does not exist** → cut a new branch and worktree(s), refresh deps per the
  workspace, open the session, seed `task plan` (per the workspace's auto-plan rule).
- **Branch or worktree already exists** → reuse it: no new branch, open or select the
  session. This path stashes, fetches and rebases each repo. `task switch` passes `--open`
  to skip that and every other repo step (`references/status.md` → *`switch`*).

## Mode (MUST FOLLOW)

**A task started on Multica gets no mode question.** The user's rule (2026-12-14): "you
should not ask about single or pair mode when you start task on multica! since your
session is only read status session, nothing else!" Its session is the orchestrator of the
standard flow run on Multica: it edits no code (`references/delegate.md` → *The flow*).

When `new` is about to create the worktree (`<root>/.worktrees/<branch>/` does not exist)
and the user has not explicitly chosen `--pair`, `--single`, or a mode in words, ask
the user to choose **Single** or **Pair** through `ask-user`. Wait for the answer before
creating worktrees or launching agents. Never infer the mode from another task or choose
a default. This setup gate precedes the task's *Autonomy* rules. Pass the matching flag
and name the mode in the start line. The first run records
the mode — `.pair/config.json` at the base means pair, no `.pair/` means single — and
every later open reuses it without asking (`switch`, `new <existing>`, a re-run after a
closed session). `--single` is an explicit answer and never removes `.pair/`. Pair
mechanics: `references/pair-mode.md`.

**Pair provider.** A Claude Code writer gets a reviewer of another kind. When the user chose Pair (or
`--pair`) for a worktree whose `.pair/config.json` does not exist yet, and has not named
a provider, ask the user once through `ask-user`: **pair with OpenAI (OpenCode)**, **pair
with Google (agy)** or **pair with Claude Code**. Run
`python3 -I <sadensmol-task-skill-dir>/../status/scripts/status.py` (`sadensmol-status`) first, and put each provider's line
(percent left and reset time per limit window, or `unavailable (…)`) into the description of
its option, so the user picks by the quota left. Pass the answer as `--provider openai`,
`--provider google` or `--provider claude` to `new-task.sh` with `--pair`; without `--pair`
the script refuses it. OpenAI runs the reviewer in OpenCode. Google runs it in Antigravity
(`agy`), on the Antigravity quota of the Google plan. Claude Code runs it in a second Claude
Code (`claude-opus-5-5`, effort `high`), also beside a Claude Code writer. `--provider google-opencode` runs it in OpenCode on Google (`google-ai-plan`)
instead: use it only when the user asks for exactly that. An Antigravity writer gets a
Claude Code reviewer, so do not ask it. A pair that already exists keeps its
recorded provider: do not ask again. `pair.py init` checks the OpenCode Google sign-in
(`google-opencode`) before the session opens, and the launch line checks the `agy`
sign-in; on a missing sign-in, show its one line to the user and stop.

## Terminal session

An agterm session named `<task id> <descriptor>` — the task id plus the branch
descriptor after the `<prefix>-<n>-` part (`abc-12-be-fix-thing` → `ABC-12
be-fix-thing`); fallback: the whole branch basename. Created with

```bash
agtermctl session new --cwd <worktree-base> --after "$AGTERM_SESSION_ID" --no-select --command "zsh -lc '<harness> …'"
```

The anchor places it in the current session's workspace, directly below it. **`--no-select`
is required (MUST FOLLOW):** the session opens in the background, and the user's focus never
moves to it. An existing session with that name is reused and is not selected either. The script then sets the title-bar context
to the task id (`agtermctl session context <ID> --target <id>`) and flags it
(`agtermctl session flag on --target <id>`), so the flagged view lists every live task
(agterm 0.26.0+, best-effort). It also tints the row with the workspace's color
(`agtermctl session tint <color> --target <id>`, agterm 0.39+, best-effort; the workspace
skill's `new-task.sh` names the color), and `pair.py respawn` carries the tint over. `cleanup-task.sh` mirrors this naming to close it.

## Budget line

After the session opens, show the task budget (`references/task-session.md` → *Task budget*). Never ask the user
for it:

```bash
python3 <sadensmol-task-skill-dir>/scripts/budget.py show --base <worktree-base> --create
```

The script creates each missing role budget on the harness its launcher recorded (the pair
config, or `.task-stage` of a single session), and prints one `Budget <role> (<plan>): limit
<p>% of the week ($<part of the plan price>) · used …` line per role, then its notes. Show the
lines as they are: never restate them in API dollars or tokens. Add these lines to the start line. On `no harness recorded`, run it again with
`--harness <claude|antigravity|opencode>`: the harness `new-task.sh` started, never a guess. Any
other failure prints one error line: add that line instead and go on.

## Task autonomy

Claude Code launches with `--dangerously-skip-permissions` and the appended task-flow
prompt. Antigravity launches with the line `pair.py agy-command` prints
(`references/pair-mode.md` → *The agy start line*): `ensure-agy.sh --require-login`
first, then `agy --dangerously-skip-permissions` on the stage model, with the first prompt
and the task-flow prompt after it in `-i`. OpenCode (`OPENCODE=1`, where the workspace supports it) launches through
`pair.py opencode-run --session <id> --prompt <first prompt>` (`task plan`, or a resume
prompt), so it never sits on its start screen. `opencode-run` waits until the server lists
the session's agent at its folder, sends the first prompt through the server (a `/name
args` prompt through the command route, once the command is listed), and then starts
`opencode --auto --session <id>` in the physical folder, with no `--prompt`: the 2.5.1
terminal sends its own `--prompt` on the agent it picks itself (the first of its list while
the folder still loads, `build`) and switches the session to it. The launch line carries the
stage (`references/task-session.md` → *Stages*): Claude Code the
flags `pair.py claude-args` prints (`--session-id`/`--resume`, `--model`, `--effort`),
Antigravity the `--model` and `--conversation <id>` in the `agy-command` line,
OpenCode the `--session <id>` that `pair.py opencode-args` prints. OpenCode 2 has no start
flag for the agent or the model, so `opencode-args` first creates the session on the
stage profile (agent `planning` in PLAN, `main` in IMPL, with the stage model and
variant) through `opencode api`, at the physical path of the worktree base, and records
its id. A recorded session resumes; after a stage change `opencode-args` switches it to
the new agent and model first; a recorded session that no longer exists is replaced by
a new one on the profile, with a one-line note. An OpenCode 1 binary gets one message:
OpenCode 2 is required. In pair mode the OpenCode reviewer has no port either: `pair.py
init` writes the task's OpenCode config to `.opencode/opencode.json` at the base (the
reviewer agent and the pair plugin), and `pair.py launch` creates the reviewer session
before its pane starts with `opencode --auto --session <id>`. The workspace `new-task.sh` also answers `--print-command`, the writer
start line that `pair.py stage` uses. Both resolve routine questions alone and ask the
user only at the three points of `references/task-session.md` → *Autonomy*: the plan gate, the pre-PR diff
gate, and a critical decision.

These permission flags do not select the Autopilot flow. Keep `Workflow: task` in launch
and subagent prompts; Autopilot workers run only through their own service.

## Fresh from remote (new worktrees)

A new worktree starts on the **remote** tip of its upstream — the repo's default branch,
or `origin/<base-branch>` when stacked — via `git fetch` + `git worktree add -b <branch>
<path> origin/<upstream>`. Never a stale local ref, never the source tree's uncommitted
changes; the source checkout is left untouched. An existing remote branch is preferred
over a stale local copy; a local ref is the last resort.

## Sibling tasks — check the overlap before the start (MUST FOLLOW)

When the issue has a parent story with other open sibling tasks, list the packages each
open sibling's plan or PR changes before you create the worktree. An overlap with this
task's ticket → say it in one line at the start, and stack the task on that sibling's
branch (`--base`, below) or start it after that sibling merges. Ask only when the order
is not clear. (The user's choice, retro 2026-12-19: seven parallel Redline tasks on the
same game-crash packages hit repeated merge conflicts and reviewer quota errors.)

## Base branch — a stacked task

`--base` starts the task off another task's branch. Repeatable, in two forms:

- `--base <branch>` — one branch for every repo of the worktree.
- `--base <repo>:<branch>` — that repo only (`:` cannot appear in a git ref, so the form
  is unambiguous). Used when the base task's PRs sit on different branches per repo.

A value is always a plain branch name (no `origin/`, no PR number). Prose forms mean the
same: "based on `X`", "on top of `X`", "stacked on `X`", "parent branch `X`", "parent
task `X`". Everything after the branch token that is not a recognised flag is context,
never part of the branch name. The workspace skill turns what the user gave into `--base`
values before it runs the script:

| The user gave | `--base` values |
|---|---|
| a plain branch | `<branch>` |
| a PR number or URL | `<repo>:<headRefName>` for that PR's repo (`gh pr view <pr> --json headRefName -q .headRefName`) |
| a tracker task — key or URL (Linear, Jira) | one `<repo>:<headRefName>` per repo, from *Based on a task* below |

Per repo:

- Repo **has** `origin/<its base>` → its worktree is cut off it, and re-opening rebases
  onto it instead of the default branch.
- Repo **has no base**, or its base is not on origin → its default branch, with a
  `NOTE:` line.

So one worktree can be stacked in some repos and plain in others — expected. If **no**
repo has its base, the script warns and nothing is stacked; that is almost always a
typo.

### `.task-base` — the per-repo base record

The script records every repo of the worktree, stacked or not, in
`<worktree-base>/.task-base`: the worktree base, outside every repo, never committed.
It is git-config format, one section per repo; `scripts/task-base.sh` (this skill)
documents every key and holds every read and write — never parse or edit the file by
hand:

```ini
[repo "<repo>"]
    default   = main          # the repo's default branch
    base      = <branch>      # requested base (stacked task); absent → none
    stacked   = true          # the base is on origin and the branch follows it
    upstream  = <branch>      # what the branch follows and its PR targets
    forkPoint = <sha>         # the origin/<upstream> commit the branch sits on
    baseTask  = <KEY>         # base task (optional)
    basePr    = <url>         # the base branch's PR in this repo (optional)
    pr        = <url>         # this task's PR in this repo, set by `finish`
```

```bash
. <sadensmol-task-skill-dir>/scripts/task-base.sh
tb_migrate <wb>                        # an old one-line-per-base file → sections (idempotent)
tb_plan <wb> <repo> <dir> [<default>]  # resolve stacked/upstream from `base`; prints the upstream
tb_mark_fork <wb> <repo> <worktree>    # after creating a worktree: record forkPoint
tb_sync <wb> <repo> <worktree>         # rebase onto origin/<upstream> via forkPoint; moves forkPoint
tb_reanchor <wb> <repo> <worktree>     # base merged → follow the default branch again
tb_diff_base <wb> <repo> <worktree>    # the commit this task's own changes start from
tb_get / tb_set <wb> <repo> <key> [<value>];  tb_show <wb>
```

- A re-run with `--base` replaces every repo's `base` (and clears `basePr` /
  `baseTask`); a re-run without it keeps the record.
- **Re-open rebases through forkPoint**, never with a plain `git rebase
  origin/<upstream>`: a force-pushed base, or a base squash-merged and deleted, then
  replays only this task's commits. A base gone from origin turns the repo back to its
  default branch (`tb_plan` says so in a `NOTE:`).
- After `new` resolved a base from a PR or a task, record it per stacked repo:
  `tb_set <wb> <repo> basePr <url>` and `tb_set <wb> <repo> baseTask <KEY>`.
- A task found to be stacked after it started: `tb_set <wb> <repo> base <branch>`, then
  `tb_plan` and `tb_sync` for that repo.

Git/gh mechanics and stack registration: `sadensmol-github` → "Stacked Pull Requests".

### Based on a task — stack on that task's PRs, per repo (MUST FOLLOW)

When the base is a tracker task ("task new X based on ABC-12", `--base ABC-12`, a tracker
URL), the base is that task's **PRs**, not a branch named after its key. A task's PRs
often live on a branch with another key or no key, and on a different branch in each
repo. So never resolve the key with `git ls-remote | grep <KEY>`. Before you create
anything:

1. **Fetch the base task** through the workspace's tracker skill. Collect every GitHub PR
   URL linked to it (`github.com/<owner>/<repo>/pull/<n>`): Linear → the `attachments`
   of `get_issue`; Jira → `GET /rest/api/2/issue/<KEY>/remotelink` (the `object.url`
   values). The tracker cannot be reached → say so and stop; never guess a base.
2. **Search GitHub as well**, in every repo of this worktree (the workspace skill lists
   them) — PRs whose title or body name the key are not always linked:

   ```bash
   gh pr list --repo <owner>/<repo> --state all --search "<KEY>"      --json number,url,state,headRefName,baseRefName,title
   ```

   Keep a search hit only when its title, body or branch names the key. Merge it with
   the tracker links by URL. Drop PRs in repos that are not part of this worktree, and
   name them in the report.
3. **Pick one base per repo**, by state:

   | The repo's PRs for the base task | Result for this repo |
   |---|---|
   | one OPEN PR | stacked: `--base <repo>:<its headRefName>` |
   | several OPEN PRs | ask (`ask-user`) which one; never guess |
   | only MERGED PRs | not stacked: the work is in the default branch already |
   | only CLOSED unmerged PRs | ask: stack on the abandoned branch, or start off the default branch |
   | none | not stacked |

   An OPEN PR that targets another branch than the repo default is a stack already: stack
   on it too and say so. Ignore MERGED and CLOSED PRs when an OPEN one exists.
4. **Report the chain before creating anything**, one line per repo:
   `<repo>: <KEY> → <PR url> (<headRefName>)` or `<repo>: not stacked (<reason>)`.
   No repo is stacked → say so and ask whether to start off the default branches or to
   stop.
5. **Run the script** with one `--base <repo>:<headRefName>` per stacked repo.

`finish` then opens each repo's PR against its own base and registers the GitHub stack
per repo (`references/finish.md` → *Stacked repos*).
