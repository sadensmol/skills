# Plan template

Copy the block below. Keep the `##` headings in this order. Omit `## Open disagreements`
and `## Subtasks` when they do not apply, and omit every optional block that does not apply. Replace
placeholders with task facts. Use `<details>` with `<summary>` for closed blocks, with
blank lines around their Markdown content. Do not add `open` or write an HTML page.

The reviewer reads only the visible text. It must hold everything they need to approve
or change the plan: the problem, what "done" means, what can go wrong, what they must
decide and the approach. Everything else is reference for the implementer and goes into a
closed block.

````markdown
# <ISSUE-ID> — <title>

Status: draft · Stage: PLAN · Mode: single | pair · Updated: <YYYY-MM-DD>

## Problem

<What happens now, what should happen, who it affects, and why it matters.>

**Evidence:** <the strongest observation, with a source link or reference.>
**Owner's words:** <each statement of the owner on the task's purpose and limits, quoted, with its source (chat time, ticket, comment)>
**Proof:** PROVED | NOT REPRODUCED | NOT A PROBLEM

## Done when

| Id | Observable outcome | Proven by |
|---|---|---|
| AC1 | <what a user, caller or operator sees, with input and result when useful> | [V1] |
| AC2 | <outcome> | manual — <how> |

## Risks and gaps

- **<short name>** — <what can go wrong or what is missing, and its impact>. <What the
  plan does about it, or "accepted">. <Link: [S2], [Q1] or [U1].>

## Open questions

### Q1 — <topic> (<YYYY-MM-DD>, PLAN)

- question: <one concrete question the user can answer in one line>
- recommendation: <the option you advise> — <the reason, with ids or `path:line`>
- assumed: <the option this plan is written on — normally the recommendation>
- affects: <the plan ids that change when the answer differs from `assumed`>

<details>
<summary>Q1 details</summary>

- options: <alternatives and their effects>
- checked: <sources read and any access blocker>
- answer: <empty — the user's answer goes here>

</details>

<details>
<summary>Answered questions</summary>

~~Q<n> — <topic>~~ answered: see <Q&A entry>, <U entry>

</details>

## Open disagreements

### <topic> (<YYYY-MM-DD>, <pair thread>)

- writer: <position and reason>
- reviewer: <position and reason>
- assumed: <the position this plan uses>

## Solution

<The change in plain words: how the system behaves after it, compared with now.>

<Optional: one diagram of the business flow after the change, with plain-word labels.>

**Key decisions**
- <decision in one line> — <why>. [U1]
- <decision in one line> — <why>. [D1]

### Examples

#### `<table, endpoint, message or file>` — changed | new | removed

Before (<source>):

| <column> | <column> |
|---|---|
| <real value> | <real value> |

After:

| <column> | <column> |
|---|---|
| <real value> | <real value> |

## Subtasks

| Id | Subtask | What it delivers | Steps | Needs |
|---|---|---|---|---|
| T1 | <ticket title> | <one plain sentence: the outcome when this subtask is done> | [S1] | none |
| T2 | <ticket title> | <outcome> | [S2] | [T1] |

<details>
<summary>Tracker fields</summary>

- [T1]: assignee <name>; estimate <points>; <other tracker fields>
- [T2]: assignee <name>; estimate <points>; <other tracker fields>

</details>

## Implementation

### S1 — <outcome of the step, in business words>

<One or two plain sentences: what changes for the system. No code names.>

<details>
<summary>S1 details</summary>

- where: `repo/path:symbol`
- how: <technical notes the implementer needs: names, queries, edge handling>
- needs: <step ids, or none>
- check: [V1]

</details>

### S2 — <outcome of the step>

<Same shape.>

## Testing

### New coverage

| Id | What it proves | Type |
|---|---|---|
| V1 | <scenario → expected result, in plain words> | unit / integration / e2e / manual |

### Regression risk

- <an existing test that this task changes, removes or weakens, and what it protected>
- <new behaviour that no automated test covers, and how it is checked instead>

