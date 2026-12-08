# Pair mode — launch and mode mechanics

The protocol both agents follow is `../pair.md` (each agent gets its path in its start
brief). A liaison subagent reads only `../pair-liaison.md`; a thread reviewer reads only
`../pair-thread.md`. This file is for the workspace skills' `new` and for mode changes.

`--pair` makes the workspace's `new-task.sh` open the task session as a split: the
**writer** (driver, the only agent that edits) in the left pane, a read-only **reviewer**
of the other agent kind (navigator) in the right pane — Claude Code ↔ OpenCode. The
reviewer runs on the model of the task stage, as the writer does (`../SKILL.md` →
*Stages*; the ids are in `MODELS` in `scripts/pair.py`). Without `--pair` nothing changes. Apart from the decision loop it is
the same task flow with two agents: the writer is seeded with `task plan` by the same
rule as a solo session, every user gate is unchanged, and the plan gate opens only after
the reviewer has answered on `PLAN.md`.

## Pair programming (MUST FOLLOW)

`task new <branch> --pair` opens the task session as a split: a writer agent (the only
one that edits) and a read-only reviewer of the other agent kind. It is pair programming
with a fast default (MUST FOLLOW):

- **Clear case → the writer alone.** A decision, request or question that is simple,
  that `PLAN.md`, an agreed decision, a skill or a project convention already settles,
  or that was done before — and the writer is 100% sure — is decided, typed or answered
  by the writer at once, with no message to the reviewer.
- **Hard case → the pair, before the writer types.** Not simple, not clear what to do or
  how, or not 100% sure: the writer frames the problem only, each agent forms its own
  view without seeing the other's, and the writer merges the two; the reviewer agrees
  only after naming the strongest objection it checked. A hard opinion question is
  answered to the user at once (labelled `reviewer check pending`); after the loop the
  user gets only `Reviewer agreed.` or the changed answer. A disagreement after two
  exchanges goes to the user only when it is critical (`SKILL.md` → *Autonomy*);
  otherwise the writer decides from the evidence and logs both positions.
- **Code review → always the reviewer.** It reviews each change as it lands (a wrong one
  gets `STOP:`), reviews `PLAN.md`, does the final check, and is in every code-review
  skill run (`pair.md` → *Code review*).

When in doubt, the case is hard (`pair.md` → *Decision weight*). A message that only
runs a command or subcommand (`/task finish`, "run the tests") is not a decision: run it
and send the peer `FYI: running <command>`. Waiting for the reviewer is not stopping: end
the turn when no read-only work is left; the `pair.py wait` monitor or the liaison wakes
you. With no work left at all, go idle (`pair.py idle`): restart nothing and wait for new
work (`pair.md` → *Idle*).

## Mechanics — `scripts/pair.py`

- `init`: create `.pair/` at the worktree base (cleanup removes it with the base).
- `brief`: the start text for a role.
- `launch`: split, reviewer start, and lookup of the session OpenCode created from its
  `--prompt` (OpenCode always starts with a first prompt, never on its start screen).
- `restart-reviewer [--check]`: kill a dead or stuck reviewer (identity-checked by its
  command line) and start it again in the right pane with the catch-up brief. An
  OpenCode reviewer gets a fresh port and session, and its old threads are closed; a
  lock and `reviewer_generation` in `config.json` make a second caller a no-op.
  `PAIR_FREE_PORT` is a test seam for the new port. A resumed OpenCode reviewer
  (`reviewer_resume`, kept by `fresh --then finish`) starts with `--session` and no
  `--prompt` (OpenCode drops `--prompt` there): `pair.py` binds that session by id and
  sends the brief over HTTP. `send` to a dead or unbound OpenCode reviewer runs the
  same restart itself; a failed restart exits 1 with `REVIEWER DOWN`, marks the pane
  blocked and sends an agterm notification.
- `stage plan|impl`: the stage change (`../SKILL.md` → *Stages*). It respawns the writer
  with the command the workspace launcher prints (`new-task.sh <branch> --print-command`),
  then runs `launch --reopen`. On IMPL `stage plan` refuses (`stages.md`). `claude-args` /
  `opencode-args` print the stage flags of a launch and record the session id and the
  launcher.
- `fresh [--then impl|finish|reviews]`: the same restart, in new conversations
  (`fresh.md`). It drops the recorded sessions (`--then finish`: the writer's only; the
  reviewer resumes its own with `--resume` or `--session`), marks the unread and held messages as
  read, and passes the first prompt of the purpose to the launcher as `TASK_CONTINUE`.
- `plan-open`: exit 1 on IMPL. `plan`, `review` and the gate scripts call it.
- `user-decided --stdin`: appends a user decision made on IMPL to
  `.task-user-decisions.md`. It works in both modes (`../SKILL.md` → *User decisions log*).
- `send` / `wait` / `status` / `log`: the message bus. Every message (main channel and
  threads) is one JSON line of `.pair/bus.jsonl`; `.pair/bus-state.json` holds the read
  cursor of each box (`<ch>:<role>`), the held FYIs and the `pending` writer request. A
  Claude Code agent runs `wait` as a background shell with no timeout: it exits on each
  batch and the agent starts it again; it wakes on each append (kqueue), with no polling. An OpenCode agent
  gets each delivery as ONE prompt. `send` holds an `FYI:` or `LANDED:` and releases the
  held ones as ONE message with the next other message to that role, a forwarded user
  message, `idle`, `flush`, or at `PAIR_FYI_BATCH` (default 5) items: every delivery
  costs the peer a turn. Any `thread send` also releases the FYIs held for the writer.
  `thread close` exits 8 while the thread has an unread reviewer reply. `log` prints the
  journal (`--ch`, `--last`). An old task's per-file inboxes move into the journal once,
  on the first bus access.
