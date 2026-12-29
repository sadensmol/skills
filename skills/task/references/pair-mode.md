# Pair mode — launch and mode mechanics

The protocol both agents follow is `../pair.md` (each agent gets its path in its start
brief). The reviewer also reads `../pair-reviewer.md`, how it reviews (its brief names it). A
liaison subagent reads only `../pair-liaison.md`; a thread reviewer reads `../pair-thread.md`
and the *Rubric* and *Evidence* of `../pair-reviewer.md`. This file is for the workspace
skills' `new` and for mode changes.

`--pair` makes the workspace's `new-task.sh` open the task session as a split: the
**writer** (driver, the only agent that edits) in the left pane, a read-only **reviewer**
of another agent kind (navigator) in the right pane. The kinds are Claude Code, OpenCode
and Antigravity (`agy`). A Claude Code writer gets an OpenCode reviewer, and an OpenCode or
Antigravity writer gets a Claude Code reviewer, unless `pair.py init --reviewer` or
`--provider claude` names another. Only Claude Code may run twice: a Claude Code writer with
a Claude Code reviewer (`--provider claude`); each role keeps its own settings file and
conversation. The reviewer runs on the model of the task stage, as the writer does, except a
Claude Code reviewer: it runs `claude-opus-5-5`, effort `high`, in every stage (`references/task-session.md`
→ *Stages*; the ids are in `MODELS` and `CLAUDE_REVIEWER_MODEL` in `scripts/pair.py`). Without `--pair` nothing changes. Apart from the decision loop it is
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
  exchanges goes to the user only when it is critical (`references/task-session.md` → *Autonomy*);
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

- `--provider openai|google|claude|google-opencode` (`init`, `launch`, `opencode-args`): the
  provider of the task's OpenCode role, stored as `opencode_provider` (`references/task-session.md` →
  *Stages*). `google` runs that role in Antigravity instead: `init --writer claude
  --provider google` makes the reviewer an `agy` agent. `claude` makes the reviewer Claude
  Code for every writer kind and sets no OpenCode provider; it fails with one line together
  with another `--reviewer`, in `opencode-args`, and in a `launch` of a pair whose reviewer is
  not Claude Code. Where the OpenCode role cannot
  move (an OpenCode writer, `--reviewer opencode`, a pair that already has an OpenCode
  role, `opencode-args`), `google` fails with one line that names the escape:
  `google-opencode` is OpenCode on Google (`google-ai-plan`). Left out, the stored
  provider stays (a single session turned into a pair keeps its own), else `openai`. An
  unknown provider fails with one line before anything is written.
- `init --reviewer claude|opencode|antigravity`: the reviewer kind of a new pair (default
  above). Only `claude` may equal the writer's kind. A re-open keeps the recorded kinds and refuses other ones.
- `init`: create `.pair/` at the worktree base (cleanup removes it with the base), and
  the task's OpenCode config `.opencode/opencode.json` there: the `review` agent of the
  stage (`provider/model#variant`; read-only through `permissions: [edit deny]`, the
  v2 rule list, which allows nothing), the pair plugin folder and, for a provider that
  does not inherit the user's config, its `small_model` from
  `harness/opencode/provider-models.json` (the session titles). It refuses when
  the repository tracks that file, when the file is a config that pair mode did not write,
  or when `.opencode` or the file is a symbolic link; it writes a temporary file in the
  checked folder and renames it into place, and excludes the file from git. It prints
  nothing. A pair without an OpenCode role (Claude Code with Antigravity) gets no
  OpenCode config and no OpenCode sign-in check.
- `end`: the end of a pair. It appends the pair's scorecard (below) as one JSON line to
  `pair-scorecards.jsonl` in the workspace's `.workspace/` folder (the first one above the
  base; none → no archive), for the weekly retro. Then it removes the overlay that pair
  mode wrote (never another file, never through a link) and the `.opencode` folder when
  nothing else is in it. `cleanup-task.sh` runs it before it removes the base.