<details>
<summary>Test details</summary>

- [V1]: add | extend — `repo/path` → `TestName`; setup: <data, environment>
- Existing suites to run: <suite> — <why it can catch a regression here>
- Commands: <exact commands>; during implementation: <targeted runs>; at finish: <full CI suite>

</details>

## Documentation

- `repo/path/doc.md` — <what readers need to learn>

## Appendix

<details>
<summary>Sources, measurements and options</summary>

### Sources

| Source | Link / path | Evidence it provides |
|---|---|---|
| <issue, comment, attachment, message, docs, code, logs> | <URL or repo/path:line> | <specific fact> |

### Measurements

| Id | What | Tool, environment, time | Command / query | Result | Meaning |
|---|---|---|---|---|---|
| M1 | <measure> | <tool, env, window> | `<repeatable command>` | <value and unit, or blocker> | <what it proves> |

### Options

| Option | Advantages | Drawbacks | Verdict |
|---|---|---|---|
| <chosen approach> | <benefit> | <cost> | chosen — <decision link> |
| <alternative> | <benefit> | <cost> | rejected — <reason> |

</details>

### Q&A

<details>
<summary>Q&A history</summary>

none yet

</details>

### Decisions

<details>
<summary>Decision history</summary>

#### U1 — <topic> (<YYYY-MM-DD>)

- asked: <YYYY-MM-DD> (<chat | annotation on <id> | ask-user, answer to Q<n>>): “<the user's words, verbatim>”
- decided: <first person: "I decided to …"; "We decided to …" when the pair settled it>
- done: <actual plan changes; or not done yet>
- where: <the plan ids or file:symbol it affects, and the D/t entries with the detail>

#### D1 — <topic> (<YYYY-MM-DD>, PLAN, <by>)

- decided: <first person: "I decided to …">
- done: <actual plan changes; or not done yet>
- why: <the reason, with ids or `path:line`>
- rejected: <alternative, when one exists>
- where: <affected items>

</details>
````

## Section rules

### Visible text budget (MUST FOLLOW)

| Part | Limit |
|---|---|
| Problem | 10 lines, plus the evidence and proof lines |
| Done when | one row per outcome; one line per cell |
| Risks and gaps | critical items only; one bullet each, at most 3 lines |
| Solution text | 15 lines, plus one optional diagram |
| Key decisions | at most 5 bullets, one line each |
| Examples | one per changed table, message or format; at most 15 lines each |
| Subtasks | one row per subtask; one line per cell |
| A step body | 2 sentences |
| New coverage | one row per new behaviour; one line per cell |
| Regression risk | one bullet per real risk |

Over a limit → cut words, or move the detail into the closed block of that item. In the
visible text, use no file paths, symbols, SQL, row ids, commands or numbers that the
reader does not need to judge the plan. `### Examples` is the exception: it shows the real
column and field names. Link an item at most once per sentence.

### Problem

- Explain the current and expected behaviour, affected users, impact and strongest
  evidence. Do not repeat these facts later.
- A bug gets a proof status and its evidence: `PROVED`, `NOT REPRODUCED` or `NOT A PROBLEM`.
  A feature names the missing capability instead; omit the proof line.
- `NOT REPRODUCED`: start implementation with a step to obtain the missing evidence.
  `NOT A PROBLEM`: propose a reply or documentation change, not a code change.
- Supporting sources and measurements go to the appendix. Unknown facts become open
  questions, never assertions.

### Done when

- This table is the scope. Write no separate list of included or excluded work, and no
  file inventory.
- Each `AC<n>` is one observable result: what a user, caller, operator or the data shows,
  not an implementation task. Ids are stable; never renumber them.
- `Proven by` names the `V<n>` tests, or `manual — <how>`. Every outcome has one.
- An outcome that rests on an open question says `(assumes [Q1])`.

### Risks and gaps

