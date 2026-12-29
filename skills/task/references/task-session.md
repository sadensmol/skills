# Task session rules

Read this before `new`, `plan`, `finish`, `fresh` or any step inside a task session (MUST
FOLLOW). `SKILL.md` keeps the dispatch and the rules for every subcommand; this file holds the
task lifecycle: pair mode, session branches and stages, the logs, infra, tests, stories,
autonomy, budget, guards, the gates, migrations, docs and cleanup. Paths are relative to the
`sadensmol-task` skill directory.

## Pair mode

`task new <branch> --pair` opens the task session as a split: a writer agent (the only
one that edits) and a read-only reviewer of the other agent kind. It is pair programming
(MUST FOLLOW): the writer decides clear cases alone, a hard decision is made by both
agents BEFORE the writer types it, and the reviewer is in every code review — the full
rule is `references/pair-mode.md` → *Pair programming*.

The protocol is `pair.md` (each agent gets its path in its start brief). Mode question,
mode switches and `pair.py` mechanics: `references/pair-mode.md` and `references/new.md`.
Before creating a new task, ask for Single or Pair unless the user explicitly chose one
(`references/new.md` → *Mode*). This setup gate precedes the task's *Autonomy* rules.

## Session branches — isolate reasoning, automate waiting (MUST FOLLOW)

The operator watches the branch list to see reasoning work and companion sessions to
see commands. Use an agent branch when a unit needs independent reasoning. A build,
test command or wait loop needs a shell process, not a new model context. Use
`references/checks.md` for receipts, host-wide resource locks and completion delivery.

**Wait without blocking (MUST FOLLOW).** Wait for CI, a deploy or a test run through the
harness's background run and its completion notice. Never `sleep N; tail <log>` in the
foreground: it blocks the session, and a long sleep is killed (exit 137). A wait past 10
minutes gets one status line in chat (what runs, since when, the next check), then the wait
goes on. (Retro 2026-12-20: the user asked "are you done?" 8 times during silent waits.) Every
`agtermctl` call passes `--socket "$AGTERM_SOCKET"` as two words after the subcommand;
never `${AGTERM_SOCKET:+--socket …}`, which zsh passes as one word. (Retro 2026-12-19:
119 foreground sleeps, 12 killed; the socket form failed in 7 sessions.)

**A branch is a fresh subagent with a written brief** — `spawn-subagent` as a
`background-subagent`; its tool output stays out of the main context. It NEVER inherits
the conversation: every turn of a forked lane re-reads the whole main context, which
made lanes cost more tokens than the main session. Write what it needs (a user decision,
an agreed approach) into the brief or `PLAN.md`.

**Stages — the models follow the task stage (MUST FOLLOW).** A task has two stages.
**PLAN** runs from `task plan` (before the clarity gate) until the user explicitly
approves `PLAN.md` (`references/plan.md`, step 6). **IMPL** runs after the approval. PLAN →
IMPL is one-way: the approval ends PLAN for the task. The one exception is the user's
`reviews` (`sadensmol-review` → `references/plan-steps.md`): it reopens PLAN, and the next approval returns to IMPL. Both main sessions (the
writer and the pair reviewer, or the single session) run on the stage model.
The models per harness and provider, and how each harness gets them (`agy --model`, the
OpenCode stage profile of `pair.py`, `--provider`, the Claude Code reviewer), are in
`references/stages.md` → *Stage models and harnesses*. Read it before you start, restart or
configure a task session, a pair role or its provider.

After the approval (MUST FOLLOW):

1. No planner, no plan diff, no plan gate, no stage change — until the user runs `reviews`.
2. **The user asks for a plan change → update `PLAN.md` along the way, with no discussion.**
   The user's rule (2026-11-25): "if we request plan changes (later) we update plan along
   the way without any discussion (in implementation mode)". In the same turn, the main
   session edits every item of `PLAN.md` that carries the old choice (`sadensmol-plan`
   format, `plan-links.py fix`, then `check`), logs the user's words (*User decisions
   log*), and implements the change. The edit needs no question, no decision loop and no
   gate. Only a user request changes `PLAN.md`: a finding or a pair objection does not.
3. All feedback is implementation work: a chat message, a code review, `reviewc`,
   `reviewd` or `reviewq` annotation, a pair objection, a new request, a schema change. It goes through the
   decision loop, a builder or fixer, and the pre-PR diff gate with the code delta
   (*Pre-PR diff gate*).
4. A critical decision (*Autonomy*): ask the user through `ask-user`, then implement. A
   plan change that the user asked for is already decided. Any other design choice:
   decide it, log it, implement it. Never a plan gate.
5. The truth is the code, the decision logs and `PLAN.md` as direction. A later user
   decision wins over `PLAN.md`. Ask the user about a contradiction that the words do not
   settle.