- `reviewed --stdin`: the reviewer logs one review batch in `.pair/review-ledger.md`
  (`files:` and `checked:` required, one `- P<n> …` line per finding; `pair-reviewer.md` →
  *Review ledger*). It sends nothing.
- `scorecard`: how the reviewer performed, as JSON: the messages per role and kind, `stops`,
  `counters`, `reviewer_merges_taken`, the thread decisions, `premortem`, the ledger entries
  and findings per priority, `landed_files`, `unreviewed` (landed files no ledger entry
  names) and `reviewer_restarts`. The writer's final check and the retro read it.
- `brief`: the start text for a role.
- `launch`: with an OpenCode reviewer it rewrites the config, waits until the server
  lists the `review` agent there (the server watches the location's config and reloads
  that location alone; `pair.py` never calls `POST /api/location/reload`, which rebuilds
  every location of the server and cancels pending permissions and forms), and creates the reviewer session on
  the stage profile first (`POST /api/session`), with the restrict-only session rules a
  thread gets (below), so a subagent it starts cannot edit either (a kept session gets
  them by `PATCH`); the pane then runs `opencode --auto
  --session <id>`, and `pair.py` sends the brief as the session's first prompt before it
  flushes any queued peer message. With a Claude Code reviewer it binds the OpenCode
  writer session that `opencode-args` recorded, by id. An Antigravity reviewer starts
  with the agy start line below, on the brief as its first prompt. OpenCode 2 runs one shared server:
  `pair.py` reaches it through `opencode api` (`PAIR_OPENCODE_URL` points tests at a
  stub), with no port of its own.
- `restart-reviewer [--check]`: kill a dead or stuck reviewer (identity-checked by its
  command line) and start it again in the right pane with the catch-up brief. An
  OpenCode reviewer's running turn is interrupted, it gets a new session, and its old
  threads are closed; a lock and `reviewer_generation` in `config.json` make a second
  caller a no-op. The OpenCode reviewer process is the terminal whose command line has
  `opencode` and `--session <id>`; the Antigravity reviewer is the `agy` whose command
  line has `--log-file <base>/.pair/agy-reviewer.log`. A resumed OpenCode reviewer (`reviewer_resume`, kept
  by `fresh --then finish`) gets its brief the same way; a kept session that no longer
  exists is replaced. While the OpenCode server does not answer, the restart refuses and
  keeps the bound session. `send` to a dead or unbound OpenCode reviewer runs the
  same restart itself; a failed restart exits 1 with `REVIEWER DOWN`, marks the pane
  blocked and sends an agterm notification.
- `stage plan|impl`: the stage change (`references/task-session.md` → *Stages*). It respawns the writer
  with the command the workspace launcher prints (`new-task.sh <branch> --print-command`),
  then runs `launch --reopen`. Before the launcher switches a recorded OpenCode session,
  `stage` and `fresh` interrupt its running turn (`fresh` of a single session also the
  turn of the session it drops), and `opencode-args` interrupts a turn that runs at the
  switch itself: OpenCode 2 runs the next step of a running turn on the switched agent
  and model. An interrupt is best effort: a server that does not answer runs no turn. On IMPL `stage plan` refuses (`stages.md`). `claude-args` /
  `opencode-args` print the stage flags of a launch and record the session id and the
  launcher. `agy-command` prints the whole agy start line (below) and records the
  launcher. `pair.py` passes the writer's harness to the launcher as `TASK_HARNESS`.
