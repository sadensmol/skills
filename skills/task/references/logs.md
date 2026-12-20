# Task logs and PLAN.md

The full rules of the task logs. Read it before the first *Model decisions log* or *Q&A log*
entry of a session, and on PLAN before you write an entry that cites plan items or copy entries
into `PLAN.md` (`references/task-session.md` → *User decisions log*, *Model decisions log*, *Q&A log*).

The logs are standalone files and the source of truth: `.task-qa.md`, `.task-decisions.md`
(single mode) and `.pair/decisions.md` (pair mode). `pair.py qa`, `model-decided` and
`decided` never write `PLAN.md`. Each time the planner writes or revises `PLAN.md`, it
copies their entries into the appendix's `### Q&A` and `### Decisions`, using `####` entry
headings (`references/plan.md`, step 5), so
the plan gate shows them. After the approval nobody copies them, and the logs keep
growing. `reviewd` and `reviewq` read the logs, so they work with or without `PLAN.md`.
An older `pair.py` held PLAN-stage entries in `.scratch/plan-log-pending.json`;
`pair.py plan-log-flush` moves them into the logs.

**Item links in PLAN-stage entries.** While `PLAN.md` exists on PLAN, an entry that cites
plan items writes them as `[S3]` in the agent's own fields (`decided`, `done`, `why`,
`rejected`, `where`, `writer`, `reviewer`, `merged`; `sadensmol-plan` → *Item links*): the
planner copies the entry into `PLAN.md`, where the links work. Pipe such an entry through
the read-only filter before `pair.py`: `python3 <sadensmol-plan-skill-dir>/scripts/plan-links.py
<worktree-base>/PLAN.md resolve <<'MSG' | python3 <pair.py> qa … --stdin`. The user's words
(`asked`, `question`, `answer`) go in unbracketed and pass unchanged. Old entries keep
their bytes. Without `PLAN.md`, and on IMPL, entries keep plain ids.

## Model decisions log (MUST FOLLOW)

The user reads few diffs while a task runs, so every decision the model makes without
the user is logged, for review later with `reviewd` (`sadensmol-review` → `references/decisions.md`). A model
decision is one of these: the approach, a new file, type, package, endpoint, table,
migration or dependency, where code lives, reuse or replacement of existing code, a
choice between two options, a deviation from `PLAN.md`, or how a vague request was read.
Mechanical edits, and small changes to one existing file inside an agreed decision, are
not logged. A decision the user made is not a model decision: it goes to the *User
decisions log*. The model decisions log is a standalone file in every stage, and needs no
`PLAN.md`. On PLAN the planner copies it into `PLAN.md` → Appendix → `### Decisions`, next to the
`U<n>` entries (`references/plan.md`, step 5).

- **The planner** lists its own choices in the appendix's `### Decisions` as `#### D<n>` entries
  (`references/plan.md`, step 5).
- **Single mode:** the main session logs each one when it is made — its own, and every
  `DECISION:` line of a branch report. Only the main session logs, and only through
  `pair.py`, which numbers the entry `D<n>` and appends it to
  `<worktree-base>/.task-decisions.md`, in every stage.

  ```bash
  python3 <sadensmol-task-skill-dir>/scripts/pair.py model-decided --base <worktree-base> \
    --topic "<topic>" --by main|builder|fixer --stdin <<'MSG'
  - decided: <the choice, first person: "I decided to …">
  - done: <what was done according to it: file:symbol, ticket or plan id; else "not done yet: <what waits>">
  - why: <the reason from the code, the ticket or a convention>
  - rejected: <the alternative not taken>
  - where: <file:symbol, or PLAN.md>
  MSG
  ```

  It writes `### D<n> — <topic> (<YYYY-MM-DD>, <PLAN|IMPL>, <by>)` and the body.

- **Pair mode:** the pair log `<worktree-base>/.pair/decisions.md` is the log
  (`pair.md` → *The decision loop*, step 6). The writer logs a decision of this list that
  it made alone (a clear one, `pair.md` → *Decision weight*) there too, with `pair.py
  decided`. `pair.py` writes it nowhere else; on PLAN the planner copies it into
  `PLAN.md`. Do not write it a second time. Its body has `decided:`, `done:` (the state
  when it is logged) and `where:`.

## Q&A log (MUST FOLLOW)

Every question of the task and its answer is logged, in both modes, for `reviewq`
(`sadensmol-review` → `references/questions.md`): a user question to either agent, and a question an agent asks
the user (an `ask-user` item or a question in reply text) with the user's answer. A
command that only runs something (`pair.md` → *Running a command is not a decision*) is
not a question.

```bash
python3 <sadensmol-task-skill-dir>/scripts/pair.py qa --base <worktree-base> --topic "<topic>" --stdin <<'MSG'
- asked by: user → writer | user → reviewer | user | writer → user | reviewer → user | agent → user
- question: <verbatim>
- answer: <single mode, or the user's answer to an agent question: verbatim>
- writer: <pair: the writer's first answer>
- reviewer: <pair: the reviewer's answer>
- merged: <pair: the joint answer>
- result: <pair: agreed | changed after review | disputed | answered alone>
MSG
```

- **Single mode:** `asked by`, `question`, `answer`. Log it BEFORE the reply, so the
  turn ends with the answer itself, never with "I logged this answer".
- **Pair mode:** the agent that closes the loop with the user logs it, once (`pair.md` →
  *User requests go through the pair*, step 5): its own first answer, the peer's view and
  the merged answer, under `writer:` / `reviewer:` / `merged:`. A plain fact gets
  `answer:` and `result: answered alone`. A question the pair asks the user gets the joint
  recommendation under `merged:` and the user's words under `answer:`.
- **Routing (by `pair.py`):** into `<worktree-base>/.task-qa.md`, in every stage, with or
  without `PLAN.md`. The command numbers the entry `Q<n>` and adds the date and stage.

The logs are standalone files and the source of truth: `.task-qa.md`, `.task-decisions.md`
(single mode) and `.pair/decisions.md` (pair mode); `pair.py` never writes `PLAN.md`. On PLAN,
read `references/logs.md` before you write an entry that cites plan items (`[S3]` links) or
copy log entries into `PLAN.md`.