In both stages, what only this task added has no old data: `sadensmol-programming` →
*Backward-Compatible Data*, `sadensmol-programming-db` → `references/migrations.md`.

A stage change restarts the sessions: read `references/stages.md` before you run
`pair.py stage` or `pair.py fresh` (`references/fresh.md`). It holds the stage records, the
restarts and the subagent model per stage. Run `fresh … --then impl` only after the user
explicitly approved `PLAN.md`; never infer it from the file.

Every branch runs on its tier's model, and a runner never edits a file. Before you spawn
a branch or merge one back, read `references/session-branches.md` (tiers, the brief, file
ownership, naming, merge-back).

Delegate substantial independent reasoning only; run branches in parallel, each with its
own files; one completion path per command; stop only obsolete work
(`references/session-branches.md`, MUST FOLLOW).

**Stays in the main session:** the plan-approval and pre-commit review gates; every
question to the user (a branch that needs a decision reports back); `git commit` /
`push` / `gh pr merge`; quick reads, greps and single-file edits; the one-line status read
that decides whether to spawn or close a branch (`gh pr view <pr> --json
state,mergedAt`, `gh run list -L 1`) — once it needs diagnosis, that reasoning moves into
a branch. Pending stays in a passive wait.

## User decisions log (MUST FOLLOW)

In both modes, every decision the user accepts — an answer to a question, a plan-gate
annotation, an approved suggestion, a disputed finding settled — is logged as the user's
words, verbatim, with the date:

- **PLAN** (`references/logs.md` when an entry cites plan items or goes into `PLAN.md`):
  the planner appends it to `<worktree-base>/PLAN.md` → Appendix → `### Decisions` as a
  `U<n>` entry: the user's words under `asked:`, what was decided from them under
  `decided:`, and what was done according to it under `done:` (`sadensmol-plan` → *The
  logs*). Without a `PLAN.md` yet, keep the entries and write them in when the planner
  creates it.
- **IMPL:** run `python3
  <sadensmol-task-skill-dir>/scripts/pair.py user-decided --base <worktree-base> --stdin`
  with the user's words. It appends them to `<worktree-base>/.task-user-decisions.md`. A
  plan change also updates the `PLAN.md` items (*Stages*).

Every entry is passed to the planner (PLAN) and to every builder or fixer brief verbatim,
never paraphrased. Read both logs; a later explicit decision supersedes an earlier one.
Before any plan or diff goes to the user, check it against them. A proposal that reverses
an entry needs the user's explicit yes first.

## Model decisions log (MUST FOLLOW)

Every decision the model makes without the user (the approach; a new file, type, package,
endpoint, table, migration or dependency; reuse or replacement; a choice between options; a
deviation from `PLAN.md`; how a vague request was read) is logged, in every stage, for
`reviewd`. Single mode: the main session logs it through `pair.py model-decided`. Pair mode:
`pair.py decided`. Read `references/logs.md` → *Model decisions log* first (MUST FOLLOW),
before the first entry of the session.

## Q&A log (MUST FOLLOW)

Every question of the task and its answer is logged, in both modes, for `reviewq`: a user
question to either agent, and a question an agent asks the user with the user's answer.
Single mode: log it through `pair.py qa` BEFORE the reply. Read `references/logs.md` → *Q&A
log* first (MUST FOLLOW), before the first entry of the session.

## Running infra (MUST FOLLOW)

Before the main session starts a local stack, read `references/infra.md` and follow it.
**The main session owns every stack**: no subagent (runner, fixer, builder) ever starts or
stops a stack or touches the lock.

## Mermaid

Before you open plannotator on, hand over, or commit any `.md` containing a mermaid
block, read `references/mermaid.md` and validate every block.

## Test scope — targeted while working, full suite in CI at `finish` (MUST FOLLOW)

While the work is in progress, run only the tests that cover the code you change; the full
suite runs in each PR's CI at `finish`. Read `references/checks.md` → *Test scope* first
(MUST FOLLOW) before you run any test or local check.

## Test sessions — close what is done (MUST FOLLOW)

The user's rule (2026-11-23): "testws should always be closed once done (doesn't matter as failed or not)." **Read `references/test-sessions.md` first (MUST FOLLOW)** before you start, brief or stop a test run or a lane that runs tests: the session closes itself (`--command`, no `--wait`), how to capture and close ids, and what a report names.

## A story is split into tasks, never implemented (MUST FOLLOW)

When the branch's issue is a story (the tracker marks it as one, its title says so, or it
has child issues), the task delivers only the split: the child tasks in the tracker, each
with its title, description, estimate and assignee from the workspace tracker skill. The
user's rule (2026-12-15): "story should be never implemented, but just tasks should be
created".

