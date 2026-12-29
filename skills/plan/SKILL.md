---
name: sadensmol-plan
description: "Plan documents: write, revise or review a task's PLAN.md (task plan, planner subagent, plan-gate rework) or any plan .md, split a story into tracker tickets with assignees and estimates, rework plannotator annotations. Use when the user says 'make a plan', 'plan this', 'rework the plan', comments on a plan item or answers a plan question."
---

# Plan documents

Every plan is one Markdown file with a fixed structure. The user reads it in plannotator,
comments on any item, and the planner reworks it. This skill owns the **content and
structure** of that file. The task flow (`sadensmol-task` → `references/plan.md`) owns
**when** the plan is written, gated and approved.

## Workflow scope

The structure serves the workflow that called this skill and never selects one. Task-flow
plans use the task planner and the user gates. In
Autopilot (`autopilot-builder`, `plan` mission) the run protocol owns questions, logs and
review: never load the task flow, run `pair.py` or open its gates.

## Where the plan lives

| Situation | File |
|---|---|
| Inside a task | `<worktree-base>/PLAN.md` — at the base, never inside a repo, never committed |
| Inside an Autopilot run | `<run-base>/PLAN.md` — outside the repos; the run engine owns its lifecycle |
| Outside a task | `.scratch/plans/<YYYY-MM-DD>-<slug>.md` at the session base (`sadensmol-router` → scratch dir), or the path the user names |

The plan is always `.md`. Never write the plan as HTML, and never show it as an HTML page
or a page companion.

## Structure (MUST FOLLOW)

Copy `references/template.md` and fill it. Keep these `##` headings, in this order:

1. `## Problem` — current behaviour, expected behaviour, affected users, impact, and
   the strongest evidence. For a feature, explain the missing capability.
2. `## Done when` — the scope, as one table of observable outcomes `AC<n>`, each with the
   tests or manual check that prove it. No included or excluded lists.
3. `## Risks and gaps` — only what is critical: a risk that stays, a gap the ticket
   missed, or a user decision that leaves a critical risk and needs a second look.
4. `## Open questions` — everything the user must decide: unresolved questions and
   unrequested additions, each with a recommendation and the assumed answer.
5. `## Open disagreements` — pair mode only, omitted when there is none.
6. `## Solution` — the business behaviour after the change, an optional flow diagram, at
   most five key decisions, and an example of every schema or API change.
7. `## Subtasks` — only when the work splits into separate tickets: one row per subtask
   with a short description of what it delivers, its steps and dependencies.
8. `## Implementation` — ordered steps: a business-level heading and two sentences each;
   every technical detail in the step's closed block.
9. `## Testing` — the new coverage (`V<n>`) and the regression risk; test locations and
   commands in a closed block.
10. `## Documentation` — brief hints about documents the change likely affects.
11. `## Appendix` — closed sources, measurements and options, then `### Q&A` and
    `### Decisions`, each collapsed.

**The reviewer reads only the visible text.** It holds what they need to approve or change
the plan: the problem, what "done" means, what can go wrong, what they must decide, and the
approach. Everything else is reference for the implementer, in a closed block. Keep within
the visible text budget of the template.

Keep each fact in one place. Write no table of contents, no `In short` summaries, no list of
work that is out of scope, and no visible lines for answered questions. Key decisions link
to their log entry and never repeat it. Readers also support legacy log sections.

Read `references/template.md` before you write or rework a plan. It has every
sub-section and the rules for each one.

## Item ids — the user comments on items (MUST FOLLOW)

Use stable ids for acceptance outcomes (`AC1`), steps (`S1`), tests (`V1`), questions
(`Q1`), story tickets (`T1`), user decisions (`U1`) and model decisions (`D1`). Ordinary facts and bullets need no id.
Use `F`, `I`, `C`, `M`, `O` or `K` ids only when another item needs to reference that
fact, source, change, measurement, option or risk. `pair.py` numbers `Q<n>` and `D<n>`; the planner numbers `U<n>` and
its own `D<n>` (the next free number in the whole file). A pair decision keeps its
pair-log heading (`t<n> <status>: …`, `main: …`).

- Never renumber. A new item takes the next free id. A dropped item stays as one line:
  `~~S4 — <title>~~ dropped: <reason> (see Decisions)`.
