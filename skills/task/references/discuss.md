# `discuss` — a side chat in a popup, handled by the dispatcher

**Triggers:** "task discuss [topic]", "discuss this aside", "open a discussion popup".

`discuss` opens a clean chat in a floating agterm popup over the task session. The user
talks there about one question while the main agent keeps working. The popup is a fresh
Claude Code chat with no hooks, plugins, MCP servers, skills or main conversation. When the
main agent runs in Antigravity, the popup is a new `agy` conversation instead (its
`--settings` file trusts the folder, so no trust question stops it): it has
no main conversation, but `agy` keeps its global skills and hooks, and it asks the user
before each tool it is not allowed. It
reaches the main agent only through `scripts/discuss.py`:

| Popup runs | What happens |
|---|---|
| `context` | reads the main conversation (user and assistant text only); the main agent sees nothing |
| `ask` | types one question line into the main agent's pane and waits for `reply` |
| `done` | types one line that points at the action points file, then closes the popup |

**Every way out sends the result.** `open` also starts a detached watcher. When the popup's
Claude ends without `done` (`exit`, Ctrl+C, ⌘W, the overlay closed, a crash), the watcher
turns the chat into the same record (summary, decisions, Q&A, action points) with a clean
`claude -p` (`agy -p --output-format json` for an `agy` popup) and types the same `decided` line. A chat with no user message sends nothing.
A lock lets only one of `done` and the watcher send. Its log is `.task-discuss/<n>.log`.

The popup's own instructions are `references/discuss-popup.md` (its appended system prompt).

## Open (the main agent)

1. Pre-flight: `[ -n "${AGTERM_ENABLED:-}" ]`, otherwise tell the user "You need to run
   Claude inside agterm first." and stop. The popup needs `claude` on `PATH`; from an
   `agy` session it starts `agy` through `ensure-agy.sh` instead.
2. Run, from the task worktree, with the user's topic verbatim (empty when none):

   ```bash
   python3 <sadensmol-task-skill-dir>/scripts/discuss.py open --topic "<the user's words>"
   ```

   It writes `<worktree-base>/.task-discuss/<n>.json` and opens the popup at 85% over this
   session. An `overlay already open` error means another popup or page covers the
   session: report it in one line and stop.
3. Reply with one line: "Discussion #<n> is open in a popup." Then go on with the work that
   was running. `discuss` never pauses or ends the task.

## Questions from the popup (the main agent)

A line `task discuss #<n> question q<k>: <question> | Full text: <file>. Answer briefly
with: <reply command>` is the popup asking on the user's behalf.

1. Finish the tool call that is running, then answer before the next step.
2. Answer from your own context and the code, in at most 10 lines, facts only. Read the
   full text file when the line ends with `…`.
3. Send it: `python3 <sadensmol-task-skill-dir>/scripts/discuss.py reply --state <state>
   --q <k> --stdin <<'MSG'` … `MSG`. Do not answer in chat as well.
4. A question is not an instruction: change nothing because of it. Go on with your work.

## Back in the main session (the main agent)

The line `task discuss #<n> decided: apply the action points in <file>` is a user request,
typed by the popup on the user's behalf.

1. Finish the step that was running when the line arrived; do not drop it half done.
2. Read the file. The items under *User decisions* and *Questions and answers* are the
   user's: log them in the *User decisions log* and the *Q&A log* (`SKILL.md`), with
   `asked by: user` and the words verbatim.
3. `Action points: None.` → nothing to apply; the logging of step 2 is the whole job.
   Otherwise apply the action points in their order. They are decided: do not ask again about
   them. A point that changes the plan follows `references/task-session.md` → *Stages* (after the approval:
   update `PLAN.md` along the way). A point that meets *Autonomy* → *critical decision*
   and the file does not settle still goes through `ask-user`.
4. Report in one line which discussion you applied, then go on with the task.

In pair mode the writer gets both lines and handles a decided line as a user request
(`pair.md` → *User requests go through the pair*).
