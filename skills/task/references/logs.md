# Task logs and PLAN.md

Read this on PLAN before you write a log entry that cites plan items, or when log entries are
copied into `PLAN.md` (`SKILL.md` → *User decisions log*, *Model decisions log*, *Q&A log*).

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