- A reference to an item uses its id, so a comment stays valid after a rework.

## Item links — every reference is a link (MUST FOLLOW)

The user clicks a reference to jump to the item. Write it as the id in brackets:
`[S3] needs [O2]`, `([U14])`, `[S1]–[S9]`. Never write the anchor by hand.
`<plan skill dir>/scripts/plan-links.py` makes it a link to the item's plannotator heading
id: `[S3](#s3-schema-check-that-forces-the-rule)`.

- An id is defined by a heading that starts with it, the first cell of a table row, or a
  struck line `~~S4 — …~~`. A heading item links to its heading. A table item (`AC`, `F`,
  `I`, `C`, `M`, `O`, `K`, `T`, `V` rows) links to its section heading: only headings carry an
  id. Never bracket the id in its own definition.
- A bare id stays text and is never linked. `S3` can be AWS S3. Bracket only plan items:
  not code, paths, URLs, mermaid, `(e)`-style letters or pair threads (`t6`).
- An item inside `<details>` links to the nearest visible heading above the block.
  Expand that block to read the item. Hidden headings are not navigation targets.
- After every write of the plan: `plan-links.py <plan> fix`, then `plan-links.py <plan>
  check`. `fix` links each `[ID]` and re-targets each `[ID](#…)` after a heading rename.
  `check` is read-only and exits 1 when a reference needs `fix`, has no definition or two,
  or when a `(#anchor)` is dead. A failed `check` blocks the gate.
- `fix` and `check` skip headings, fenced code, code spans, URLs, other links, escaped
  brackets and the user's words (`- asked:`, `- question:`, `- answer:` and their indented
  continuation lines).
- A new log entry gets its links when it is written: pipe its text through `plan-links.py
  <plan> resolve` (stdin → stdout, read-only). Old entries keep their bare ids.
- Plannotator 0.28.3 itself shows no preview and drops a link with a title; a click
  scrolls to the item. In an agterm overlay opened through `plannotator-cookie-proxy`, a
  hover or keyboard focus shows the item (a table item: its row only), and agterm Back
  returns to the scroll position. Elsewhere (a browser, or when the proxy does not start)
  promise no preview and no Back. A link in another file (an export, a review page) does
  not reach the plan's headings.

## Write simply (MUST FOLLOW)

The reader must understand what happens and why without reading code. Explain
everything in plain words. Technical detail is a reference for the implementer, not part
of the explanation.

- Start each section with its content, not a summary of the content below it.
- Short sentences, active voice, common words. One idea per bullet.
- Name things by what they do, not by their code names: "the bet is saved twice", not
  "`SaveBet` runs in `betTx` and `retryTx`". A technical term the reader needs → explain
  it in a few words where it first appears.
- Keep paths, symbols, commands and queries out of explanation sentences. They go only in
  reference places: the closed blocks (a step's `where:` / `how:` / `check:` lines, the
  test details), the appendix tables, and the visible schema and API examples (*Show every
  schema and API change as an example*).
- Leave out detail the reader does not need to follow the plan or decide on it. The
  implementer finds the rest in the code.
- Use a diagram only when it makes the problem or change easier to understand.
  Diagram labels are plain words (`Save the record`), never function or table names.
- A table beats a paragraph when items share attributes. A diagram beats a paragraph for a
  flow, a call sequence or a lifecycle: `flowchart` for business logic, `sequenceDiagram`
  for calls between services, `stateDiagram-v2` for a status lifecycle.
- Add a code excerpt only when words and a diagram cannot show the point. It is at most
  15 lines, with `repo/path:line` above it, and shows only the lines the point needs.
- Every fact traces to a source: a `repo/path:line`, a ticket field, a log line, a query
  result, a message. No source → find it. Still no source → a question in
  `## Open questions`, not a fact.
- Before the plan goes to plannotator, a hand-over or a commit, validate every mermaid
  block (`sadensmol-task` → `references/mermaid.md`). No `%%{init}%%` theme line.

## Show every schema and API change as an example (MUST FOLLOW)

The user's rule (2026-12-10): "every time when you suggest some schema in db, or api schema
or related changes you should clearly specify examples in planning document - how this look
like (before and after if needed)". A description alone never replaces the example.

