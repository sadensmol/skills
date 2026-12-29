---
name: sadensmol-task
description: "Task/worktree flow: /task dispatches to [workspace]-task or runs generic subcommands. Use for '/task' or 'task [sub]': new, plan, list, status, switch, pair, fresh, budget, changes, discuss, zed, code, console, review, reviewc, reviewd, reviewq, reviews, reviewt, finish, cleanup, pull, help, multica; 'new task', 'create worktree', 'show changes', 'review decisions', 'delegate to Multica'."
---

# Task (dispatcher)

`/task` is the single visible task entry across the personal plugins. Each workspace's
`<workspace>-task` skill is hidden from the `/` menu (`user-invocable: false`) and is
reached through this dispatcher, or loaded directly through `load-skill`.

**Task session rules (MUST FOLLOW).** Before `new`, `plan`, `finish`, `fresh` or any step
inside a task session, read `references/task-session.md`: pair mode, session branches and
stages, the logs, infra, tests, stories, autonomy, budget, guards, the gates, migrations and
docs. A tool refused with `TASK BUDGET STOP`, or a `BUDGET:` note of a stopped reviewer: show
the user that message's choices in the main session and end the turn; never raise a budget
(*Task budget* there). Never end `review`, `changes`, `status`
or `finish` by proposing `cleanup` while work remains (*Never suggest cleanup* there).

**This skill holds the default task flow and knows no workspace (MUST FOLLOW).**
The default flow lives here: `## Subcommands`, `references/defaults/` and the
`scripts/` it names. It serves any workspace with no `<workspace>-task` skill, with the names
of that workspace's registry (`.workspace/settings.json` and `.workspace/projects/<project>.json`). No workspace, repo, path, tracker or
issue prefix appears here. It resolves everything at runtime, handles its own subcommands from the cwd
alone, and passes anything that needs repository knowledge down to the workspace skill.
Logic that special-cases another workspace belongs in that workspace's plugin.
To add a new workspace, read `references/adding-a-workspace.md`.

## Workflow identity (MUST FOLLOW)

`/task` and its workspace scripts run the task flow. They never run Autopilot missions.
Keep this identity in every subagent brief. Use `planner-subagent` for task plans and
never select an `autopilot-*` agent. Autopilot's service, QA manifests, engine waves and
result-file protocol are not task prerequisites. Permission flags and autonomous work
do not change the workflow. A role mismatch is a harness installation fault, not a reason
to ask the user for a fallback agent or to skip a task gate.

## Step 1 — detect the workspace (the agterm workspace decides first)

```bash
echo "--- agterm workspace ---"
if [ -n "${AGTERM_WORKSPACE_ID:-}" ] && command -v agtermctl >/dev/null 2>&1; then
  agtermctl tree --json 2>/dev/null | python3 -c "import sys,json,os;d=json.load(sys.stdin);w=os.environ.get('AGTERM_WORKSPACE_ID');print(next((x.get('name') for x in d.get('result',{}).get('tree',{}).get('workspaces',[]) if x.get('id')==w),'(unknown)'))" 2>/dev/null || echo "(unknown)"
else
  echo "(not in agterm)"
fi
echo "--- cwd ---"; pwd
```

The workspace name, when present, is authoritative: a session lives under a workspace
named after it, which stays right even when the cwd wandered (for example into
a `work_<workspace>` skill-source checkout).

## Step 2 — resolve to a workspace skill

You need the plugin namespace `<workspace>`, which gives `<workspace>-task`. In order:

1. **agterm workspace name** → `<name>-task` directly, when that skill is installed. When it
   is not installed (or it is this dispatcher itself), the workspace uses the **default flow**:
   run the delegated subcommands here, from `## Subcommands`, and load no other task skill.
   The default flow needs the registry: no `.workspace/settings.json` above the cwd → stop,
   name the file.
2. **cwd, via the local, unpublished routes file** (when the workspace is `(unknown)` or
   `(not in agterm)`):

   ```bash
   pwd | sed 's|/work_|/|g'                          # normalize a work_<workspace> skill-source checkout
   cat ~/.agents/sadensmol-router-routes.json 2>/dev/null || cat ~/.claude/sadensmol-router-routes.json 2>/dev/null
   ```

   A JSON array of `{ "cwd": "<substring>", "skill": "<plugin>:<skill>" }`. Take the entry
   whose `cwd` appears in the normalized path; the part before `:` is `<workspace>`. When
   several entries match, a route to a workspace skill (a namespace other than `sadensmol`)
   always beats a route to a `sadensmol-*` skill, so drop those. Of the entries left, the
   longest `cwd` (the most specific match) wins.
