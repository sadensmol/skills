# `delegate` / `multica` — a task run on Multica

Load `sadensmol-multica` first (MUST FOLLOW): its pre-flight, its rule that the Multica
workspace's own skills come first, and its branch-ownership rules bind every step here.
`multica` is the only delegation backend. `/task delegate <other>` → say it is not
supported and stop.

**A Multica task is the standard task flow, run remotely (MUST FOLLOW).** The user's rule
(2026-12-14): "this should work according to standard 'task flow' but just ran remotely".
The same gates, the same logs, the same loops: Multica agents plan, implement, commit and
ship; this session is the **orchestrator**. It owns the user's two gates (the plan gate and
the diff gate), relays every question and status, and syncs the agents' pushed commits into
the local worktree so the user reviews local code.

- The orchestrator never edits, tests or commits code in the worktree. Its only git writes
  are `fetch`, `pull --ff-only` and the first push of a new task branch (*The flow*, step 4).
  It writes the files at the worktree base: `PLAN.md`, the decision and Q&A logs, the
  record, `.scratch/`.
- It asks no Single/Pair question (`references/new.md` → *Mode*): Multica does the work.
- It never runs `pair.py stage` or `fresh`: the record's `phase` is the stage.
- Every agent question, every `blocked` issue and every review finding a person must decide
  goes to the user through `ask-user` (inside agterm a long one is a question page, the
  harness file says how). Never decide a question an agent addressed to the developer.

## The record

`<worktree-base>/.task-delegation.json` (`<worktree-base>`: `references/worktree-helpers.md`).
Every subcommand reads it. No file → the task is not on Multica.

```json
{"backend": "multica", "tracker": "ABC-123", "phase": "plan",
 "planner": {"key": "ABC-7", "url": "…", "agent": "<planner agent>"},
 "issues": [{"key": "ABC-8", "url": "…", "agent": "<implementer agent>", "repo": "<repo dir>",
   "branch": "<task branch>", "synced": "<sha>", "created_at": "<ISO>"}],
 "taken_over": false}
```

- `phase`: `plan` → `impl` → `review` → `ship` → `done`. Only the orchestrator moves it,
  at the steps below.
- `repo` is the repo folder under the base, named exactly like its Multica project.
  `synced` is the commit the local worktree was last pulled to.
- `url` comes from the create output (`sadensmol-multica` → *Registry* when it has none).

## The flow — `new <branch> on multica`

Triggers: "task new X on multica", "start X on multica", "run this task on Multica". The
workspace multica skill names the task-flow agents (a planner and an implementer that
follow these steps) and the planner's project; without them, stop and say so.

1. **Base, no repos yet.** Run the workspace `new` with its Multica flag (`new-task.sh
   <branch> --multica`): the worktree base only. Multica decides the repos (step 3).
2. **Plan request.** Pre-flight (`sadensmol-multica`). Create one planning issue for the
   planner agent, the way the workspace multica skill says. Its body: the tracker ticket
   (title, description, acceptance, comments and linked docs, verbatim), the user's words,
   the *User decisions log* entries verbatim, and the plan format:
   - `PLAN.md` in the `sadensmol-plan` format (its sections and item ids), as one markdown
     document in one comment;
   - one line `repos: <project>, <project>` naming the Multica projects the task changes;
   - every open question in `## Open questions`, with the answer the plan assumes.
   Write the record with `phase: plan`. Open the orchestrator session
   (`new-task.sh <branch> --open --multica`), and start *Watch* there.
3. **Plan gate.** When the planning issue reaches `in_review`, write its newest plan comment
   verbatim to `<worktree-base>/PLAN.md` (the orchestrator writes it, the planner owns its
   text). Then follow `sadensmol-task` → `references/plan.md`, step 6 (open questions through
   `ask-user`, one at a time) and `sadensmol-review` → `references/plan-gate.md`:
   - `plan-links.py check` lines, a user answer, every gate annotation and every change the
     user asks for go to the planning issue as one comment, verbatim. The planner posts the
     whole revised plan; write it to `PLAN.md` and open the gate again (its delta summary
     comes from the plan baseline, as usual).
   - Approved → log the approval (*User decisions log*) and set `phase: impl`. Run steps 4
     and 5 at once.