- **What needs one:** a change to a table, a column, a constraint or stored rows; an endpoint,
  a request, a response, a message, an event or a field; a config file, a cache value or any
  other format that a person or another system reads.
- **Where:** visible, in `## Solution` → `### Examples`, one `####` per changed table, message
  or format. A question or an option that suggests a schema shows its own short example.
- **How it looks:** a table → its real column names as the heading and sample rows below; an
  API → the JSON or proto of one call; a config → the lines of the file.
- **Before and after:** something that exists changes → the same record before and after. New →
  only after, marked `new`. Removed → only before, marked `removed`.
- **Real values and exact names:** take the values from the data, the code or a log, and name
  the source. Write `invented` over an example that has no source.
- At most 15 lines each. Show the usual case. Add a case only when it looks different (empty,
  a wildcard, refused). The full SQL or spec stays in the step's closed block.

## The logs — auto-updated during planning (MUST FOLLOW)

The appendix's `### Q&A` and `### Decisions` are logs. They grow while the plan is discussed, and they
are never edited by hand, except as below. In a task, `pair.py` writes the Q&A and the
model and pair decisions to standalone log files, in every stage (`sadensmol-task` →
`references/task-session.md` → *Q&A log*, *Model decisions log*). The logs are the source of truth. On every write of
the plan, the planner copies their entries into these two sections
(`sadensmol-task` → `references/plan.md`, step 5). Only the heading depth changes:
standalone `###` entries and pair `##` entries become `####`. Keep titles and bodies verbatim;
omit the pair log's `- messages:` metadata as before.

