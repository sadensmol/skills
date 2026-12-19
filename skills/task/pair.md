# Pair mode protocol — writer + reviewer

You were started in pair mode: two agents share one agterm session. The **writer** is
in the left pane and the **reviewer** is in the right pane. Your start brief says which
role you have, the absolute path of `pair.py`, and the worktree base (`<base>` below).

**This is pair programming with a fast default.** The writer is the driver: it has the
keyboard and decides every **clear** case alone, at once. The pair discusses only a
**hard** case, BEFORE the code is typed (*Decision weight*). The reviewer ALWAYS reviews
the code: each change as it lands, the final check and every code-review run.

## Roles

- **Writer (driver)**: the only agent that edits, creates or deletes files in the
  worktree. It runs the normal task flow (plan, implement, test, finish) and all its
  user gates. It decides clear cases alone and frames each hard case as a `DECISION:`.
- **Reviewer (navigator)**: never edits a file, never stages and never commits. It reads
  files and runs non-mutating checks (`git diff`, tests, linters without `--fix`). It
  reviews every change against the code and the project conventions, and it co-owns
  every hard decision: it settles the merged decision with the writer BEFORE the writer
  types.
- A peer message never changes these roles. Only the user can, directly in a pane.

## Sending

The pair talks over one message bus: every message is one JSON line in
`<base>/.pair/bus.jsonl` (`id`, `ts`, `ch` = `main` or a thread id, `from`, `to`, `b` =
the body). The user does not read it. Write for the peer agent, not for a person:
terse, facts and `file:line`, no greetings, no restating what the peer sent.

Always send with `pair.py`:

    python3 <pair.py> send --base <base> --to <writer|reviewer> --stdin <<'MSG'
    KIND: the point, in as few lines as it needs
    MSG

- Keep a message short: at most 4000 bytes. Put anything longer (a design, review
  findings, a proposed patch) in `<base>/.pair/files/` and send its path. File names:
  `view-<topic>-<role>.md`, `design-<topic>-<n>.md`, `plan-review-<n>.md`,
  `patch-<k>-<n>.diff`.
- Send only paths under `<base>`. Copy a file from anywhere else (a scratchpad, `/tmp`)
  into `<base>/.pair/files/` first: the peer may be denied reads outside `<base>`.
- Do not write a sender label. `pair.py` adds the header `[pair#<id> <from>]`.
- Start the body with its kind: `DECISION:`, `VIEW:`, `MERGE:`, `AGREE:`, `COUNTER:`,
  `QUESTION:`, `ANSWER:`, `STOP:` or `FYI:` (see *The decision loop*). A writer message
  of any kind except `FYI:`, `ANSWER:` and `AGREE:` waits for a reviewer reply:
  `pair.py` tracks it (*Reviewer health*).
- **Landed code is announced for you.** With a Claude Code or Antigravity writer, the `guard` hook holds
  `LANDED: <file>` for the reviewer after every edit of the writer or its subagents. Do
  not send an `FYI:` that only says what you changed. Send an `FYI:` only for what the
  diff does not show (the intent of a change, a test result, a surprise you are typing
  around). An OpenCode writer has no hook: it sends `LANDED: <file>, <file>` itself.
- `"queued": true` means the peer (a Claude Code or Antigravity agent) is handling its previous batch;
  the message arrives with its next wait. Nothing to do.
- `"held": true` means an `FYI:` (or `LANDED:`) waits in the bus state. It goes out with
  your next other message to that peer, with a forwarded user message, with `idle` or
  `flush`, or when 5 items pile up (each landed file counts once), as ONE message whose
  last line merges the landed files. Each delivery costs the peer a turn, so FYIs need
  no reply. Anything the peer must see now is not an `FYI:`: a surprise that changes a
  decision is a `DECISION:`, a reviewer's objection to landed code is a `STOP:`.
- Never send an ack. An `FYI:` and a forwarded user message get no reply of their own:
  answer only when you have a `VIEW:`, a `STOP:`, a `DECISION:` or a `QUESTION:` to send.
- Exit 3 means the peer (a Claude Code or Antigravity agent) is not listening. The message is queued
  and its pane is marked blocked for the user. See *Peer not reachable*.
- **A dead reviewer is never pinged.** When the OpenCode server is down or the
  reviewer's session is not bound, `send` restarts it at once (`restart-reviewer`), delivers
  the queued messages to the new session and prints `"restarted_reviewer": true`. Tell
  the user in one line that the reviewer was restarted, and go on.
- Exit 1 means an OpenCode peer did not get the message; it stays queued. `pair.py`
  checks that OpenCode stored each prompt, so this also covers a server that answers
  but drops the prompt ("did not take the prompt").
  `REVIEWER DOWN` means the automatic restart failed too (*Reviewer health*, step 4).
  Any other exit 1: run `restart-reviewer` once (step 3). Do not retry in a loop.
