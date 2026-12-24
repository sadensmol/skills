# `plan` — shared flow (the workspace skill supplies the tracker steps)

**Triggers:** "task plan", "plan task", "start plan". `new` auto-starts it in a fresh
worktree; it also runs manually from inside a worktree. These rules bind every
workspace, including new ones.

**OpenCode mode:** Start and run this flow in the write-enabled agent of the stage (`planning`), including
when a new session begins with `task plan`. Do not use a read-only plan agent.
This flow writes `PLAN.md` and opens an approval gate; it does not edit application code
until the user approves the plan.

1. **Resolve the worktree base and branch.** The cwd is the base
   (`…/.worktrees/<branch>/`, a non-git dir holding the repos); the branch is its
   basename. Then run `python3 <sadensmol-task-skill-dir>/scripts/pair.py plan-open --base
   <worktree-base>`. Exit 1 means the task is on IMPL and the plan is closed (`references/task-session.md` →
   *Stages*): stop here. No restart, no gate. Tell the user that the plan is closed and
   that the request is implementation work, then handle it as implementation work.
   **Code already exists → no plan (MUST FOLLOW).** Before `plan-open`, run `git status
   --short` in each repo under the base. Source changes mean the task is in implementation,
   even when the stage record says PLAN. Skip `plan-open` and do the request as
   implementation work. Only an explicit `task plan` from the user overrides this.
2. **Tracker steps — from the workspace skill:** derive the issue id from the branch,
   fetch the issue (title, description, acceptance criteria, comments — the source of
   truth), and mark it started. No id in the branch → skip the tracker and ask the user
   what the task is (or plan from the branch name).
   **The PLAN stage is on from here** (`references/task-session.md` → *Stages*): the sessions run on the
   planning model until the user approves `PLAN.md`. A session that `new` started for
   this task already does.
3. **Clarity gate — never plan what you do not understand (MUST FOLLOW).** Before any
   brainstorming, `PLAN.md`, or plannotator gate, you must be able to answer all of:
   - **Observed behaviour** — the concrete symptom: failing request/response, exact
     error text, stack trace or log lines, the env, and the affected entity (the
     workspace skill names which: partner/ids, device/build, …).
   - **Expected behaviour** — acceptance criteria, or the exact desired output.
   - **Where** — the repo/service/screen/flow, precise enough to point at the code.
   - **How to reproduce or verify** — steps, a request, a test, or real data.

   Close the gaps yourself first: the whole ticket, every comment and every
   attachment/image, then the worktree's repos. Never ask for what the ticket contains,
   and never ask the user to fetch what you can fetch.
   Then sort what is still missing. **Do not stop the planning to ask (MUST FOLLOW).**
   A gap that changes what is built or how it is accepted (the raw log excerpt or stack
   trace, the real request/response and failing ids, the env/build/partner/device and
   since when, what "done" means without acceptance criteria, which of two readings is
   meant) becomes a question in `PLAN.md` → `## Open questions`
   (`sadensmol-plan` → *Open questions*): the plan is written on the most likely
   reading, says so in `assumed:`, and tags every item that rests on it
   `(assumes Q<n>)`. Any other gap goes into `PLAN.md` as an open item with how the plan
   checks it, never as a fact. Never present a guessed scenario as a fact: a plan on a
   hidden guess gets approved, built and reviewed against the wrong problem.
   The one stop: there is no task at all (no issue, no description, a branch name that
   says nothing) — ask the user what the task is.
   Log every question and its answer (`references/task-session.md` → *Q&A log*), here and in every later
   step. `pair.py` writes them to `.task-qa.md`, with or without `PLAN.md`.
4. **Brainstorm without the user.** Invoke `superpowers:brainstorming` for its method
   only. Answer its questions yourself from the ticket, the code and the conventions.
   Compare two or three approaches, pick the best fit, and log the choice as a model
   decision (`references/task-session.md` → *Model decisions log*). The plan gate is its design approval:
   write no design doc and commit nothing. Ask the user nothing here: a critical
   question (`references/task-session.md` → *Autonomy*) goes into the brief for the planner, which writes
   it to `## Open questions`. The planner cannot ask the user.