The reviewer must see here what the plan cannot show elsewhere. List only items that are
critical for this task: data loss or corruption, production impact or downtime, money,
security, compatibility with old data, clients or mixed versions, or a missed requirement.

- **Gap:** work or a check the ticket does not name, but without which the task is unsafe
  or incomplete. It needs the user's yes → it is also an open question; link it.
- **Re-evaluate:** a user decision ([U<n>]) or an excluded item that leaves a critical
  risk. Say the risk in one line and recommend what to do.
- **Risk:** a critical risk that stays after the change, with its mitigation or
  `accepted — <why>`.
- Never list work that is simply not part of the task. Low-impact risks go to the
  appendix or nowhere. Nothing critical → the single line `none`.

### Open questions

- Write only unresolved facts or critical choices that need user input. Decide routine
  choices yourself and log them as model decisions.
- Every addition that the ticket and the user did not ask for is a question here:
  `Add <what>?`, with the existing mechanism checked first and why it cannot be reused.
  Its `assumed:` is `not added` until the user says yes; a general plan approval and a
  `D<n>` never approve it.
- Keep each question, recommendation, assumption and effect visible. Put options and
  source searches in its closed block. Order questions by impact. No questions: `none`.
- An answered question leaves the visible list: one struck line in the closed
  `Answered questions` block at the end of the section (`SKILL.md` → *Open questions*).
  Its answer is in the Q&A log, its effect in a `U<n>` decision.
- Use the full question rules in `SKILL.md`.

### Open disagreements

- Pair mode only: a point the writer and reviewer did not settle. Both positions, the
  one this plan assumes, one line each. Omit the section when there is none. A settled
  disagreement leaves the section; its decision is in the log.

### Solution

- Explain the change at the level of business behaviour: what the system does after it,
  and how that differs from now. No code knowledge needed.
- Use one diagram when the flow has more than three steps or more than two actors.
  `flowchart` for business logic, `sequenceDiagram` for calls between services,
  `stateDiagram-v2` for a status lifecycle. Labels in plain words.
- `### Examples` is required when the plan changes a database schema or rows, an API or any
  other format (`SKILL.md` → *Show every schema and API change as an example*). Omit it when
  nothing of that kind changes.
- `Key decisions` lists only the decisions the reviewer may want to change: the approach,
  scope trade-offs, user decisions. One line each, with the reason and the id link.
  Routine model choices stay in the decision log only.
- For each new table, column, flag, constraint or endpoint, name the existing mechanism
  that holds the nearest fact, and say in one line why reuse fails. Without that line,
  reuse the existing mechanism. This line goes in the step's closed block.

### Subtasks

- Add the section only when the work splits into separate tickets or pull requests (a
  story, or a task too big for one review). Omit it otherwise.
- One visible row per subtask: `T<n>`, the ticket title, one plain sentence on what it
  delivers, its steps and the subtasks it needs. Order the rows in delivery order.
- Assignee, estimate and other tracker fields go into the closed block, from the workspace
  tracker rules. Unknown → ask. Create no tickets before approval.

### Implementation

- Steps in execution order, each small enough to review in one sitting.
- The heading says the outcome in business words (`Save each bet once`), not the code
  change (`Add unique index on bet_id`). The body is at most two plain sentences.
- Everything technical goes into the step's closed block: files and symbols (`where`),
  technical notes (`how`), dependencies (`needs`) and the `V<n>` tests (`check`).
- A step that is done keeps its heading with `(done)` and a one-line result; its record
  goes into the closed block.
- Add a `### Rollout` step only when deployment order, configuration, migration, flags or
  rollback need work. Keep release constraints visible in one line each.

### Testing

- `New coverage` lists one `V<n>` row per new or changed behaviour: the scenario and its
  expected result in plain words, and the test type. A bug fix gets a test that fails
  before and passes after. Include error, edge, retry, concurrency and compatibility
  scenarios when the change touches them.
- `Regression risk` is visible and says where a regression can slip through: an existing
  test that the task rewrites, removes or weakens (what it protected, and what replaces
  it), and new behaviour that no automated test covers. Nothing → `none`.