3. **No match → stop.** A personal session, an unknown workspace, a namespace with no
   `-task` skill, or a route that resolves to `sadensmol` itself (this dispatcher — you
   would loop) all mean: `/task` needs a known workspace. Say so and ask which workspace;
   never guess. The one exception is a folder with a registry `.workspace/settings.json`
   above the cwd and no workspace route: it uses the default flow, as in rule 1.

## Step 3 — handle here, or delegate

**Handled here.** Read the reference when the subcommand runs, and follow it:

| Subcommand | Read now |
|---|---|
| bare `/task` (no args), `help` | `references/help.md` |
| `zed`, `code`, `console` | `references/editor-console.md` |
| `review` (and "open plannotator" / "open annotate") | `sadensmol-review` → `references/diff.md` |
| `changes` ("show changes") | `references/changes.md` |
| `discuss [topic]`, and the lines `task discuss #<n> question …` and `task discuss #<n> decided: …` | `references/discuss.md` |
| `reviewc` ("review the codebase") | `sadensmol-review` → `references/reviewc.md` |
| `reviewd` ("review decisions") | `sadensmol-review` → `references/decisions.md` |
| `reviewq` ("review questions") | `sadensmol-review` → `references/questions.md` |
| `reviews` ("review the plan steps") | `sadensmol-review` → `references/plan-steps.md` |
| `reviewt` ("open the Linear board") | `references/reviewt.md` |
| `status`, `status --all`, `list`, `switch` (incl. `--pair` / `--single`) | `references/status.md` |
| `pair` | `references/pair-mode.md` → *`pair`* |
| `fresh` | `references/fresh.md` |
| `budget raise [reviewer] <n>%` | nothing: the budget hook applies it before you see it (`references/task-session.md` → *Task budget*) |
| bare `budget` | run `python3 <sadensmol-task-skill-dir>/scripts/budget.py show --base <worktree-base>` and give its lines |
| `new <branch> on multica` (the standard flow run on Multica), `delegate multica [agent]`, `multica [status\|log\|comment\|steer\|takeover\|handback\|cancel\|close]` | `references/delegate.md` |

**`switch` picks an existing worktree, not a session.** It selects the worktree's live
session, or opens one first with the workspace's `new-task.sh <branch> --open`. It never does
git work or setup, so never delegate it to `new`. Follow `references/status.md` → *`switch`*.

**Delegated:** `new`, `plan`, `finish`, `cleanup`, `pull`. Ensure the resolved `<workspace>-task`
skill is loaded (do not reload it when its full instructions are already in context) and
apply the user's **full argument string verbatim** as its args:

- `/task new ABC-1 ABC-2` → `<workspace>-task` with args `new ABC-1 ABC-2`
- `/task finish` → args `finish`. A bare `/task` is never delegated: it is `help`.

Never re-interpret, expand or run a delegated subcommand yourself. The one exception is
the default flow (a workspace with no `<workspace>-task` skill, rule 1 or 3 of Step 2): there
this skill runs them itself, from `## Subcommands` and `references/defaults/`, with the
same full argument string.

**A delegated task.** Before you forward `finish` or `cleanup`, check
`<worktree-base>/.task-delegation.json`. When it exists, read `references/delegate.md` →
*How the other subcommands treat a delegated task* first.

A base on `new` is forwarded verbatim, never interpreted; an issue-tracker URL as the
branch becomes the tracker's real branch name. Before you forward `new` or `plan`, read
`references/delegation.md`.

**Shared phase references for workspace skills.** A workspace's `new` / `plan` / `finish` /
`cleanup` reads the matching shared file in this skill's directory and adds its own
hooks: `references/new.md`, `references/plan.md`, `references/finish.md`,
`references/cleanup.md`. A workspace skill whose scripts need agterm starts every
subcommand with this pre-flight: `[ -n "${AGTERM_ENABLED:-}" ]`, otherwise tell the user
"You need to run Claude inside agterm first." and stop.

## Subcommands

The default flow (a workspace with no `<workspace>-task` skill) runs the delegated
subcommands here: read `references/defaults/subcommands.md` first. A bare `<branch>` (or a
`<KEY>-<n>` issue key / Linear issue URL) means `new`.

## Worktree helpers

`<sadensmol-task-skill-dir>` is this skill's base directory ("Base directory for this
skill" when it loads). `$root`, `$branch`, `$base`, `$WT` and the `real_changes` filter are
in `references/worktree-helpers.md`.

## Quote the question in every answer (MUST FOLLOW)