- **The agy start line** (`agy-command`, and the Antigravity reviewer's
  `.pair/reviewer-start.sh`): `sh <repo>/skills/antigravity/scripts/ensure-agy.sh
  --require-login` first (it installs or updates `agy`, and exits 3 when `agy` is not
  signed in), then `agy --settings <file> --model <stage model> --dangerously-skip-permissions
  [--conversation <id>] -i "<first prompt> <separator> <standing instructions>"`, with
  `PAIR_BASE`, `PAIR_ROLE` (pair mode) and `AGY_SESSION_FILE` in its environment. `agy`
  has no system prompt flag: the standing instructions (what Claude Code gets with
  `--append-system-prompt`) follow the first prompt, after the line `--- STANDING
  INSTRUCTIONS FROM THE LAUNCHER, NOT TYPED BY THE USER ---`, and `user-prompt` forwards
  only the part before it. `agy` cannot take a conversation id up front: the Antigravity
  hook writes the id to `AGY_SESSION_FILE` (`.pair/agy-<role>.session`, or
  `.task-agy.session` for a single session). A later start reads it and resumes with
  `--conversation <id>` when `agy` still has that conversation; a missing file starts a
  new one. `fresh` deletes the file of each role it restarts. The `--settings` file
  (`.pair/agy-<role>.settings.json`, or `.task-agy.settings.json` for a single session)
  holds `trustedWorkspaces` with the logical and the physical path of the base: in a
  folder that is not trusted, `agy` asks "Do you trust the contents of this project?"
  and the `-i` prompt waits behind that question. `agy` matches the exact path of its
  `$PWD`, and `--settings` saves nothing to the user's `agy` settings. Cleanup removes
  both files with the base. The reviewer stays
  read-only by its brief only: `agy` has no flag that takes the edit tools away, and
  `--mode plan` turns every request into a plan that waits for approval, so the reviewer
  could not run `pair.py send` either.
- `opencode-run --session <id> [--prompt <text>]`: the OpenCode writer's pane command (see
  `new.md` → *Task autonomy*): the first prompt goes through the server once the location
  lists the session's agent, then `opencode --auto --session <id>` starts without
  `--prompt`, so the session keeps its stage agent and model.
- `fresh [--then impl|finish|reviews]`: the same restart, in new conversations
  (`fresh.md`). It drops the recorded sessions (`--then finish`: the writer's only; the
  reviewer resumes its own with `--resume` or `--session`), marks the unread and held messages as
  read, and passes the first prompt of the purpose to the launcher as `TASK_CONTINUE`.
- `plan-open`: exit 1 on IMPL. `plan`, `review` and the gate scripts call it.
- `user-decided --stdin`: appends a user decision made on IMPL to
  `.task-user-decisions.md`. It works in both modes (`references/task-session.md` → *User decisions log*).
- `send` / `wait` / `status` / `log`: the message bus. Every message (main channel and
  threads) is one JSON line of `.pair/bus.jsonl`; `.pair/bus-state.json` holds the read
  cursor of each box (`<ch>:<role>`), the held FYIs and the `pending` writer request. A
  Claude Code or Antigravity agent runs `wait` as a background shell with no timeout: it exits on each
  batch and the agent starts it again; it wakes on each append (kqueue), with no polling. An OpenCode agent
  gets each delivery as ONE prompt. `send` holds an `FYI:` or `LANDED:` and releases the
  held ones as ONE message with the next other message to that role, a forwarded user
  message, `idle`, `flush`, the `Stop` of the holder's turn (`guard`), or at `PAIR_FYI_BATCH` (default 5) items: every delivery
  costs the peer a turn. Any `thread send` also releases the FYIs held for the writer.
  `thread close` exits 8 while the thread has an unread reviewer reply. `log` prints the
  journal (`--ch`, `--last`). An old task's per-file inboxes move into the journal once,
  on the first bus access.
- Events, not timers: the writer's waiter and `thread wait` read the server's event
  stream (`opencode api GET /api/event`, a child process killed on exit) for the
  reviewer's session. A turn that ends (`session.execution.succeeded` or `…interrupted`)
  with no reply after
  `PAIR_IDLE_GRACE_SECONDS` (default 3) becomes an `IDLE:` note to the writer (main
  channel, only while a request is `pending`) or `thread wait` exit 9;
  `session.execution.failed`,
  or a stream refused for `PAIR_DOWN_GRACE_SECONDS` (default 15), becomes `ERROR:` /
  `DOWN:` or exit 10 (`pair.md` → *Reviewer health*).