| Log | What goes in | Who writes it |
|---|---|---|
| `### Q&A` | every answered question: user → agent, agent → user (with the user's answer), and in pair mode the writer, reviewer and merged answers | `pair.py qa` writes `.task-qa.md`; the planner copies it here and adds nothing of its own — its open questions go to `## Open questions` |
| `### Decisions` | every decision, in the order made. `U<n>`: the user started it (an answer, a gate annotation, an approved suggestion, a settled dispute). `D<n>`: a normal or architectural choice no ticket or user settled (the planner's, the main session's). `t<n>` / `main:`: a pair decision | the planner for `U<n>` (on the rework that applies it) and its own `D<n>`; the planner copies the rest from `.task-decisions.md` (`pair.py model-decided`) or `.pair/decisions.md` (the pair log) |

Every entry says what was decided and what was done according to it. The `U<n>` and `D<n>`
formats are in `references/template.md` → `### Decisions`.

`done:` names only work actually done, with its ids: on PLAN the plan items written or
changed ("Updated S5 to require the O2 proof; no implementation recorded"), on IMPL the
file:symbol, ticket or command. A planned step is not done work. Nothing done yet →
`not done yet: <what waits>`. A past outcome without a source → `not recorded`.

- Keep every entry's title and body verbatim. Never rewrite, merge, reorder or drop one. A decision that
  replaces an earlier one is a new entry that names it ("replaces U12").
- The one exception is `done:`. On the rework that carries a decision out (any entry,
  pair entries too), the planner updates its `done:` line to name the change. For a
  copied entry it updates the line in the log file first, then copies the entry again.
- The second exception is a link target. The planner's `plan-links.py fix` may change the
  `(#…)` after an existing `[ID]` in an entry, when the item's heading moved or was
  renamed. Words and ids stay byte-identical; it adds and removes no link.
- An entry from before this format (a `U<n>` with only the user's words, a `D<n>` with
  `what:`, a pair entry in prose) gets its missing `decided:` / `done:` / `where:` lines
  on the next rework; `what:` and pair prose count as `decided:`. Its other lines stay
  byte-identical.
- Outside a task (no `pair.py` base), the main session appends the entries itself in the
  same formats: `#### Q<n> — <topic> (<YYYY-MM-DD>)` with the `asked by` / `question` /
  `answer` lines, and the template `U<n>` / `D<n>` entries (`D<n>` without the stage).
- An empty log holds the single line `none yet`.

## Open questions — finish the plan, ask later (MUST FOLLOW)

**Planning never stops for a question.** The planner finishes the whole plan in one
autonomous run, also when facts are missing or a choice is not its to make. Each such gap
becomes one entry in `## Open questions`, and the plan is written on the answer that
entry assumes. The user reviews the questions together with the plan and answers them
after the plan is ready, one at a time; the plan is then reworked on the answers.

Which gaps become a question:

1. Look for the missing fact in every source first (the ticket, its comments and
   attachments, the code, the docs, the logs). Found → it is a fact, not a question.
2. A choice that is not critical (`sadensmol-task` → `references/task-session.md` → *Autonomy*) → decide it yourself and
   log a `D<n>`. It is not a question.
3. Everything else is a question: a fact still unknown that changes what is built or how
   it is accepted, or a critical choice (scope beyond the ticket, a production, data,
   money, security or compliance trade-off, a reversal of a user decision).

**The owner's words bound the scope (MUST FOLLOW).** Before you write the plan, collect the
owner's own statements about the task's purpose and limits (the chat, the ticket, its
comments) and quote them in `## Problem`. Check each plan item and question against them. A
question they answer is a fact. An item they do not ask for (a child task, a new table, a new
mechanism, a case outside the stated purpose) stays out of the plan. Raise it as one question
only when the work cannot be done without it.

The entry format is `references/template.md` → `## Open questions` (`question`,
`recommendation`, `assumed`, `affects`, then closed `options`, `checked`, `answer`).

- `Q<n>` takes the next free number in the whole file (`pair.py` counts these headings
  too). Never write a bare `answer: open` or a question without `recommendation:` and
  `assumed:`.
- Every plan item that rests on an assumption names it: `(assumes Q<n>)` in its line.
- Order the questions by impact: the one that changes the most plan items first.
- An answered question leaves the visible list. It becomes one line,
  `~~Q<n> — <topic>~~ answered: see Q<m>, U<k>`, inside one closed
  `<details><summary>Answered questions</summary>` block at the end of the section, so
  old links stay valid. Remove its `(assumes Q<n>)` tags from the plan. The answer is logged in the Q&A log (`resolves: Q<n>`) and applied as a `U<n>` decision
  (*Rework on comments*). An answer equal to `assumed:` changes no plan item; the `U<n>`
  says so (`done: none — the plan already assumed it`).
- No open questions → the section holds the line `none`, and the answered block when it has entries.
- Name every question in the reply to the main session.
- The planner's recommendation is not the pair's view and not the user's answer.

**Who asks.** The planner cannot ask the user. The main session handles the questions
after the plan is written (`sadensmol-task` → `references/plan.md`, step 6; outside a task,
the same way): first it settles every question it can (a source found, or a noncritical
choice), then it opens the plan with the rest for the user's review, then it asks each
question still open **one at a time**, waits for the answer, and gives all the answers to
the planner for one rework.

## Rework on comments (MUST FOLLOW)

The user comments in plannotator (gate or plain `annotate`) or in chat. Each comment is
handled on its own, by its id:

1. **A question** → answer it from the code, the sources or the plan. Log it in the Q&A log (*The logs*).
   It changes no plan item unless the user then asks for the change.
   **An answer to a `Q<n>` of `## Open questions`** (a comment on it, or its
   `answer:` line filled in) is a change: handle it as step 2, and close the question
   (*Open questions*).
2. **A change** → a user decision. The planner appends a `U<n>` entry to the appendix's `### Decisions`
   (the user's words, what it decided from them and what it changed), then changes
   **every** part of the plan that carries the old choice, including current decisions, not
   only the commented line.
3. **Unclear** → when its readings lead to different deliverables, ask one short
   question. Otherwise take the reading that fits the ticket and the plan, log it as a
   `D<n>` with that reading, and name it in the rework summary.

After the rework: update the `Updated:` line, re-validate mermaid,
and re-open plannotator through the task flow (`sadensmol-task` → `references/plan.md`,
step 6: a change summary in chat, one line per comment, then the gate). Outside a task, open
it with the same helper, from the session base, in the background, after the version check
(`sadensmol-review` → `references/plannotator.md`):
`plannotator-session.sh annotate <plan.md> --gate`.

## Who writes the plan

For the task flow and standalone plans, the plan is written and reworked by the `planner-subagent` (`sadensmol-router` →
`references/planning.md`). Its brief names this skill, the plan path, the sources, the
user's decisions verbatim and the comments to apply. The main session never edits the
plan. `pair.py` writes only the standalone logs, never the plan.