- The plan of a story holds the problem, the decisions and the child tasks. It has no code
  steps, no PRs and no release order.
- After the plan approval, create or update the child tasks, then do the story's own
  tracker step at `finish`. Write no code, open no PR, run no test.
- Each child task is implemented later in its own task, on its own branch.

## Autonomy — the user is needed at three points only (MUST FOLLOW)

The user's rule (2026-11-11): "I ONLY NEEDED - REVIEW PLAN - REVIEW DIFF BEFORE PR -
APPROVE ONLY CRITICAL DECISIONS." Nothing else stops the task.

1. **The plan gate** (`references/plan.md`, step 6).
2. **The pre-PR diff gate** (`references/finish.md` → §4b). Get there on your own:
   implement, test, code-review, fix, then open it. A diff with a persisted or contract
   change first gets a short design check, before the local code review (§4).
3. **A critical decision.** A decision is critical when it:
   - destroys data or cannot be undone: drop data, force-push over another person's
     work, delete a branch or an env, rewrite shared history;
   - touches production: a deploy, a prod config or data change, a run against prod;
   - changes the scope beyond the ticket and the user's words, or adds an unrequested
     addition (an `Add …?` plan question);
   - reverses an explicit user decision (*User decisions log*);
   - breaks a released contract, or drops a backward-compatibility path, even inside a
     change the user asked for;
   - skips or bends a guard (*Guards*);
   - settles a security, money or compliance trade-off that the ticket, the code and the
     conventions do not settle;
   - depends on a missing fact that changes the deliverable or its acceptance, after you
     searched every source;
   - adds or changes a DB schema or data migration (*DB and data migrations*).

One stop is not a decision point and is allowed too: a tool refused with `TASK BUDGET STOP`
(*Task budget*) ends the turn with that message's choices.

Every other decision is yours: the approach, a new file, type, package, endpoint or
dependency, how to read a vague request, a pair dispute, a review finding.
Decide from the code, the ticket and the conventions, log it
(*Model decisions log*), and go on. The user checks it later with `reviewd`.

- Ask a critical decision through `ask-user`: the recommended option first, with its
  reason. Ask all critical decisions that are due at the same time in one call. Open
  each question with its case in one plain sentence, and spell out every code, status or
  term it uses.
- **On PLAN, a critical decision never stops the planning.** It goes into `PLAN.md` →
  `## Open questions` with the answer the plan assumes. The user answers these
  after the plan is written and before the plan gate opens, one question per `ask-user`
  call (`references/plan.md`, step 6).