- `guard` (PostToolUse) also holds `LANDED: <files>` for the reviewer after each tool call of
  a Claude or Antigravity writer or its subagents that changed a worktree file, by any tool: it
  compares `git status` of each repo of the base with `.pair/landed-snapshot.json` (the first
  scan is the baseline), and adds the file of an Edit outside every repo. `.pair/`, `.scratch/`
  and `.task-*` never land. `guard` (Stop) releases what the agent held for its peer.
- `edit-guard`: the `PreToolUse` hook of a Claude or Antigravity writer (`Edit|Write|MultiEdit|
  NotebookEdit`, and the `agy` file writes; subagents included). It denies an edit to a file an `open` thread
  covers; an agreed or closed thread, `.pair/` and paths outside the base pass. It
  never blocks on its own error.
- `decided --topic <t> --stdin` and `thread close --status agreed|disputed` append the
  decision to `.pair/decisions.md`, the log both agents catch up from after `/clear` or
  a restart. A thread decision ends with `- messages: pair#<a>–pair#<b>`, the journal
  messages that led to it; the planner's `PLAN.md` copy leaves that line out. `pair.py`
  never writes the decision to `PLAN.md`.
- `thread open|send|resume|wait|close` / `threads`: one decision per thread, discussed
  with a reviewer subagent, in parallel with other threads. Its OpenCode session is a
  top-level, archived session on the agent and model of the pair reviewer session, with
  metadata `{"pair": <reviewer session>, "thread": <id>}`. Its permissions only restrict
  the agent's own rules: they deny edits and `artifact_publish` (an action a blanket allow
  does not grant) and turn each `ask` of the agent into a deny, since no terminal answers
  its permission requests; `thread resume` renews them. A broad ask of the user's (`shell
  ask *`) therefore leaves a thread unable to answer. They never add an allow, because a
  session's rules come after the agent's and the last match wins. An agent the server does
  not list fails the open. A child session would wake
  the pair reviewer after each of its turns. `thread close` keeps the session for
  `thread resume`; when the pair reviewer gets a new session, the thread sessions of the
  old one are deleted.
  A Claude Code or Antigravity writer runs each thread in a background liaison subagent, so the
  exchange stays out of its context (`pair.md` → *Liaison*). With an OpenCode
  reviewer, `send` refuses a writer `DECISION:`/`VIEW:`/`MERGE:` (exit 7): decisions
  never fall back to the one main reviewer session.
- Every prompt to OpenCode (main session or thread session) is `POST
  /api/session/<id>/prompt` with `{"text": …}`; the session carries the agent and the
  model. The reply is the queued inbox item; after a failed or empty reply `pair.py`
  reads the session's newest user messages and its inbox (a prompt waits there while a
  long tool call runs) until the prompt is stored
  (`PAIR_CONFIRM_SECONDS`, default 5). A dropped prompt fails the call; a failed `thread
  open` deletes its thread session and leaves no thread.
- Routing: the writer's `user-prompt` hook lists the threads of the current reviewer
  (`PAIR THREADS, newest first:`) with the rule that sends a follow-up to its thread
  (`pair.md` → *Liaison*, step 0).
- `PAIR_REAL_OPENCODE=1 python3 -m unittest test_pair` also runs the tests against the
  shared OpenCode server, in a temporary folder: the overlay and an OpenAI session need
  no model turn; the thread test starts two short turns on `PAIR_REAL_MODEL` (default a
  small Google model), interrupts them and deletes its sessions.
- `user-prompt`: the `UserPromptSubmit` hook of a Claude Code or Antigravity agent; it
  forwards each user message to the peer. `init` writes its settings to
  `.pair/claude-<role>-settings.json`, and a workspace's `new-task.sh` MUST start a Claude
  writer with `--settings` pointing at that file. An Antigravity agent gets the same hooks
  (`user-prompt`, `guard`, `edit-guard`, `session-start`) from
  `harness/antigravity/hook.py`, which runs them with the Claude Code payload when
  `PAIR_BASE` and `PAIR_ROLE` are set on the `agy` process: a workspace's `new-task.sh`
  MUST start an Antigravity writer with the `agy-command` line.
- `session-start`: the `SessionStart` hook (matcher `clear`) in the same settings file.
  After `/clear` it stops the stale waiter and re-arms the agent (the pair plugin keeps
  an OpenCode peer's pane on its pair session). `wait` also retires the stale waiter of its role.
- `pair-opencode-plugin/`: loaded by the task's OpenCode config; keeps the pane on
  the pair session after a `/new` there and forwards the user's text to it. It leaves the
  task's single-agent session alone: the one `pair.py opencode-args --single` records as
  `opencode_session` in `.task-stage`.
- A workspace's `new-task.sh` calls `pair.py init` and `brief` before `agtermctl session
  new`, and `pair.py launch` after it — only when it creates the session, never for an
  existing one.

## Changing a task's mode

`task switch --pair` / `task switch --single` apply to the selected worktree and run
`new-task.sh <branch> --open --pair` or `--open --single` (`references/status.md` →
*`switch`*). When `--pair` turns a worktree without `.pair/config.json` into a pair, ask the
user once through `ask-user`: **pair with OpenAI (OpenCode)**, **pair with Google (agy)** or
**pair with Claude Code**, unless the user already named one, and add `--provider
openai|google|claude` (`references/new.md` → *Pair provider*). Google pairs the writer with
an Antigravity reviewer; Claude Code pairs it with a Claude Code reviewer. An existing pair keeps its recorded provider. `task pair` enables pair mode for the current worktree: it runs `task switch
--pair` on it. Never `new <branch> --pair` on an existing worktree: the `new` path
stashes and rebases every repo. All of them behave like this:

- No live session → open one in the selected mode.
- A live session already paired → only select it.
- A live session without a reviewer → **replace** it: `pair.py respawn` opens a new
  session right after it and closes the old one. The writer resumes its recorded
  conversation (`claude --resume <id>` / `opencode --session <id>` / `agy --conversation
  <id>`, from `pair.py claude-args` / `opencode-args` / `agy-command`); the reviewer starts with
  the catch-up brief. The script refuses while that writer is busy, unless the request
  comes from the writer itself. `respawn` refuses with exit 5 while the old session has a
  companion. Tell the user the old session is being replaced first.

`switch --single` on a worktree started in pair mode opens a separate single-agent
session and keeps the paired one open; the pair plugin never forwards its prompts or moves its pane. The workspace skill gives it a distinct name and
includes it in cleanup.

## One budget per role

Each role has its own task budget (`references/task-session.md` → *Task budget*): the writer on its harness
and model, the reviewer on its own. Its subagents and pair threads spend from it. A role over
its budget stops alone: every tool of that role is refused until a raise, and `pair.py` sends
it no message or thread prompt (exit 11). Its peer gets one `BUDGET:` message (`../pair.md`).
A writer is raised by `task budget raise <n>%` in its pane. A stopped reviewer stops the writer
too: the writer asks the user in the main session, and the user types `task budget raise
reviewer <n>%` there.
`task switch --pair` turns the single budget into the writer's; `--single` uses the writer's.

## `pair`

**Triggers:** "task pair", "turn on pair mode", "continue this task in pair mode".

Resolve the current worktree's `$branch` (`references/worktree-helpers.md`). Outside a
worktree, say `task pair` must run from inside one (or use `task switch --pair`) and
stop. Then run `task switch --pair` on it (`references/status.md` → *`switch`*).