- `Test details` (closed) holds the rest: add or extend, file and test name, setup, the
  existing suites to run and why, the commands. Read existing tests before naming a
  location; extend an existing suite before adding a new one. Take mandatory checks from
  the workspace rules.
- A documentation- or configuration-only task writes `No automated tests — <reason>`
  and how it is checked.

### Documentation

- A few hints, or `none — <reason>`. No ids, no table. Find affected docs with a quick
  search; update them once from the final diff (`sadensmol-task` → `references/finish.md`
  → §6a).

### Appendix

- Every block is closed. Keep only supporting detail that applies; omit empty blocks.
- Sources list every input actually read: the whole issue, comments, attachments and
  images, linked issues, messages, docs, code, logs and queries. Never list unread inputs.
- Measurements hold real values, units, environment, time window and repeatable commands.
  Record a specific blocker when a relevant measurement cannot run. Never call an
  estimate a measurement. For a performance or volume change, give the target in the
  step's check.
- Compare at least two options when a real choice exists. Do not invent alternatives for
  an obvious change. Link the chosen option to its decision entry.
- `### Q&A` and `### Decisions` stay at the very end, each heading visible with its
  entries in one closed block. Copy the standalone logs on every plan write, changing
  heading depth only (`SKILL.md` → *The logs*). Keep `none yet` for an empty log.
- Ids are stable. Define each id once; reference it with `[ID]`. After each write, run
  `plan-links.py <plan> fix`, then `check`.

## Common mistakes (check before every write)

| Mistake | Fix |
|---|---|
| A long problem section | Keep the symptom, impact, expected result and strongest evidence; move supporting detail to the appendix |
| An explanation full of function names, paths and jargon | Plain words; technical detail only in closed blocks and appendix tables |
| A step body that explains the code change | A business-level heading and two sentences; the rest in the step's closed block |
| Included / excluded lists next to the acceptance list | `## Done when` is the scope; a critical omission goes to `## Risks and gaps` |
| An unrequested addition approved by plan approval | It is an `Add …?` open question with `assumed: not added` until the user says yes |
| Every model decision listed in the solution | At most five key decisions; the rest only in the log |
| "The bug is X" with no evidence | Mark the problem `PROVED`, `NOT REPRODUCED` or `NOT A PROBLEM`, with the evidence |
| A new table, column, field or endpoint only described in words | Show it in `### Examples`: real rows or a real payload, before and after |
| A plan step without a file or a check | Every `S<n>` names `where` and `check` |
| Subtasks hidden in a closed block or only in step text | A visible `## Subtasks` table: id, title, what it delivers, steps, needs |
| Story tickets without assignee or estimate | Take both from the workspace tracker skill's rules; unknown → ask |
| A user question turned into a plan step | It is a Q&A history entry until the user asks for the change |
| Planning stopped to ask the user | Finish the plan; the gap is an `## Open questions` entry with `assumed:` |
| A question with no `assumed:` answer, or plan items that hide the assumption | Write the plan on one answer and tag each item `(assumes Q<n>)` |
| A noncritical choice left as a question | Decide it, log a `D<n>` |
| Full logs interrupt the reading path | Keep appendix log headings visible and put their `####` entries in closed detail blocks |
| A log entry in `.task-qa.md`, `.task-decisions.md` or `.pair/decisions.md` missing from the plan | Copy every entry into the appendix on every write; change only heading depth |
| A test table with files, commands and acceptance columns | `New coverage`: id, what it proves, type; locations and commands in the closed test details |
| An existing test rewritten or removed without a word | Name it under `Regression risk` with what it protected |
| A decision entry without `decided:` or `done:` | Add what was decided and what was done according to it (`not done yet: …` when nothing is) |
| Renumbered items after a rework | Ids are stable; drop with strike-through |
| A bare `(U14)` or a hand-written `(#u14-…)` anchor | Write `[U14]`, run `plan-links.py fix`, then `check` |
