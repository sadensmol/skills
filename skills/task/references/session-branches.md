# Session branches — tiers, briefs, ownership, merge-back

Read this when you spawn a session branch (pick its tier, write its brief, name it) or
merge one back. The rule itself is `references/task-session.md` → *Session branches*.

| Tier | What it does | Capability | Model |
|---|---|---|---|
| **runner** | runs commands and reports: tests, build, lint, CI / deploy / rollout watching, PR check and review polling, an e2e dispatch, re-running failed jobs on a listed retry condition | `execute` | `cheap-subagent` |
| **planner** | explores the repos and writes or revises `PLAN.md` (`references/plan.md`) | `plan` | `planner-subagent` |
| **fixer** | edits code: fixes failing tests, lint, CI or review findings, re-runs the targeted check until green | `code` | `main-subagent` |
| **builder** | implements a new part of the task from `PLAN.md` | `code` | `main-subagent` |
| **code review** | the review agents of the code-review gate (`task review`, `task finish`) | `critique` / `summarize` | `main-subagent` |
| **liaison** | settles one decision with the pair reviewer (`pair.md` → *Liaison*) | `plan` / `code` | PLAN: `planner-subagent`; IMPL: `main-subagent` |

When dynamic routing is active (`harness/model_eval.py`), pass the tier's capability, risk,
prior failures, and warm-worker state (`warm-subagent`); warm workers stay on their current
model unless switching clearly beats the cache-rewrite cost.

A runner never edits a file. Red for any reason other than a listed retry condition →
it stops and reports. Main handles a small bounded fix within an accepted decision;
substantial rework goes to one fixer with the related failures together. After a fix,
re-run only the affected checks. Use a background shell, or continue the same cheap
runner when the harness needs one for completion delivery. Do not create a fresh agent
for a retry. The runner closes its finished test sessions as `SKILL.md` says.

**Delegate substantial independent reasoning, not every task part.** A new repo, layer or
file alone needs no new worker. Delegate when the work needs a substantial independent
investigation, implementation or context boundary. Batch related failures and fixes into
one existing worker's scope. The compact code-review policy owns review dispatch; it needs
no full reviewer fan-out.

**One completion path per command (MUST FOLLOW).** The command or its cheap runner owns
the wait and reports the real exit code plus its receipt or log. Add no parent watcher for
the same process. Silence is not success: after an interrupted session, inspect the saved
process or result once and restore a completion path. Never poll progress through
repeated model turns.

**Stop obsolete work.** Save each worker's id and scope. A completed worker needs no stop;
continue it for related follow-ups. Stop a running worker only when its work is obsolete,
cancelled or stuck, and close its finished test sessions. Without `stop-subagent`, report
the running worker for the user to stop; never claim you stopped it. `cleanup` is the
backstop.

**Commands and waits are not reasoning branches.** `checks.md` owns their receipts and
passive completion path. Use one cheap runner for an independent batch only when shell
completion cannot notify the coordinator. Create a diagnostic branch when a failure
needs judgment, not for each PR, test command or polling interval.

**Reuse before spawning.** Keep one worker id per role and related scope. Continue it
with the new failure, changed file paths and the exact remaining question. Start fresh
only when its context is unavailable or the work is unrelated. A new file, repo or
finding alone is not a reason for a fresh context.

**Keep briefs bounded.** Supply the goal, relevant plan sections, decisions/log paths,
owned files and exact commands. Link existing files instead of copying full plans,
diffs, logs or skill bodies into the prompt. Workers read the relevant inputs and
return findings or results, not a narration of their work.

**The brief, in this order:** (1) where — base, repo, branch (or PR/run URL); every path
under the base; (2) inputs — for a fixer/builder the `PLAN.md` path, the failure or
finding, the files in scope, and the skills to load: the language skills **plus every
skill and guide file the workspace router requires before writing that code** (its docs
skill and the guide for the change's subject, by path). A brief that lists only the
language skills sends the branch past the workspace's own conventions, and it rebuilds
what an existing API already does. For a finding's fix, name the existing API the fix
must use (see `sadensmol-code-review` → *Fixing a finding*); (3) steps — exact commands; a stack-bound test lane gets a
stack the main session already brought up healthy and runs only the test command
against it; for a runner the retry conditions and limit; (4) done — the condition that
ends the lane; (5) never — commit, push, merge, ask the user, start/stop/restart a
stack, or take/release the infra lock (stack trouble → `BLOCKED`, the main session
handles it); (6) report — first line
`GREEN`, `RED` or `BLOCKED: <reason>`, then at most 20 lines, one per failure: `<test or
job> — <file:line> — <one-line error>`; a long log goes to a file whose path it gives.
A builder, fixer or planner then adds one `DECISION: <topic> — <what> — <why> —
rejected: <alternative> — <file:symbol>` line per decision it made itself (`SKILL.md` → *Model
decisions log*).

**Run them in parallel** — independent branches go out in one `fan-out`; serialize only
true dependencies. **Every branch that edits owns its files** (both modes): its brief
lists them (a directory ends with `/`), and the lists of branches that run at the same
time do not overlap — split the work by file, and put a branch that needs a file of a
running one after it. A branch that finds it must touch a file outside its list stops and
reports `BLOCKED: needs <file>`; it never edits it. In pair mode a builder that types an
agreed thread owns that thread's `files:` (`pair.md` → *Liaison*). **Name them** what +
where, a runner's label starting with `run`:
`run tests api`, `run ci api PR 1465`, `run e2e dev regression`, `fix refund test`,
`impl inbound bet` — never `work`, `fix` or `task`.

**Waiting inside a lane.** A lane waits through a shell command, never repeated model
polls. Its final message is the report, not "waiting for the monitor". The main session
does not start a second watcher for the same run (`checks.md`).

**Check on them and merge back.** Use the harness's branch-management facilities to see
what is live, steer a branch or resume a finished one; never re-spawn for a follow-up. A
completion arrives as a `<task-notification>` that the operator does not see: read the
report, keep what belongs to the task (edits are already in the shared worktree), and say
in chat what it produced — or that it produced nothing.

**Branch ≠ console.** A branch is an agent lane. A console is an agterm session for the
operator to type in, opened only by `console`. A test runs in a branch; the infra it uses
lives in its own agterm session.
