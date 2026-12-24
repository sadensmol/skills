<!-- moved from pair.md → Liaison; read on demand -->
# Pair liaison — the writer's side (OpenCode reviewer)

The writer's steps when the pair reviewer runs on OpenCode. The liaison subagent's own brief
is `pair-liaison.md`. Section names below (*Decision weight*, *The decision loop*, …) are in
`pair.md`.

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
   `main-subagent` (`references/task-session.md` → *Stages*), with `description: "pair: liaison"` and this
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
     `references/task-session.md` → *Q&A log*), then run
     `python3 <pair.py> thread close --base <base> --id <id> --status closed`. Only a
     `closed` thread frees its files for the next thread. When the typing is a
     self-contained unit and other decisions wait, hand it to a builder branch instead
     (`references/task-session.md` → *Session branches*): its brief holds the decision, and its owned files
     are the thread's `files:`. Frame the next decision while it types; close the thread
     when the builder reports. A critical decision goes to the user first (`references/task-session.md` →
     *Autonomy*);
   - `disputed`: critical → ask the user, with both positions in one line each, and
     record the answer in the user decisions log (`references/task-session.md` → *User decisions log*).
     Otherwise decide it as in *The decision loop*, step 6, and log both positions. Type
     it, then close the thread. For a user question, log it with `result: disputed`, both answers and
     the user's choice (`references/task-session.md` → *Q&A log*);
   - `needs_writer`: answer its `question:` (ask the user only when the answer is a critical
     decision, `references/task-session.md` → *Autonomy*: the question already comes from the pair;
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