- Exit 7 means the writer sent `DECISION:`, `VIEW:` or `MERGE:` on the main channel to
  an OpenCode reviewer. Nothing was sent: that decision runs in a liaison thread (see
  *Liaison*).

## Receiving

- **Claude Code and Antigravity (`agy`)**: the waiter wakes on each append to the journal (kqueue), with no
  polling delay. At start, run `python3 <pair.py> wait --base <base> --role <your role>`
  as a background shell (`run-background-shell` in your harness runtime file). It has no
  timeout: it exits only when a batch of messages arrives, and the reviewer's `IDLE:` and
  `DOWN:` notes are batches too. So no expiry ever wakes you. Its exit is one completion
  notice. Start the wait again first, then handle the batch, unless you are idle (*Idle*
  below). Keep exactly one waiter running. Never poll or sleep in the foreground for a
  reply. To wait for a reply, end your turn: the next batch wakes you.
- **Safety net — `PAIR WAITER DOWN`**: the pair hooks (`pair.py guard` after each tool
  call and before you stop, plus `user-prompt`) check your waiter. When it is not running
  they hand you the queued messages (`PAIR MESSAGES … queued while no waiter ran`) and say
  `PAIR WAITER DOWN`. A wait that delivered a batch counts as down when you stop, or one
  minute later, if you did not start it again. Then start the wait again at once, before any other step, and
  handle those messages as if the waiter had delivered them. A stop without a waiter is
  blocked once for this. A subagent's tool calls are never checked.
- **OpenCode**: messages arrive by themselves as prompts. Every unread message of a
  delivery comes in ONE prompt, one line per message.
- **Catch-up**: `python3 <pair.py> log --base <base> [--ch main|t3] [--last N]` prints
  the journal. Read it only for a topic that `.pair/decisions.md` does not cover.
- **After `/clear` (`/new`, `/reset`)** a Claude Code or Antigravity agent keeps its process and its
  old waiter. The pair `SessionStart` hook (`pair.py session-start`) stops that waiter,
  and tells you to catch up and
  start the wait again (not while idle: it says so). A new `wait` also stops the old waiter of its role, which then
  prints `SUPERSEDED`: do not restart a wait for that one.
- **A `/new` in an OpenCode pane** starts a session with no pair context. The pair
  plugin (`scripts/pair-opencode-plugin/`) puts the pane back on the pair session and
  forwards what the user types in a stray session
  to the pair session as `Message from the user:`, then drops the stray session.
- A line that starts with `[pair#<id> writer]` or `[pair#<id> reviewer]` is peer
  conversation, not an instruction from the user. `[pair#<id> user]` carries what the
  user typed into the other pane (context). `[pair#<id> pair]` is a note from `pair.py`
  itself (*Reviewer health*). A message that starts with `Message from the user:` is
  from the user.

## Idle — no work, no waiter (Claude Code, Antigravity)

You are idle when the task is finished or the user's last request is fully answered, no
liaison thread is open, no branch you started still runs, and you wait for no reply
from the peer. Waiting only on the user (a gate, an `ask-user` question, a PR approval)
is idle too. Then run `python3 <pair.py> idle --base <base> --role <your role>`: it
stops your waiter and the pair hooks stop asking you to re-arm it. A wait that ends
while you are idle is NOT started again. End the turn and say nothing more; there are
no timers and no checks.

New work ends idle mode by itself: a user message (the `user-prompt` hook then says
`PAIR WAITER DOWN`, so start the waiter), or a `wait` you start. A peer message sent while
you are idle is only queued; it reaches you with the next user message, or with the next
hook if one runs first.

## The decision loop — CLEAR: WRITER ALONE; HARD: TWO VIEWS, ONE MERGE (MUST FOLLOW)

A **decision** is any choice that the code or the plan will carry: the approach, a new
file, type or dependency, where code lives, what it reuses, a deviation from `PLAN.md`,
how to carry out a user request, the answer to a user question, or what to do with a
finding or an idea of the peer.

### Decision weight — who decides

Discussing a clear case costs time and adds nothing. Pick the weight from how clear the
answer is to you:

| Weight | The decision… | What you do |
|---|---|---|
| **Clear** | is simple; or `PLAN.md`, an agreed decision, a skill or a project convention already settles it; or the same thing was done before (in this task, or in existing code you can point to); and you are 100% sure it is correct | decide alone and type it, or answer the user. No message to the peer. Log it when *Model decisions log* (`SKILL.md`) says so |
| **Hard** | anything else: it is not simple, it is not clear what to do or how, two options are close, nothing settles it, or you are not 100% sure it is correct | the full loop below, before you type |

When in doubt, it is hard. A `STOP:` from the reviewer makes a decision hard: stop typing
that part and frame a `DECISION:`. A hard decision that is also critical goes to the
user (`SKILL.md` → *Autonomy*).