- Events, not timers: the writer's waiter and `thread wait` read the OpenCode server's
  `/event` stream for the reviewer's session. `session.idle` with no reply after
  `PAIR_IDLE_GRACE_SECONDS` (default 3) becomes an `IDLE:` note to the writer (main
  channel, only while a request is `pending`) or `thread wait` exit 9; `session.error`,
  or a stream refused for `PAIR_DOWN_GRACE_SECONDS` (default 15), becomes `ERROR:` /
  `DOWN:` or exit 10 (`pair.md` → *Reviewer health*).
- `guard` (PostToolUse) also holds `LANDED: <file>` for the reviewer after each edit of
  a Claude writer or its subagents, inside the base and outside `.pair/` and `.scratch/`.
- `edit-guard`: the `PreToolUse` hook of a Claude writer (`Edit|Write|MultiEdit|
  NotebookEdit`, subagents included). It denies an edit to a file an `open` thread
  covers; an agreed or closed thread, `.pair/` and paths outside the base pass. It
  never blocks on its own error.
- `decided --topic <t> --stdin` and `thread close --status agreed|disputed` append the
  decision to `.pair/decisions.md`, the log both agents catch up from after `/clear` or
  a restart. A thread decision ends with `- messages: pair#<a>–pair#<b>`, the journal
  messages that led to it; the planner's `PLAN.md` copy leaves that line out. `pair.py`
  never writes the decision to `PLAN.md`.
- `thread open|send|resume|wait|close` / `threads`: one decision per thread, discussed
  with a reviewer subagent (an OpenCode child session), in parallel with other threads.
  A Claude Code writer runs each thread in a background liaison subagent, so the
  exchange stays out of its context (`pair.md` → *Liaison*). With an OpenCode
  reviewer, `send` refuses a writer `DECISION:`/`VIEW:`/`MERGE:` (exit 7): decisions
  never fall back to the one main reviewer session.
- Every prompt to OpenCode (main session or thread child) is confirmed: `prompt_async`
  answers before it runs, so `pair.py` reads the session's newest messages until the
  prompt is stored (`PAIR_CONFIRM_SECONDS`, default 5). A dropped prompt fails the call;
  a failed `thread open` deletes its child session and leaves no thread.
- Routing: the writer's `user-prompt` hook lists the threads of the current reviewer
  (`PAIR THREADS, newest first:`) with the rule that sends a follow-up to its thread
  (`pair.md` → *Liaison*, step 0).
- `PAIR_REAL_OPENCODE=1 python3 -m unittest test_pair` also runs the tests against a
  real `opencode serve` (they start short model turns and abort them).
- `user-prompt`: the `UserPromptSubmit` hook of a Claude Code agent; it forwards each
  user message to the peer. `init` writes its settings to
  `.pair/claude-<role>-settings.json`, and a workspace's `new-task.sh` MUST start a Claude
  writer with `--settings` pointing at that file.
- `session-start`: the `SessionStart` hook (matcher `clear`) in the same settings file.
  After `/clear` it stops the stale waiter, refocuses an OpenCode peer's pane and
  re-arms the agent. `wait` also retires the stale waiter of its role.
- `pair-opencode-plugin.js`: loaded by the reviewer's OpenCode config; keeps the pane on
  the pair session after a `/new` there and forwards the user's text to it.
- A workspace's `new-task.sh` calls `pair.py init` and `brief` before `agtermctl session
  new`, and `pair.py launch` after it — only when it creates the session, never for an
  existing one.

## Changing a task's mode

`task switch --pair` / `task switch --single` apply to the selected worktree and run
`new-task.sh <branch> --open --pair` or `--open --single` (`references/status.md` →
*`switch`*). `task pair` enables pair mode for the current worktree: it runs `task switch
--pair` on it. Never `new <branch> --pair` on an existing worktree: the `new` path
stashes and rebases every repo. All of them behave like this:

- No live session → open one in the selected mode.
- A live session already paired → only select it.
- A live session without a reviewer → **replace** it: `pair.py respawn` opens a new
  session right after it and closes the old one. The writer resumes its recorded
  conversation (`claude --resume <id>` / `opencode --session <id>`, from `pair.py
  claude-args` / `opencode-args`); the reviewer starts with
  the catch-up brief. The script refuses while that writer is busy, unless the request
  comes from the writer itself. `respawn` refuses with exit 5 while the old session has a
  companion. Tell the user the old session is being replaced first.

`switch --single` on a worktree started in pair mode opens a separate single-agent
session and keeps the paired one open. The workspace skill gives it a distinct name and
includes it in cleanup.

## `pair`

**Triggers:** "task pair", "turn on pair mode", "continue this task in pair mode".

Resolve the current worktree's `$branch` (`references/worktree-helpers.md`). Outside a
worktree, say `task pair` must run from inside one (or use `task switch --pair`) and
stop. Then run `task switch --pair` on it (`references/status.md` → *`switch`*).
