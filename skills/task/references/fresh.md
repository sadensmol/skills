# `fresh` — restart both agents with a clean context

Read this when the user runs `task fresh`, or when `plan` or `finish` tells you to run
`fresh`.

`fresh` restarts the writer, and the reviewer in pair mode, in new conversations.
`--then finish` is the exception: only the writer starts a new conversation (*When it
runs*). The task, the worktree, the agterm session and the pair stay the same. Run:

```bash
python3 <sadensmol-task-skill-dir>/scripts/pair.py fresh --base <worktree-base> [--then impl|finish|reviews] [--single]
```

**Run it as the last tool call of the turn, then end the turn (MUST FOLLOW).** It replaces
this conversation, so a later call (a `sleep`, a `tail` of `stage.log`, a wait loop) is
killed with exit 137 (retro 2026-12-27: 6 of 15 runs). Before the call, tell the user in one
line what restarts. The new conversation reports its own start.

**Resolve the live session mode first.** A `.pair/` directory does not prove this session
is paired. Check `pair.py inspect --base <base> --session <current-session-id> --get paired`
and confirm the session's worktree in the terminal tree. For a single session beside a
pair record, pass `--single` and use `.task-stage`. Never restart the pair's saved session
instead of the current single session. Apply this check to every `fresh` purpose.

| Argument | Stage | First prompt of the writer |
|---|---|---|
| `--then impl` | IMPL | `Implementation:` — load the task skill, read `references/task-session.md`, `PLAN.md`, the decisions logs and the git diff, then implement |
| `--then reviews` | PLAN | `Plan review:` — load the task skill, read `references/task-session.md`, `PLAN.md`, the decisions logs and the git diff, then walk the plan steps with the user. Reopens an approved plan (`sadensmol-review` → `references/plan-steps.md`) |
| `--then finish` | IMPL | `Finish:` — the same reads, then run `finish` from its start, without its clean-context step |
| no `--then` | the recorded stage | `Fresh start:` — load no skill, read nothing, wait for the user |

`fresh` refuses with exit 5 while the task session has a companion, as `stage` does
(`references/stages.md`). Wait for the companion or close it, then run `fresh` again.

## What the new conversations load

Only what the first prompt's action needs (MUST FOLLOW). Every first prompt starts with
`<label>: your context was cleared on purpose`. It gets no routing pass: the Claude Code
router hooks skip it, and every router's rules skip it (`sadensmol-router` → *Rules* →
*Task fresh start*). The pair hook does not forward it to the peer as a user message.
Any other skill loads only when a step of that action needs it. The next user message
routes as usual. The pair brief (pair mode) and the harness runtime contract still load:
they are the session's wiring, not task context.

A plugin whose `SessionStart` hook loads a skill into every new conversation
(`AUTO_CONTEXT_PLUGINS` in `pair.py`: superpowers) runs without its hooks in a fresh Claude
conversation. `pair.py` switches it off and loads a hook-less copy under the same name from
`<worktree-base>/.task-fresh/`, so its skills (`superpowers:brainstorming`, …) still load on
request. Claude Code applies only the last `--settings`, so that file carries the pair hooks
too. A later `stage` resumes the conversation with the plugin as installed.

- `--single`: a single session opened beside a pair (record `.task-stage`).
- `--launcher <workspace new-task.sh> --branch <branch>`: only when the error asks for it
  (a task opened before stages).

## When it runs

- **Never during the plan discussion**: it stays in one session until the user approves
  the plan (`references/plan.md`, step 6).
- **After the user explicitly approves `PLAN.md`** — `--then impl` (`references/plan.md`,
  step 7).
- **When the user runs `reviews` on IMPL** — `--then reviews` (`sadensmol-review` → `references/plan-steps.md`).
- **At the start of `finish`** — the user's command or the end of implementation — `--then finish` (`references/finish.md`).
  It restarts the writer only. In pair mode the reviewer keeps its conversation: it
  resumes its recorded conversation in the new split.
- **By hand** — the user says `task fresh`. Add `--then` only when the user names the
  next step.

`fresh` is never an approval. `--then impl` runs only after an explicit approval, and
`--then finish` never approves a diff.

## Verified implementation handoff (MUST FOLLOW)

After explicit approval, transition to implementation without another user command.
Validate the recorded session against the live session and worktree before restarting.
If the record is stale, recover the task session through the task helper. Use only a
verified session for this worktree; never guess an id or repeatedly use the stale one.
Preserve the approval and decision logs throughout recovery.

Read the result of `pair.py fresh` in the same tool call. A refusal, a non-zero exit or a
failed restart line: diagnose and recover in this continuation. `restart: started` only
confirms a launch request, and this conversation is replaced next, so end the turn there (a
later check is killed). The replacement writer's `Implementation:` start is the handoff.
Do not return a successful handoff report or require the user to run another command.
Keep the required implementation model and explicit approval guards.
If recovery genuinely needs user action, name that specific blocker instead of going idle.

## What it does

- It refuses with exit 5 while a pair thread is open, and with exit 1 without an agterm
  session or a recorded launcher. A refusal changes nothing.
- It drops the recorded conversations: the Claude session ids, the `agy` session files and
  the OpenCode session.
  It never resumes an old one, and never the newest OpenCode session of the base. With
  `--then finish` it drops only the writer's conversation, and the reviewer resumes its
  recorded one.
- In pair mode it marks every unread message and every held `FYI:` as read. The new
  agents never get the old backlog. The reviewer starts with a catch-up for the purpose.
- The decisions log is `.pair/decisions.md` in pair mode and `.task-decisions.md` in a
  single session, in every stage; the Q&A log is `.task-qa.md`. User decisions are in
  `PLAN.md` on PLAN and in `.task-user-decisions.md` on IMPL, in both modes. Before you
  run `fresh`, make sure these logs hold every decision: the new conversations know
  nothing else.
- The restart runs detached. For `--then impl`, follow *Verified implementation handoff*.
  For other purposes, report only the restart state the output proves.
- A later `stage` resumes the new conversations.
- It does not lift a budget stop (`references/task-session.md` → *Task budget*). The new conversations keep
  the role's budget and its spend. The user may type `task fresh` as plain text (not `/task
  fresh`) while a role is stopped: its own commands run, and the role stays stopped until the user
  types `task budget raise <n>%`.