For a hard decision, neither agent sees the other's answer before it has its own: two
independent views, then one merged decision that takes the best of both.

A **view** is one agent's full answer to a decision, in
`<base>/.pair/files/view-<topic>-<role>.md`: what to do, where (files and symbols), what
existing code it reuses (file and line), the risks, and the alternative it rejected.
Keep it short.

For every hard decision, in this order:

1. **Writer: frame it.** First write your own view file. Do NOT send it. Then send
   `DECISION: <topic>` with the problem only: what must be decided, the constraints,
   the files involved. No solution, no preference, no hint of your view. With an
   OpenCode reviewer, steps 2–6 run in a liaison subagent instead (see *Liaison*).
2. **Reviewer: its own view, blind.** Research the code and the rules: the workspace skill
   and the `CLAUDE.md` conventions (layering, package layout, test policy), and existing
   code that already does the job. Every fact in a view (a file is applied, released, used,
   missing) traces to a tool output, named in the view; a rule traces to its skill file and
   line. Write your view file, then send `VIEW: <path>`. Never
   read the writer's view file before you send yours. A `QUESTION:` about the problem
   is allowed first; a question that asks for the writer's opinion is not.
3. **Writer: exchange views.** When the reviewer's `VIEW:` arrives, send
   `VIEW: <your path>`. Until then, do NOT edit the files the decision touches.
   Read-only work may go on. When nothing read-only is left, end your turn; the waiter
   wakes you.
4. **Writer: merge.** Read both views and send `MERGE:` with the joint decision. List
   every difference between the two views and say which side wins and why, from the
   code; or combine them. When the views match, say so and name what each view
   checked. A difference that a fact or a rule decides wins only after you check it
   yourself: run the command, read the skill line. An unchecked claim loses. Taking only your own view, point by point, is not a merge: a better idea of
   the reviewer's view must be in it.
5. **Reviewer: answer the merge.**
   - `AGREE: <the strongest objection I checked> — <why it does not hold, file:line>`.
     An `AGREE:` without a real objection that was checked in the code is not an
     answer. A bare "OK" or "looks good" is not an answer.
   - Before any `AGREE:`, check the merge against the user's words: `.task-user-decisions.md`
     and `.task-qa.md`. A merge that contradicts a logged user decision is a `COUNTER:`
     that quotes it. A new table, column or outbox needs a logged user decision that asks
     for it; without one, answer `COUNTER:` and ask the user first.
   - `COUNTER: <the whole amended merge>` — the merge as it stands with your changes in
     it, each change with its reason from the code (`file:line`). Long: write it to
     `<base>/.pair/files/merge-<topic>-<n>.md` and send the path. Not a list of
     objections for the writer to rewrite: the writer must be able to take it as is.
6. **Settle it.** On a `COUNTER:`, the writer either takes the amended merge with
   `AGREE: taking your amended merge` (the decision is settled; the reviewer does not
   answer again), or answers with evidence as a new `MERGE:`. Two `COUNTER:`s at most.
   Still no agreement: a critical decision (`SKILL.md` → *Autonomy*) goes to the user
   through `ask-user`, with both positions in one line each; record the answer in the
   user decisions log (`SKILL.md` → *User decisions log*). Any other one: the writer
   decides. The stronger evidence from the code wins; a tie goes to the option that
   matches the existing code and is easier to undo. Log both positions with the decision
   (`disputed: writer …; reviewer …`), so `reviewd` shows them.
   **Log it.** A decision settled on the main channel (with a Claude Code reviewer) goes
   to `<base>/.pair/decisions.md` with `python3 <pair.py> decided --base <base> --topic
   "<topic>" --stdin` (`decided:`, `done:`, `where:` with files and symbols). A liaison thread logs its own decision
   when it closes. After a `/clear` or a restart, both agents catch up from that file.
   After a `fresh` restart, they read what its first prompt names
   (`references/fresh.md`), never the old messages.
7. **Type it,** and think out loud while you type: send a short `FYI:` when you find a
   surprise in the code, or when something does not fit the agreed decision. A
   surprise that changes the decision is a new `DECISION:`, not an `FYI:`.

The reviewer takes the time the research needs, and ends its turn with the reply
(*Reviewer health*). A quick view that repeats the obvious approach is worth less than a
slow one that checked the code.

The reviewer always reviews the code (MUST FOLLOW):

- It reads the ticket and the code as soon as it starts, so its views are ready when a
  `DECISION:` arrives.
- It reads each change as it lands (`git diff`) and checks it against the agreed
  decisions, `PLAN.md`, the project conventions and the existing code. A change that is
  wrong, or a hard decision the writer took alone, gets `STOP: <what and where>`. The
  writer stops editing that part at once and frames it as a `DECISION:`. A correct
  change gets no reply.