5. **Planner writes `<worktree-base>/PLAN.md`** — a `planner-subagent` (`references/session-branches.md`,
   tier **planner**). In Claude Code run it in the foreground. In OpenCode and Antigravity the spawn
   returns at once (*spawn-subagent* in the harness file): end the turn and continue on its
   background notice. Its brief: load `sadensmol-plan` and follow its
   structure (it owns the content of `PLAN.md`), `Workflow: task`, the base and
   repos, the ticket facts from step 2–3, the decisions from step 4, and the
   output path. `PLAN.md` must carry all of them: it is the only context left after the
   restart of step 7. Its appendix carries `### Decisions`: one `U<n>` entry per user decision
   (the user's words, what the plan does with them and what was changed) and one `D<n>`
   entry per choice the planner made that neither the ticket nor the user settled, in
   the entry formats of `sadensmol-plan` → *The logs* (`where: PLAN.md` or the planned
   file:symbol), so the plan gate and `reviewd` show what was decided and what was done.
   It also carries `## Open questions` (every question planning could not settle,
   each with its `assumed:` answer, `none` when empty) and the appendix's `### Q&A`, the answered
   questions logged so far (empty when none). On every write of `PLAN.md` the planner
   copies the logs in, verbatim (`references/task-session.md` → *Q&A log*): every entry of
   `<worktree-base>/.task-qa.md` into `### Q&A`, and every entry of `.task-decisions.md`
   (single mode) or `.pair/decisions.md` (pair mode) into `### Decisions`. Entry headings
   become `####`; titles and bodies stay verbatim, except the pair `- messages:` line
   stays out. Keep the appendix log headings visible and their entries in closed
   `<details>` blocks. The logs are the
   source of truth: a copied entry is replaced from its log, never rewritten, merged or
   dropped. The planner keeps its `U<n>` and its own `D<n>` entries in `### Decisions`,
   updates only `done:` lines (of a copied entry: in its log first), and numbers a new
   entry with the next free `U<n>` or `D<n>` over `PLAN.md` and the logs.
   The visible `## Solution` section lists at most five key decisions with links to their
   history entries, without repeating the logs.
   `PLAN.md` → `## Open questions` carries one `Add …?` question, with `assumed: not added`,
   for every repo, file,
   status change or default beyond the ticket and the user's words, and for every new table,
   column, method, worker, CI job, script or domain term that the ticket does not name. Such a
   question names the existing mechanism you checked first and why it cannot be reused; a pair or
   planner decision (`D<n>`) is never its approval. Each one needs an explicit
   user yes; a general plan approval does not cover it. A user correction outranks plan
   order: it goes into the next slice, and before you say "start testing", list every open
   user request. It explores the relevant repos so the plan rests on the real code,
   states which repos the change touches, and writes `PLAN.md` at the base, never inside
   a repo, so it never reaches a PR. It validates any mermaid block first
   (`references/mermaid.md`). It writes item references as `[ID]` and, after each write,
   runs `python3 <sadensmol-plan-skill-dir>/scripts/plan-links.py PLAN.md fix`, then
   `… check`, which must exit 0 (`sadensmol-plan` → *Item links*). It writes no other file,
   except a `done:` line in a log.

   **Every later change to `PLAN.md` before the approval goes to the planner too** — gate
   annotations, a pair reviewer's objection, or a user request to add, drop or refactor a
   part. Continue the same planner when it is still available, else start a new one with
   the current `PLAN.md` and the change. Before the approval the main session never edits
   `PLAN.md` itself. After it, no planner runs: the main session edits `PLAN.md` for a plan
   change that the user asks for (`references/task-session.md` → *Stages*).

   **Estimate the budget of each role from the plan (MUST FOLLOW).** After the first
   `PLAN.md`, the main session runs `budget.py estimate --base <worktree-base>`. It prints
   each role's plan, its limit now and the week percent of past tasks on that plan. Size
   the task from its plan steps, repos and checks against those past tasks, then set each
   role once: `budget.py estimate --base <worktree-base> --role <role> --week-pct <n>
   --reason "<steps, repos, why>"`. Never set the cap by habit: a small config task is far
   below the median. Put the estimate lines in the gate message
   (`references/task-session.md` → *Task budget*).
6. **Open the gate — writing the plan does not complete the handoff (MUST FOLLOW).**
   After the planner writes the first `PLAN.md`, start the plan discussion in this same
   session, without another user command. The user's rule (2026-11-25): "we continue on
   the same session until plan fully discussed and accepted". Never restart a session
   before the approval: not after the first `PLAN.md`, not for a rework, not for a
   re-opened gate. Only the user's own `task fresh` restarts it.

   **Open questions — settle what you can, then the user answers one at a time
   (MUST FOLLOW).** Read all of `PLAN.md` → `## Open questions`. A question is open
   while it has an empty `answer:` and is not struck through.

   1. **Before each gate opening, settle what needs no user.** For each open question:
      - Look for the answer in the sources. Found → log it with its evidence and
        `resolves: Q<n>` (`pair.py qa`).
      - A noncritical choice (`references/task-session.md` → *Autonomy*) → decide it alone; in pair mode,
        with the reviewer only when it is hard (`pair.md` → *Decision weight*). Log a `D<n>`, then resolve `Q<n>` with the decision
        reference.
      - Send what you settled to the planner (step 5) before the gate opens.
   2. **Before the gate, ask what is still open — one question at a time.** The plan is
      already written: ask after it, never before it. Take
      the questions by the section's order (biggest impact first). For each one, ask
      the user with `ask-user`, one question per call: the recommended option first,
      marked `(Recommended)`, with its reason, and the `assumed:` option named. In pair
      mode, settle a hard recommendation with the reviewer first. Wait for the answer, log
      the user's words with `pair.py qa` and `resolves: Q<n>`, then ask the next one.
      Do not ask the next question in the same call, and do not rework between
      questions.
   3. **Rework once.** Send all the answers to the planner in one brief as user decisions
      (step 5). An answer equal to `assumed:` changes no plan item. No critical question
      was open → skip this rework.
   4. **Then open one gate.** The user reviews the plan with the answers in it. Gate
      annotations go to the planner (step 5), and the gate opens again with the delta.

   **Migrations at the plan gate (MUST FOLLOW).** `PLAN.md` adds or changes a DB schema or
   data migration → the gate message in chat names each one and says whether the task asks
   for it. An unrequested one is a critical open question (step 2): "The task does not ask
   for a migration. Approve <migration>?", with the option without it. Plan approval never
   approves a migration (`references/migrations.md`).

   The user approves the plan while a question is still open → first repeat the
   source/noncritical check in step 1. A question's heading is not proof that it needs
   the user. Resolve routine scope-preserving choices yourself. Ask only the remaining
   critical questions (step 2), and continue independent approved work. Never infer a
   critical answer from general plan approval. Every answer equals its `assumed:` → the approval stands; the
   planner closes the questions with no other change. An answer that changes the plan →
   rework and open the gate again; that approval no longer counts.

   "Later" from the user is an answer: log it, the `assumed:` answer stays, and the
   planner marks what waits for it. A deferral never lets you choose for the user.

   Then open the gate as in `sadensmol-review` → `references/plan-gate.md`: the version
   check, the plan baseline (`plan-delta`), the link check, the launch, the visible-result
   check and the explicit-approval rule. Keep ownership until the result arrives, then
   act on it without another user message.
7. **Approved → switch to IMPL, then implement at once.** A story is the exception: it
   is split, never implemented (`references/task-session.md` → *A story is split into tasks, never
   implemented*). The approval event resumes
   the task automatically. Do not acknowledge it and stop, wait for "continue", or ask
   whether to implement. After resolving any remaining critical questions, run
   `python3 <sadensmol-task-skill-dir>/scripts/pair.py fresh --base
   <worktree-base> --then impl` (`references/fresh.md`): it restarts both sessions on the
   main model in new conversations. Follow *Verified implementation handoff* there:
   validate the target, observe the result, and recover a failed restart. A detached
   launch is not a completed handoff. The restarted writer starts
   with the `Implementation:` prompt and implements. Approval is the instruction to
   implement; do not ask "should I implement?" or wait for another command. This switch is
   one-way (`references/task-session.md` → *Stages*): `pair.py` and the gate scripts refuse the plan stage
   and the plan gate from now on. Only the user's `reviews` reopens the
   plan (`sadensmol-review` → `references/plan-steps.md`).

**Until approved, `plan` writes no code and runs no verification (MUST FOLLOW).** No
source, test or config edit, no test run, no local infra start/stop, no deploy, no
change to an external environment. Read-only inspection to close a clarity gap is
allowed. So are the measurements (`sadensmol-plan` → template → *Appendix*): existing
tests, benchmarks and tools run unchanged in a session branch, and read-only metrics,
logs and queries. Running another subcommand (`review`, `finish`, …) is not approval.
