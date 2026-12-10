# `delegate` / `multica` — a task worked by a Multica agent

Load `sadensmol-multica` first (MUST FOLLOW): its pre-flight, its rule that the Multica
workspace's own skills come first, and its branch-ownership rules bind every step here.
`multica` is the only delegation backend. `/task delegate <other>` → say it is not
supported and stop.

## The record

A delegated task keeps one file, `<worktree-base>/.task-delegation.json` (`<worktree-base>`:
`references/worktree-helpers.md`). `repo` is the repo folder name under it; `url` comes
from the create output (`sadensmol-multica` → *Registry* when the output has none).

```json
{"backend": "multica", "issues": [{"key": "ABC-7", "url": "…", "agent": "Implementer",
  "repo": "<repo dir>", "branch": "<branch>", "created_at": "<ISO>"}], "taken_over": false}
```

Every subcommand below reads it. No file → the task is not delegated.

## `delegate multica [<agent>] [<words>]`

Triggers: "task delegate multica", "give this task to a Multica agent", "delegate to
Multica". Needs a task worktree (`references/worktree-helpers.md`); none → say so, stop.

1. **Pre-flight** (`sadensmol-multica`). A block stops the delegation here: nothing is
   pushed, created or recorded.
2. **The agent.** `<agent>` names one from `multica agent list`. None given → ask once
   through `ask-user`. List first the agent whose instructions say it implements and pushes
   a branch; give each option its instructions' first line.
3. **The repos.** One issue per repo, unless the workspace `delegate` skill says otherwise.
   Take the repos that have commits or changes on the branch; none yet → the repos `PLAN.md` changes; still none → ask.
4. **The ask.** Build the issue from the task, never from memory: the tracker ticket (title,
   description, acceptance), the approved `PLAN.md` steps for that repo, the user's `<words>`
   and the *User decisions log* entries, verbatim. Fill the workspace `delegate` skill's
   template with them. A required key the sources do not give → ask once.
5. **Push** each repo's branch (`git push -u origin HEAD`). Never commit for the delegation:
   a commit needs the diff gate. A dirty tree → ask: delegate without the uncommitted
   changes (they stay local), or stop and run `finish` first.
6. **Create** the issue the way the workspace `delegate` skill says, one per repo. Write
   the record. Log the delegation as a model decision (`pair.py model-decided`).
7. **Report:** each issue link and the tracker ticket, its agent and its branch. Say that
   this session watches the issues and reports every change. Name no `/task multica`
   command for the user to run.
8. **Watch** (below): start it at once.

From here the agent owns the branch. The main session does not edit, test or commit in a
delegated repo until a takeover.

## Watch — the session follows the delegation (MUST FOLLOW)

The user's rule (2026-12-09): "when task is delegated - you should pull /task multica on your
own and notify me about changes. otherwise use another available mechanisms, but definitely i
should not call /task multica on my own - everything should be routed back, all questions,
problems and statuses".

- **Start** right after `delegate`, and in any later session that finds the record with an
  issue that is not `done` or `cancelled` and not taken over.
- **Mechanism**, the first one the harness has: a `run-background-shell` of
  `sadensmol-multica` → `scripts/watch.py --state <worktree-base>/.task-multica-watch.json
  <key>…` (it exits on the first change, and the exit wakes the session); else a
  `background-subagent` that runs it and returns its lines; else the `status` subcommand at
  the start of every turn.
- **On each change**, read what changed with the CLI (`status`, `log`, the comment in full),
  then relay it, and re-arm the watch:

  | Change | Relay |
  |---|---|
  | status, run started or finished, PR opened, merged or closed | one chat line per issue (`sadensmol-multica` → *Output*) |
  | an agent's question or decision request (a comment by an agent that asks) | `ask-user` with the question verbatim; post the answer as written (`comment`), and say so |
  | a problem: a failed or cancelled run, `blocked`, a red PR check, an `ERROR` line of the watch | chat line with the error verbatim, plus the fix you can do (an access fix: do it, `sadensmol-multica` → *Pre-flight*); a choice that is the user's → `ask-user` |

  Inside agterm also run `agtermctl notify "<one line>" --title "<key>"` for each relay, and
  `session status blocked` while a question waits.
- **Stop** when every issue is `done` or `cancelled`, or taken over. Say so in one line.
- Never tell the user to run `/task multica …`. The subcommands below stay for the session
  itself and for a user who types one; a takeover, hand-back or cancel the session needs is
  an `ask-user` choice, then the session runs it.

## `multica [status|log|comment <text>|steer <text>|takeover|handback|cancel|close]`

Each acts on every issue of the record (name a key to act on one).

| Subcommand | Does |
|---|---|
| bare / `status` | state, active run, PR and newest agent comment per issue (`sadensmol-multica` → *Output*) |
| `log` | the active run's messages (`task_id` from `issue runs --active`; `issue run-messages <task_id> --output json`, with `--since <seq>` when this session already read some), summarised; quote errors and questions verbatim |
| `comment <text>` | posts `<text>` as written; it starts a follow-up run |
| `steer <text>` | the same with `--steer-active`: the running turn reads it |
| `takeover` | `sadensmol-multica` → *Branch ownership* → *Take over*, in its order, then set `taken_over: true`. The task continues in the normal flow |
| `handback [<agent>]` | `sadensmol-multica` → *Hand back*, then set `taken_over: false` |
| `cancel` | ask first (`ask-user`); then cancel the run and set the issue `cancelled` |
| `close` | set the issue `done` once its PR is merged (`sadensmol-multica` → *Merged*) |

## How the other subcommands treat a delegated task

- **`status`** (`references/status.md`): adds a *Delegation* row per issue (key link,
  status, active run, PR). An active run makes the state **delegated — agent working**. An
  issue in `in_review` with a PR → **code review**.
- **`finish`**: while any issue is not taken over, its agent ships its own PR (the workspace
  `ship` skill), and `finish` is not forwarded at all. Say which issue owns which repo, and
  ask (`ask-user`) whether to take over; on yes, run `takeover`. After every takeover, `finish` is forwarded as usual, and
  each PR body names its Multica issue next to the tracker ticket.
- **`cleanup`**: an issue still `todo`, `in_progress` or `blocked` → a cleanup blocker;
  name it. Never cancel it as part of cleanup.
- **`help`**: lists `delegate multica` and `multica` (`references/help.md`).