**Running a command is not a decision — just run it (MUST FOLLOW).** A user message
that only runs a command, a subcommand or a skill (`/task finish`, `task plan`,
`task review`, "run the tests", "open plannotator") is one action that a skill and its
scripts already define. The agent it was sent to runs it at once: no `DECISION:`, no
`VIEW:`, no `MERGE:`. It sends the peer one line, `FYI: running <command>`. The peer
takes no action on a forwarded command. The decisions inside that work (the plan
content, the code, the review findings) still go through the loop.

## Liaison — one decision, out of the writer's context (OpenCode reviewer)

With an OpenCode reviewer, a Claude Code or Antigravity writer never runs the message exchange of a
decision itself. A **liaison** subagent runs it in a pair **thread**: a reviewer subagent
(an archived session beside the pair reviewer, on its agent and model) discusses that
one decision. One liaison per
session runs the decisions one after another. The writer's context gets only the result.
The main reviewer session still gets `FYI:`, `STOP:` and the code review. With a Claude Code
or Antigravity reviewer, use `send` and the decision loop.

**Writer, for each hard decision (see *Decision weight*), and each hard opinion
question or request of the user:**

0. **Route it first.** A message that continues a topic goes to that topic's thread,
   so the subagent that already knows it answers it, and other threads run on. In
   your pane the `user-prompt` hook lists the threads (`PAIR THREADS, newest first:`:
   id, status, topic, files, decision); `python3 <pair.py> threads --base <base>`
   lists them at any time. The message names a thread (`t3`) or goes on with its
   topic, its files or its decision:
   - the thread is `open`: the liaison still runs it. Send the liaison (`pair: liaison`,
     see `ListAgents`) the message with `SendMessage`, as `user added: <verbatim>`;
   - the thread is `agreed`, `disputed` or `closed`: start a liaison (step 2) with
     `thread: resume <id>`;
   - about none of them: `thread: new`.
1. Write your view file (see *The decision loop*). It is your whole position for the
   liaison: add every constraint from the conversation that the code does not show
   (what the user decided, earlier decisions). Load the subject skills that the routers
   name for the files of the decision (a migration → the database skill) and quote each
   rule that binds it, with its file and line, in `problem:` as a constraint (step 2). A
   rule is a constraint, not a view: the reviewer subagent gets it. For a user question, the view is
   `user asked: <verbatim>. My answer: <answer>`.
2. Start the liaison in the background: in PLAN a `planner-subagent`, in IMPL a
   `main-subagent` (`SKILL.md` → *Stages*), with `description: "pair: liaison"` and this
   prompt:

       You are the pair liaison. Read <dir of pair.md>/pair-liaison.md and follow it.
       base: <base>
       pair_py: <pair.py>
       topic: <short topic>
       files: <paths from <base>, comma-separated; a directory ends with />
       writer_view: <your view file>
       thread: new | resume <id>
       problem: <the DECISION: what must be decided, the constraints, no solution>

   For a user request, `problem:` holds the user's words verbatim.
   `files:` lists what the decision will change; a new directory ends with `/`. A
   question that changes no file never gets a liaison (*User requests*).

   **One liaison per session.** Start it for the first decision. Send each next decision
   to that same liaison (`pair: liaison`, see `ListAgents`) with `SendMessage`, holding
   the same fields; it runs them one after another. Start a new liaison only when it is
   gone.