- **Every question shows its source and its check.** Under the question, one line
  `from:` (the ticket line or the user's words it comes from) and one line `checked:`
  (the code, the merged sibling tickets and `.task-qa.md` / `.task-user-decisions.md`
  you read). No source in the ticket or the user's words, or the code or a log already
  answers it → drop the question; decide it yourself or log it as a follow-up. This
  binds the planner's questions too: never pass one on unchecked.
- Before you ask, finish all work that does not need the answer.
- Never end a turn on a question outside these three points. A status line is not a stop.
- A pair agreement is never user approval. A plan approval never approves a diff.

## Task budget (MUST FOLLOW)

Each role (`single`, or the writer and the reviewer of a pair) has its own budget in percent of
its subscription plan's weekly limit, shown with the part of the plan's monthly price it is worth
(`Budget writer (Claude plan $200/mo, week 67% used): limit 3% of the week ($1.38) · used 0.4% of
the week ($0.18)`). Never show the user API-price dollars. `task new`, `task status` and a bare
`task budget` show it (`scripts/budget.py show`). Only the task's own sessions count: one started
in the task worktree or by a task launcher, and its subagents. No other session is checked.

- **The limit is the task's own estimate.** `task new` sets a default from past tasks, at
  most 25% of the week. `task plan` replaces it once per role with the estimate from the
  plan (`references/plan.md`, step 5). Never ask the user for it.
- **The plan prices are the user's.** `budget.py plans` prints them. A line that names a missing
  price: ask the user once for that plan's monthly price, then `budget.py plans --set
  <provider>=<usd>`.
- **The rate** (API dollars per 1% of the week) is calibrated from this machine's spend in the
  plan's current window (`budget.py calibrate`; a check refreshes it in the background). Use the
  plan has elsewhere makes the task's percent read high, so the budget stops early, never late.

- A tool refused with `TASK BUDGET STOP`: show the user the choices in that message, end the turn.
- Never raise a budget, run the raise path or change the budget files. Only the user raises it, as
  plain text `task budget raise <n>%` in that role's own interactive session, or `task budget
  raise reviewer <n>%` in the main (writer) session of a pair; the hook applies it.
- A `TASK BUDGET RAISED` note follows a raise: give the new limit in one line and go on. No note →
  the raise did not apply: tell the user, with that exact form and the session to type it in.
- Typed as plain text, not as `/task …`, `task fresh` and `task switch --single` still run while
  stopped, but the stop stays.

## Run the task to completion — never stop in the middle (MUST FOLLOW)

A task runs start to finish in one push. Do not halt to report progress, describe the
next step, or ask permission to continue. **Not reasons to stop:** a step finished and
the next is big; you want to share findings; a command failed, a test went red, a linter
complained, CI is running (diagnose and fix — that is the task); a dependency PR is
unmerged, a review or deploy is pending (do the independent work, then drive the
blocker); two reasonable implementations where the ticket or code implies one (pick the
one matching existing code, say so in one line at the end); the task is bigger than
expected.

**Stop only at the three points of *Autonomy*, or at a `TASK BUDGET STOP` (*Task budget*).** Then report the finished result, not a
mid-way status.

### Approval resumes work automatically (MUST FOLLOW)

A plan approval starts the implementation in the same continuation, with no second command
(`references/plan.md`, step 7; the gate result: `sadensmol-review` →
`references/plannotator.md` → *Own the gate through its result*). Implement, run the targeted
checks and the pre-PR preparation, then open the diff gate. The approval authorizes no
commit, push, PR, merge or production action. A progress question gets a short answer, then
the work goes on. Only an explicit pause, cancellation or incompatible replacement stops it.

## Guards — skip only with `ask-user` permission (MUST FOLLOW)

A guard is any gate or MUST rule the task skills state (the workspace skill names its own:
merge conditions, required checks, e2e gates, review approval, ...).

**A guard that does not apply is not a skip — decide it alone (MUST FOLLOW).** When the
change cannot touch what the guard protects, drop the guard without asking and say so in
one line of the report: no code change (docs and tracker work only) → no test run, e2e
gate or deploy watch. The user's rule (2026-11-12): "you should decide such things
automatically without my attention!!!". Ask only when the guard applies and you want to
bend it.

- Skipping or bending a guard needs the user's explicit permission through `ask-user`:
  one question per guard, naming the guard, the evidence and the risk. Never ask it in
  chat text.
- Only the answer to that `ask-user` question counts. A chat reply is never permission:
  not "go", "continue", "what are we waiting?", nor a yes to a plan that only contained
  the skip.
- Exception: a message the user typed that names the guard and orders the skip is the
  permission ("skip e2e", "merge with red", "merge it as is", `cleanup --force`). Do not
  ask again. Quote the order in the report; in pair mode log it with `pair.py
  user-decided`. (The user's choice, retro 2026-12-19: "bro i asked you no more e2e
  runs. just merge it as is".)
- No permission = the guard holds: stop and report it as `needs you`.
- One permission covers one guard on one PR or check, never the next.
- Dismissing a review is its own guard: ask before it. Permission to merge over a finding
  does not cover the dismissal of the review that holds it. (The user's choice, retro
  2026-12-19: three bot reviews were dismissed on PR 1858 without a question.)

## Pre-PR diff gate — the user sees the diff once, before any commit (MUST FOLLOW)

No commit, push or PR before the user approves the exact diff (`references/finish.md` → §4b).
Do not stop after a batch of code changes: finish the work first. Read `references/finish.md`
→ *Pre-PR diff gate — the rule* first (MUST FOLLOW) when you are about to stop after code
changes, open a code `review`, or run the local code review.

## DB and data migrations — the user approves each one explicitly (MUST FOLLOW)

The user's rule (2026-12-04): every DB or data migration is named at the gate, its diff is shown, and the user approves it explicitly; a plan or diff approval never approves a migration, and an unrequested migration is a deviation. **Read `references/migrations.md` first (MUST FOLLOW)** before you plan, add, change or drop a migration, and at the plan gate and the diff gate.

## Docs — once, at the end, before the diff gate (MUST FOLLOW)

Never update docs while the code still changes. The user's rule (2026-11-19): "you should
update docs before you're merging". Write them once, when the code and its local review
fixes are final, in the pre-PR preparation: `references/finish.md` → §6a. They are part
of the diff the user approves at §4b and of the PR. A later code change (PR review, CI)
updates the docs in the same delta. No merge and no `cleanup` before it is done.

## Never suggest cleanup while work remains

Never end `review`, `changes`, `status` or `finish` by proposing `cleanup` (or "remove the
worktree?"). Mention it only when every PR of the branch is **merged** (not just
approved), the workspace's definition-of-done gates are green (for example an e2e PR and its
regression run), and no work is left — or when the user asks. Otherwise the next step is
`finish` or more work. An operator-accepted final state with failed or bypassed checks is
reported as complete with accepted exceptions, and cleanup as `force required`.