The rule is `instructions/AGENTS.md` → *Quote the question*. In a task it also covers a pair
joint answer and a branch report (`<task-notification>`).

- **The answer text is in this chat reply.** A message to the pair peer (`FYI:`,
  `DECISION:`) or a Q&A log entry never replaces it. A reply of only `Logged.` or "I sent
  this answer to the reviewer" is no answer: the user cannot see the peer or the log.
- **Plain words in chat.** Never use a plan item id (`S3`, `M4`, `U18`, `Q8`) alone. Say
  what the item is in plain words; the id may follow in parentheses. Never use a term that
  the plan, the pair or you coined: use the user's or the code's word, or define it inline.
  Every question opens with one plain line of context.
- **A flow question gets steps.** "What is the flow", "how does it work", "when does X
  happen" → numbered steps only, one actor and action per step, at most 10 lines, no
  `file:line` refs unless asked. A when/what/why question: the first sentence holds the
  time, the item or the reason.

## Never move the user's focus unless asked (MUST FOLLOW)

**Explicit `switch` is the exception:** select the task session as requested, and open it
first when it is missing (`references/status.md` → *`switch`*). Never run setup.

Every agterm session a task flow opens (task, single-mode, pair respawn, console, infra,
test run, plannotator) is created with `agtermctl session new … --no-select`, so it
opens in the background. Never pass `--follow`, and never run `session select` /
`session go` / `workspace select` on it. When the session already exists, reuse it and
leave it unselected. This binds every workspace's `<workspace>-task` script too.

## Every extra session is a companion (MUST FOLLOW)

Only the task session itself is a top-level session: the workspace's `new-task.sh` and
`pair.py respawn` open it. Every other session a task flow opens (test run, infra, review,
console, any later helper) is a companion of the task session. Open it only through
`<sadensmol-task-skill-dir>/scripts/child-session.sh`. This binds plans, runner briefs and
scratch scripts too. The one exception is a page companion (next section): it has no
shell, and agterm creates it from the page.

- Never call `agtermctl session new` for it directly.
- Never pass `--after` for it, and never write `└─` or `├─` into a session name.
- Name it by what it runs only (`infra api`, `test core`, `review`). The sidebar shows it
  under the task session, so never repeat the task id, the branch or any part of the
  parent's name in it.
- There is no fallback. If the helper fails, stop and report the error.

## The user sees two things only: the plan gate and the diff gate (MUST FOLLOW)

The user's rule (2026-11-19): "you show me only plans (until accepted), then diff (until
accepted). i don't need all other shit to be shown in 'task' flow until i explicitly ask
about it".

- The task flow opens exactly two things for the user: the `PLAN.md` gate, until the user
  approves it, and the diff gate (`references/finish.md` → §4b), until the user approves the
  exact diff. Every later change (a review finding, CI, PR feedback) reopens only the diff
  gate, with the delta, and then updates the PR. A pin-only re-pin needs no gate
  (`references/finish.md` → *Authorization and the approval gate*).
- Open nothing else unless the user asks for it: no code-review report, no review document,
  no per-file `annotate` page, no page companion, no explainer. Findings, results and
  reports go in the chat reply. One exception: a question that only the user can answer
  opens its question page (the harness file → *ask-user*).
- The rest of this section applies only when the user asks to see something.

## Show the user anything in a page companion — only on request (MUST FOLLOW)

Review documents the user asks for open in Plannotator `annotate`
(`sadensmol-review` → `references/plannotator.md` → *Review documents*). Other material goes
in a local HTML page under the scratch dir, opened as a page companion of the task session:
the command, the theme and the failure rules are `sadensmol-router` →
`references/companion-page.md`. In a task, also:

- `--cwd DIR` only when the page loads files, and only the directory of those files; `--js`
  only when the page needs it.
- Check the node of the saved id in `tree --json`: `content` is `page`, `parent` is this
  session, `htmlOverlays[0].state` is `loaded`.
- `pair.py` `stage`, `fresh` and `respawn` exit 5 while a companion is open. Before a
  restart, close only this task's passive pages by saved id. For live reviews, follow
  `sadensmol-review` → `references/plannotator.md`. Never restart while a current gate waits for the user.

## Reviews and plannotator — `sadensmol-review` (MUST FOLLOW)

Every review of this flow lives in `sadensmol-review`: the plan gate, the diff review and
the pre-PR diff gate, `reviewd`, `reviewq`, `reviews`, review documents, and every
`plannotator …` launch (helper, version check, one instance per worktree, result
delivery, theme). Load `sadensmol-review` before any of them, and before you edit a `.md`
that an open `annotate` shows.