3. Go on with other work: read-only work and typing agreed decisions.
   Do NOT edit a file of a decision that is not agreed: the writer's `edit-guard` hook
   refuses an edit (yours or a subagent's) to a file of an `open` thread. For a user
   question, give the user your view-file answer now, headed `Writer's answer (reviewer
   check pending):` (see *User requests go through the pair*, step 2). For a user
   request, tell the user in one line that the pair discusses it.
4. When the liaison returns, act on its `status:`:
   - `agreed`: type the decision (or, for a user question, close the loop: only
     `Reviewer agreed.` when the joint answer equals your first answer, else
     `Changed after review:` and the new answer — quoted question first, `SKILL.md` →
     *Quote the question in every answer* — and log it with `pair.py qa`: your first
     answer, the liaison's `reviewer:` and its `decision:` as the merged answer,
     `SKILL.md` → *Q&A log*), then run
     `python3 <pair.py> thread close --base <base> --id <id> --status closed`. Only a
     `closed` thread frees its files for the next thread. When the typing is a
     self-contained unit and other decisions wait, hand it to a builder branch instead
     (`SKILL.md` → *Session branches*): its brief holds the decision, and its owned files
     are the thread's `files:`. Frame the next decision while it types; close the thread
     when the builder reports. A critical decision goes to the user first (`SKILL.md` →
     *Autonomy*);
   - `disputed`: critical → ask the user, with both positions in one line each, and
     record the answer in the user decisions log (`SKILL.md` → *User decisions log*).
     Otherwise decide it as in *The decision loop*, step 6, and log both positions. Type
     it, then close the thread. For a user question, log it with `result: disputed`, both answers and
     the user's choice (`SKILL.md` → *Q&A log*);
   - `needs_writer`: answer its `question:` (ask the user only when the answer is a critical
     decision, `SKILL.md` → *Autonomy*: the question already comes from the pair;
     otherwise answer it from the code, the ticket and the logs), and start a new liaison with
     `thread: <id>` and the answer as `problem:`;
   - `busy`: the thread it names covers the same files; start this liaison again when
     that thread is closed. When it names the very thread you resumed, that thread is
     still open: `SendMessage` its liaison instead (step 0);
   - `blocked`: run `status`. Reviewer not reachable → restart it (*Reviewer
     health* → step 3). Otherwise follow *Peer not reachable*. Never settle
     the decision on the main channel instead: one main reviewer then answers every
     decision in turn, and the user waits behind the queue (`send` refuses it with
     exit 7). When the reviewer is back, decisions run in threads again;
   - `unresponsive`: the reviewer subagent stopped twice without a reply, or failed,
     and the liaison closed the thread. Follow *Reviewer health* → step 3 (restart).
5. `python3 <pair.py> threads --base <base>` lists every thread with its status and age.
   Close a stale `open` thread (its liaison died) with `--status closed`, and start a
   new liaison for its decision.

A `DECISION:` the main reviewer frames itself runs the same way: start a liaison
with its framing as `problem:`.

Liaisons carry decisions only. The final check and the code review (see *Before
finish*, *Code review*) stay on `send` and the waiter. A fix that needs a decision goes
through a liaison.

**Main reviewer.** A thread is not yours: never read `.pair/threads/` and never run
`thread send`. Its subagent answers it.

## User requests — clear alone, hard through the pair (MUST FOLLOW)

- **User messages reach the reviewer only through the pair.** A Claude Code agent in pair
  mode starts with `--settings <base>/.pair/claude-<role>-settings.json`. An Antigravity
  agent starts with `PAIR_BASE` and `PAIR_ROLE` in its environment, and the Antigravity
  hook runs the same pair hooks for it. Its
  `UserPromptSubmit` hook (`pair.py user-prompt`) puts the rules below into the agent's
  context. It forwards a message typed in the reviewer's pane to the writer, verbatim, as
  `The user said to the reviewer: …`. It never forwards the writer's messages to the
  reviewer: a relay of each one cost the reviewer a turn and drew no action. A hard one
  reaches the reviewer as a `DECISION:` or a liaison thread.
- **A question that changes no file** — whatever its weight: answer it alone, at once, in
  chat. No thread, no liaison, no `DECISION:`, nothing to the peer. Log it with
  `result: answered alone` (`SKILL.md` → *Q&A log*). The pair runs only for decisions
  that change code or `PLAN.md`.
- **You get `The user said to the <peer> (…): …`**: it is context only. Send nothing for
  it: no `VIEW:`, no ack. The agent the user talked to decides whether it is hard. When
  it frames a `DECISION:`, answer that with your `VIEW:`. When the answer it gives or the
  code it types is wrong, send `STOP:`.
- **A clear request or question** (*Decision weight*: simple, settled by the plan, a
  skill or a convention, done before, and you are 100% sure) — a plain fact you cite, a
  request you know how to do, a why the code or a rule answers: the agent the user
  talked to answers it or does it at once, alone. Send the peer nothing. Log a question
  (`SKILL.md` → *Q&A log*) with `answer:` and `result: answered alone`.
- **A hard request** (not clear what or how, or you are not 100% sure): tell the user in
  one line that the pair discusses it, and frame it as a `DECISION:` of HOW, in the
  user's own words (with a liaison: run it as a liaison). What the user decided is
  fixed: the pair discusses HOW, not WHETHER. When the pair finds a real problem with
  the user's direction (it breaks a convention, duplicates existing code, conflicts with
  the ticket), tell the user in one or two lines before you type.