4. **The worktree repos.** `new-task.sh <branch> --multica --repos <project>,<project>`:
   one worktree per project of the approved `repos:` line, no other repo. A project with no
   local repo of that name → stop and name it. Push each new task branch
   (`git -C <repo> push -u origin HEAD`): the agents start from it.
5. **Implement.** One issue per repo for the implementer agent: the approved `PLAN.md`
   steps for that repo, the ticket, the *User decisions log* verbatim, and the task branch
   to work on. The agent commits and pushes to the task branch, opens no PR, and sets
   `in_review` when its steps are done. The run is autonomous: relay questions and status
   (*Watch*).
6. **Sync, then the diff gate.** When every implementation issue is `in_review`: for each
   repo `git -C <repo> fetch origin <branch>` and `git -C <repo> pull --ff-only origin
   <branch>`; record `synced`. A pull that cannot fast-forward → stop and report both heads;
   never reset or force. Set `phase: review` and open the diff gate: `sadensmol-review` →
   `references/diff.md` → *A Multica task*. Docs are part of this diff.
7. **Review loop.** The gate returns annotations → post each one, verbatim, to the issue of
   the repo it is on (`comment`), one comment per issue. The agents fix, push and set
   `in_review`; sync (step 6) and open the diff gate again, with the delta guide
   (`references/diff.md` → *Changes since the last review*). Repeat until the gate returns
   `approved`. A chat request for a change goes the same way.
8. **Ship.** `approved` → set `phase: ship` and post the workspace's ship comment to every
   implementation issue: the agent runs the PR pipeline (PR, checks, code review, CI). Relay
   every finding that waits for a person (`ask-user`) and every PR. A ship step that changes
   code → sync and open the diff gate with the delta again before it goes on. A person merges.
9. **Done.** Every PR merged (`sadensmol-multica` → *Merged*) → close the issues
   (`multica close`), set `phase: done`, stop the watch.

## `delegate multica [<agent>] [<words>]`

Hands a local task in progress to Multica. Triggers: "task delegate multica", "give this
task to a Multica agent", "delegate to Multica". Needs a task worktree
(`references/worktree-helpers.md`); none → say so, stop.

1. **Pre-flight** (`sadensmol-multica`). A block stops the delegation here: nothing is
   pushed, created or recorded.
2. **The agent.** `<agent>` names one from `multica agent list`; none → the workspace's
   task-flow implementer.
3. **The repos.** One issue per repo with commits or changes on the branch; none yet → the
   repos `PLAN.md` changes; still none → ask.
4. **The ask.** Build each issue from the task, never from memory: the ticket, the approved
   `PLAN.md` steps for that repo, the user's `<words>` and the *User decisions log* entries,
   verbatim, in the workspace `delegate` skill's template.
5. **Push** each repo's branch (`git push -u origin HEAD`). Never commit for the delegation:
   a commit needs the diff gate. A dirty tree → ask: delegate without the uncommitted
   changes (they stay local), or stop and run `finish` first.
6. **Create** the issues; write the record with `phase: impl` (`plan` when no `PLAN.md` is
   approved yet: then start at *The flow*, step 2). Log the delegation as a model decision
   (`pair.py model-decided`).
7. **Report** each issue link, its agent and its branch, then go on at *The flow*, step 5.

From here the agent owns the branch (`sadensmol-multica` → *Branch ownership*).

## Watch — the session follows the delegation (MUST FOLLOW)

The user's rule (2026-12-09): "when task is delegated - you should pull /task multica on your
own and notify me about changes. otherwise use another available mechanisms, but definitely i
should not call /task multica on my own - everything should be routed back, all questions,
problems and statuses".