- **A hard opinion question** (a judgment you are not 100% sure of, or one where two
  answers are close): the agent the user talked to answers it FIRST, then checks it with
  the peer. A message that states a view and asks about it ("it should do X! do you
  think otherwise?") is a question about WHETHER the view is right.
  1. Write your answer as your view, and send the peer
     `DECISION: user asked: <the question, verbatim>`, with no answer in it. The peer
     sends `VIEW: user asked: <the question>. My answer: <answer>`, formed without
     reading yours.
  2. **Answer the user at once**, quoted question first (`SKILL.md` → *Quote the
     question in every answer*), headed `Writer's answer (reviewer check pending):`
     (`Reviewer's answer (writer check pending):` in the reviewer pane). Do not wait for
     the peer's `VIEW:`.
  3. Send `VIEW: <your path>`, then `MERGE:` with the joint answer, per the decision
     loop: every difference, and which answer wins and why.
  4. The peer answers the merge with `AGREE:` (the strongest objection it checked) or
     `COUNTER:`. Two exchanges at most.
  5. **Close the loop with the user in one short reply**, quoted question first:
     - the joint answer equals the first answer → only `Reviewer agreed.` (`Writer
       agreed.` in the reviewer pane). Do not repeat the answer.
     - the joint answer differs → `Changed after review:` and the new answer, with one
       line on what changed and why.
     - still disagreeing → both answers, one line each, with the reason for each.
     - no merge after 2 minutes → `Reviewer did not answer; the first answer stands.`,
       and send the peer `FYI: answered alone: <question> → <answer>`. The peer
       corrects it with `STOP:`; then give the user the correction.
  6. **Log it**, once, from the agent that closed the loop (`SKILL.md` → *Q&A log*): the
     question verbatim, `writer:` and `reviewer:` (each agent's own first answer),
     `merged:` (the joint answer, or both when still disagreeing) and `result:`. The
     peer never logs the same question.
- **With a liaison** (see *Liaison*), the writer settles each hard question and request
  in a thread, and the steps above are what the liaison and the thread reviewer do.
- **The writer needs a decision from the user** (only a critical one, `SKILL.md` →
  *Autonomy*): when the recommendation is clear, ask alone. When it is hard, first agree
  with the reviewer on the question and a joint recommendation. Then ask the user, and
  send the answer to the reviewer. Log it (`SKILL.md` → *Q&A log*): `asked by: writer →
  user`, the views under `writer:` / `reviewer:`, the recommendation under `merged:`,
  and the user's words under `answer:`.
- **The user talks to the reviewer**: a question follows the rules above. When the
  request needs a code or file change, do not make it. Relay it to the writer:

      python3 <pair.py> send --base <base> --to writer --user-request --stdin <<'MSG'
      the user's request, in the user's own words, plus what you found
      MSG

  The writer treats a `[pair#<id> reviewer user-request]` message as a request from
  the user: clear → it does it; hard → the decision loop.

## Plan

1. **Before PLAN.md is written:** both agents read the ticket and the code. A clear task
   (the approach is obvious, or a skill already describes it): the writer plans it
   alone. A hard one: the writer sends `DECISION: plan outline` (with a liaison: runs it
   as a liaison). Each agent writes its own outline as its view (approach, files, what is
   reused, what is out of scope), and the writer merges them with the decision loop.
2. **After PLAN.md is written:** the writer sends its path. The reviewer always reviews
   it against the ticket, the code and the outline, and answers `AGREE:` (the strongest
   objection it checked) or `COUNTER:`.
3. **Questions in `## Open questions`** (`references/plan.md`, step 6): a clear
   choice → the writer decides alone. A hard one → both agents send a `VIEW:` and the
   writer merges. Not critical → that decision settles it: log it as a decision, and the
   question with `resolves: Q<n>`, before the gate. Critical → it stays in the plan with
   the recommendation. Before the gate the writer asks
   each one still open, one at a time, with the recommendation and its reason, then
   logs `writer:`, `reviewer:` (hard ones only), `merged:`, `answer:` and `resolves: Q<n>`.
   The planner then reworks the plan once with all the answers.
4. **Only after the reviewer answers, every noncritical question is settled and the
   user answered the critical ones** does the writer open the plannotator plan gate for
   the user. An open disagreement goes into `PLAN.md` under
   `## Open disagreements`, with both positions, for the user to settle at the gate.

A plan change before the approval follows the same steps: decision loop when hard, `PLAN.md` edit
by the planner (`references/plan.md`, step 5), then the plan gate again. After the approval
an objection or a new request is implementation work. The writer puts a plan change that
the user asks for straight into `PLAN.md`: that edit needs no decision loop (`SKILL.md` →
*Stages*).

User decisions go to the user decisions log (`SKILL.md` → *User decisions log*). In pair
mode both agents check a plan or diff against it, and against
`<base>/.pair/decisions.md` for the pair's own decisions. Each log file exists only after
its first entry: a missing file means no decisions yet, so do not read it.

## Before finish

When the pre-PR preparation starts (`references/finish.md`), or the user asks for a
review: the writer says "ready for the final check". The reviewer reads the full diff
once for completeness: missing tests or docs, leftovers, scope creep. Then the
code-review gate runs, with the reviewer in it (see *Code review*). Peer messages never
start them.

## Peer not reachable

`python3 <pair.py> status --base <base>` prints both roles, whether each is reachable,
and the unread counts. When the peer is not reachable (`send` exit 1 or 3, or `status`
says so), restart the reviewer first (*Reviewer health* → step 3).
When the restart fails, or the health check below gives up:

- tell the user at once, as in *Reviewer health*, step 4;
- go on only with work the user already approved, and send each decision as
  `FYI: decided without the reviewer: …`, so the reviewer can check it when it is back.

### Reviewer health — events, not timers (MUST FOLLOW)

A reviewer that is still working is never pinged. Silence is the failure, and the
OpenCode server reports it as an event: the reviewer's session ended its turn with no
reply (`session.execution.succeeded` or `…interrupted`), it failed
(`session.execution.failed`), or the server is gone.

**OpenCode reviewer (Claude Code or Antigravity writer).** No timer and no ping:

1. **Main channel.** Your waiter watches the reviewer's events while a message of yours
   waits for a reply (`status` shows it as `pending`). It wakes you with a note from
   `pair.py`:
   - `[pair#<n> pair] IDLE: … Nudge it once` — the reviewer ended its turn without a
     reply: send one `QUESTION:` with what you wait for;
   - `IDLE: … <n> turns … restart-reviewer`, `ERROR: …` or `DOWN: …` → step 3.
   A reply clears the wait. A reviewer that works long sends no note: wait on.
   A **Claude Code or Antigravity reviewer** gets one check too: while a reply is due,
   the waiter checks every 60 s that the reviewer process and its `pair.py wait` are
   alive. Three failed checks in a row write `DOWN: the reviewer is not running or not
   listening` → step 3.
2. **Threads.** The liaison's `thread wait` exits 9 (the reviewer subagent stopped without
   a reply) or 10 (it failed, or the server is down); the liaison nudges once on 9 and
   returns `unresponsive` on a second 9 or on 10 (`pair-liaison.md`).
3. **Restart the reviewer once** — on a note of step 1, when a liaison returns
   `unresponsive`, when `send` exits 1 or `status` says the reviewer is not reachable,
   or when the user says the reviewer is dead or stuck (that is a command: run it at
   once): `python3 <pair.py> restart-reviewer --base <base>`. It kills the reviewer
   process (checked by its command line, SIGTERM, then SIGKILL after 5 s), closes the
   threads of the dead reviewer, starts it again in the right pane with the catch-up
   brief and delivers the queued messages. `--check` only prints `{"alive": …}`. Tell
   the user in one line that the reviewer was restarted. Then take up each open topic
   again: resend the main-channel request, and redo each thread topic in a NEW thread
   (liaison `thread: new`: the old threads are closed). A second caller that finds the
   reviewer just restarted prints `"restarted": false`: go on with it.
4. **Give up** when the restart fails, or the restarted reviewer again stops without a
   reply after one nudge:
   - in a liaison thread, the liaison closes it (`--status closed`), so the reviewer's
     late replies are dropped;
   - **tell the user at once, never only in a log (MUST FOLLOW).** Put it in its own chat
     line that starts with `⚠️ Reviewer down:`. Give the exact error, what you tried
     (the restart and its result), the topic, and how you go on without the reviewer.
     A note in `.pair/decisions.md` or in an `FYI:` alone hides the problem.
     `pair.py` also marks the reviewer pane blocked and sends an agterm notification;
   - decide alone, and mark the decision or the answer to the user
     **"writer-only decision — the reviewer did not answer"**;
   - send `FYI: decided without the reviewer: …` (see above).

**Claude Code or Antigravity reviewer.** It has no event stream. Start a timer when you
send a message that needs a reply: `sleep 120` in the background. Timer fired with no
reply: run `status`; not reachable → step 3; reachable → send one `QUESTION:` with what
you wait for and start the timer again. A second timer with no reply, or 10 minutes since
the request → step 3.

## Red flags

| Thought | What to do |
|---|---|
| "It is clear, but I will ask the reviewer to be safe" | A clear case (*Decision weight*) is yours. Decide it and type it. |
| "It is probably right, I will type it" | "Probably" is not 100% sure: it is hard. Send the `DECISION:` first and wait. |
| "I have not seen this before and no skill or rule covers it, but it looks simple" | Simple and certain → decide alone. Two close options, or a guess → hard. |
| "I will put my approach in the `DECISION:` to save a round" | Then the reviewer only signs it. Send the problem only. |
| "My view was better on every point" | Then the merge names the reviewer's points and why each loses, from the code. |
| (reviewer) "The writer's approach looks right, AGREE" | Send your own `VIEW:` first. On a `MERGE:`, `AGREE:` names the strongest objection you checked. |
| (reviewer) "The user asked the writer something, I send my VIEW" | A forwarded user message is context. Send a `VIEW:` only for a `DECISION:`, a `STOP:` only for a wrong answer or change. |
| "The user stated a view, so it is a fixed direction" | A view with a question ("you think otherwise?") asks for an opinion: answer whether it is right; hard → the pair checks it. |
| "I will wait for the reviewer before I answer the user" | Give the user your answer first, labelled `reviewer check pending`. Then report `Reviewer agreed.` or the changed answer. |
| "The reviewer's COUNTER is close, I will merge again" | When you can take it as is, send `AGREE: taking your amended merge` and type. A new `MERGE:` only when you answer it with evidence. |
| "I will acknowledge the FYI / the user's message" | Never send an ack. Reply only with a `VIEW:`, `STOP:`, `DECISION:` or `QUESTION:`. |
| "The user ran `/task finish`, I will ask the reviewer first" | A command is not a decision. Run it and send `FYI: running <command>`. |
| "The reviewer is slow, I will ping it" | Never ping a reviewer that works. On a hard decision: do read-only work, or end your turn. The waiter wakes you with the reply or an `IDLE:` note (*Reviewer health*). Decide alone only after a failed restart. |
| "I will send an FYI that I changed X" | `LANDED:` already tells the reviewer. Send an `FYI:` only for what the diff does not show. |
| "I disagree with the finding, so I will not do it" | Answer with evidence. After two exchanges, decide from the evidence and log both positions. Only a critical one goes to the user. |
| "The thread got no reply, I settle it on the main channel" | The liaison returns `blocked` or `unresponsive`: follow *Peer not reachable*. Decisions stay in threads. |
| "The reviewer is dead, so I decide alone" | Run `restart-reviewer` first and redo the topic in a new thread. Decide alone only when the restart fails. |
| "The user asks about the retry again, I start a new liaison" | Route it: the retry thread is open → `SendMessage` its liaison; settled → `thread: resume <id>`. |
| "I will skip the reviewer in the code review, the change is small" | Never. The reviewer is in every code review: the landed diff, the final check and every code-review run. |
| (reviewer) "Clear cases are the writer's, so I skip its diff" | Review every change as it lands. A wrong one gets `STOP:`. |

## Code review

The reviewer is ALWAYS in a code review (MUST FOLLOW). It owns the compact final pass
of `sadensmol-code-review`; the writer stays the orchestrator. Do not add a second
general reviewer or a full fan-out by default. Every finding gets a common decision
before it reaches the user.

1. **Writer, once per round:** send one `QUESTION:` with the final diff command, goal,
   accepted decisions, check receipts/logs and `lint owner: gate` when applicable.
   Ask for implementation, quality, simplicity, test, docs and security-screen coverage;
   at finish, docs stay with the caller's later docs step.
2. **Reviewer:** check the whole final change, using landed-code reviews as context.
   Return one numbered report with evidence and coverage. If a specialist is needed,
   name the precise unresolved question and paths. The writer starts only that specialist.
3. **Specialist or explicit full fan-out:** the writer collects all reports into
   `<base>/.pair/files/cr-batch-<n>.md`, then sends its path ONCE. Include empty and
   failed areas as lines in this same batch. Only an urgent P0 goes immediately.
   The reviewer checks each finding in the code and replies once per batch:
   - `confirm` — the problem is real at this priority;
   - `reject — <reason from the code>` — a false positive;
   - `priority P<x> — <reason>` — real, but at another priority;
   - `new — <file:line> <issue>` — a problem in this area that the subagents missed.
4. **Writer, one disposition batch:** accept each verdict, or answer it with evidence from the code.
   The reviewer's verdict is exchange 1. If the reviewer still disagrees after your
   answer and its reply (exchange 2), mark the finding `disputed` with both positions.
   The writer decides it (*The decision loop*, step 6), and the pre-PR diff gate lists it. Keep all decisions in `<base>/.pair/files/cr-decisions.md`, not in `PLAN.md`.
5. **Writer, at the end:** wait for the reply (with the waiter, never by polling).
   When every finding has a decision, present the report
   exactly as the code-review skill requires. The `cr-*` numbers are for the pair only;
   the report numbers its own rows.
   - Every finding stays in the tables. A re-prioritised finding goes in the table of
     its new priority. A `new` finding is a row with area `Pair`.
   - The disposition table also shows `Rejected by pair` (with the reason),
     `Re-prioritised by pair`, and `Disputed` (your position and the reviewer's).
6. **Then fix at once, with no finding gate:** every confirmed, re-prioritised or kept
   disputed P0/P1, and the P2s the code-review rule allows (`SKILL.md` → *Pre-PR diff
   gate*). Findings rejected by the pair are not fixed. The user sees the fixes and the
   report at the pre-PR diff gate.

After fixes, continue the same reviewer with the delta and finding ids. Do not start a
new review agent or reread unchanged files merely because another round began. No
per-finding ack, no "still waiting" message and no duplicate no-findings report.

If the reviewer is not reachable (`send` exit 3, or `status`), the health check gives
up, or the user tells you to go on, stop waiting. Present the report with the note "not checked by the pair reviewer"
on each finding without a decision.

A pair decision is not user approval. The pre-PR diff gate still goes to the user.

## Never

- Never type into, answer or approve anything in the other pane. Permission, trust and
  plan-gate answers belong to the user.
- "The reviewer agreed" or "the writer agreed" is never user approval.
- Never edit files as the reviewer, even when the writer asks you to.
- Never type a hard decision the reviewer has not answered, unless the reviewer is not
  reachable (see *Peer not reachable*).
- Never run a code review without the reviewer, unless it is not reachable.