- **Start** at *The flow*, step 2, and in any later session that finds the record with
  `phase` not `done` and not taken over.
- **Mechanism**, the first one the harness has: a `run-background-shell` of
  `sadensmol-multica` → `scripts/watch.py --state <worktree-base>/.task-multica-watch.json
  <key>…` over the planning issue and every implementation issue (it exits on the first
  change, and the exit wakes the session); else a `background-subagent` that runs it and
  returns its lines; else the `status` subcommand at the start of every turn. Exactly one
  watch runs: never start a second one, and never run it without its output.
- **On each change**, read what changed with the CLI (`status`, `log`, the comment in full),
  act, and re-arm the watch:

  | Change | Action |
  |---|---|
  | the planning issue reaches `in_review` | *The flow*, step 3 |
  | every implementation issue is `in_review` (phase `impl` or `review`) | *The flow*, step 6 |
  | status, run started or finished, PR opened, merged or closed | one chat line per issue (`sadensmol-multica` → *Output*) |
  | an agent's question or decision request (a comment by an agent that asks) | `ask-user` with the question verbatim, its context in plain words and the agent's recommendation first; post the answer as written (`comment`), and say so |
  | a problem: a failed or cancelled run, `blocked`, a red PR check, an `ERROR` line of the watch | chat line with the error verbatim, plus the fix you can do (an access fix: do it, `sadensmol-multica` → *Pre-flight*); a choice that is the user's → `ask-user` |

  A comment the orchestrator posted itself is no change to relay. Inside agterm also run
  `agtermctl notify "<one line>" --title "<key>"` for each relay, and `session status
  blocked` while a question waits.
- **Stop** at `phase: done`, or when taken over. Say so in one line.
- Never tell the user to run `/task multica …`. The subcommands below stay for the session
  itself and for a user who types one; a takeover, hand-back or cancel is an `ask-user`
  choice, then the session runs it.

## `multica [status|log|comment <text>|steer <text>|takeover|handback|cancel|close]`

Each acts on every issue of the record (name a key to act on one).

| Subcommand | Does |
|---|---|
| bare / `status` | the phase, then state, active run, PR and newest agent comment per issue (`sadensmol-multica` → *Output*) |
| `log` | the active run's messages (`task_id` from `issue runs --active`; `issue run-messages <task_id> --output json`, with `--since <seq>` when this session already read some), summarised; quote errors and questions verbatim |
| `comment <text>` | posts `<text>` as written; it starts a follow-up run |
| `steer <text>` | the same with `--steer-active`: the running turn reads it |
| `takeover` | `sadensmol-multica` → *Branch ownership* → *Take over*, in its order, then set `taken_over: true`. The task continues in the normal local flow |
| `handback [<agent>]` | `sadensmol-multica` → *Hand back*, then set `taken_over: false` |
| `cancel` | ask first (`ask-user`); then cancel the run and set the issue `cancelled` |
| `close` | set the issue `done` once its PR is merged (`sadensmol-multica` → *Merged*) |

## How the other subcommands treat a Multica task

- **`review`**: *The flow*, step 6 (sync first, then the diff gate). In `phase: plan` it
  opens the plan gate (step 3).
- **`status`** (`references/status.md`): adds the phase and a *Delegation* row per issue
  (key link, status, active run, PR).
- **`plan`**: not forwarded. `phase: plan` → step 3 with the newest plan comment; later
  phases → say the plan is approved (`reviews` reopens it: post the user's request to the
  planning issue and run step 3).
- **`finish`**: not forwarded while not taken over. Before the diff gate approval → run step
  6; after it → step 8.
- **`cleanup`**: an issue still `todo`, `in_progress` or `blocked` → a cleanup blocker;
  name it. Never cancel it as part of cleanup.
- **`help`**: lists `new <branch> on multica`, `delegate multica` and `multica`
  (`references/help.md`).
