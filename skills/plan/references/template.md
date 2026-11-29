# Plan template

Copy the block below. Keep the eight `##` headings in order. Omit optional sub-sections
and detail blocks that do not apply. Replace placeholders with task facts.
Use `<details>` with `<summary>` for closed detail blocks inside the Markdown file.
Leave blank lines around their Markdown content. Do not add `open` or write an HTML page.

````markdown
# <ISSUE-ID> — <title>

Status: draft · Stage: PLAN · Mode: single | pair · Updated: <YYYY-MM-DD>

## Problem

<What happens now, what should happen, who it affects, and why it matters.>

**Evidence:** <the strongest observation, with a source link or reference.>
**Proof:** PROVED | NOT REPRODUCED | NOT A PROBLEM

## Scope and acceptance

**Included**
- <behaviour or capability this task changes>

**Excluded**
- <nearby behaviour or capability this task leaves out>

**Acceptance**
1. [ ] <observable outcome, with input and expected result when useful>
2. [ ] <observable outcome>

## Open questions

### Q1 — <topic> (<YYYY-MM-DD>, PLAN)

<One concrete question, why it matters, and the effect on scope or acceptance.>

- recommendation: <answer and short reason>
- assumed: <the answer this plan uses>
- affects: <step ids or section names that change if the answer differs>

<details>
<summary>Question details</summary>

- options: <alternatives and their effects>
- checked: <sources read and any access blocker>
- answer:

</details>

## Proposed solution and decisions

<The proposed changes in plain words. Explain the before/after difference.>

**Current decisions**
- [D1] — Model: <the current choice and why it fits>.
- [U1] — User: <the agreed scope or behaviour and why>.

<Name unresolved assumptions with their question links. Show critical risks and mitigations
here. Add one before/after diagram only when it explains more clearly than words.>

## Implementation

### S1 — <short action and outcome>

<What changes and how. Use plain words.>

<details>
<summary>S1 details</summary>

- where: `repo/path:symbol`
- needs: <step ids, or none>
- check: [V1] — <concrete test or observation>

</details>

### S2 — <short action and outcome>

<Same shape.>

## Testing

### Tests to add or extend

| Id | Test | Add / extend | Type | Scenario → expected result | File / suite | Covers |
|---|---|---|---|---|---|---|
| V1 | <behaviour> | <add / extend> | <unit / integration / e2e / manual> | <input or action → observable result> | `repo/path` → `TestName` | Acceptance 1; [S1] |

### Existing regression tests to run

| Id | Behaviour to preserve | Existing test / suite | Why run it |
|---|---|---|---|
| V2 | <existing behaviour> | `repo/path` → `TestName` | <connection to the change> |

<details>
<summary>Test commands and setup</summary>

- [V1]: `<exact command>` — <environment and required setup>
- [V2]: `<exact command>` — <environment and required setup>
- Required project checks: <suites and environments from the workspace rules>
- During implementation: <targeted runs>; at finish: <full CI suite>

</details>

## Documentation

- `repo/path/doc.md` — <what readers need to learn>

## Appendix

<details>
<summary>Sources and measurements</summary>

### Sources

| Source | Link / path | Evidence it provides |
|---|---|---|
| <issue, comment, attachment, message, docs, code, logs> | <URL or repo/path:line> | <specific fact> |

### Measurements

| What | Tool / source | Environment and time window | Command / query | Result | Meaning |
|---|---|---|---|---|---|
| <measure> | <tool or panel> | <environment, time> | `<repeatable command or query>` | <value and unit, or specific blocker> | <what it proves> |

</details>

<details>
<summary>Alternatives and supporting analysis</summary>

### Options

| Option | Advantages | Drawbacks | Verdict |
|---|---|---|---|
| <chosen approach> | <benefit> | <cost> | chosen — <reason or decision link> |
| <alternative> | <benefit> | <cost> | rejected — <reason> |

<Relevant project conventions, supporting diagrams, lower-impact risks and mitigations,
or related ideas outside this task. Include only what helps explain a real choice.>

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

- asked: <date, source>: “<the user's words, verbatim>”
- decided: <what was decided from them>
- done: <actual plan changes; or not done yet>
- where: <affected items>

#### D1 — <topic> (<YYYY-MM-DD>, PLAN, <by>)

- decided: <the model's choice, first person>
- done: <actual plan changes; or not done yet>
- why: <reason with evidence>
- rejected: <alternative, when one exists>
- where: <affected items>

</details>
````

## Section rules

### Problem

- Aim for less than half a page. Explain the current and expected behaviour, affected
  users, impact and strongest evidence. Do not repeat these facts in scope or solution.
- A bug gets a proof status and its evidence: `PROVED`, `NOT REPRODUCED` or `NOT A PROBLEM`.
  A feature names the missing capability instead; omit the bug-status line.
- `NOT REPRODUCED`: start implementation with a step to obtain the missing evidence.
  `NOT A PROBLEM`: propose a reply or documentation change, not a code change.
- Put supporting source lists and measurements in the appendix. Keep a short evidence
  reference here. Unknown facts become open questions, never assertions.

### Scope and acceptance

- List changed behaviour under Included, not file inventories. Name important boundaries
  under Excluded. Use `none` when there is no meaningful exclusion.
- Number acceptance conditions so tests can reference them. State observable results,
  not implementation tasks. Give every condition a test or explicit verification method.
- Unrequested additions remain excluded until the user explicitly accepts each one.
  When any await approval, add `### Not requested` here. General plan approval does not
  approve them. Do not invent additions to fill the section.

### Open questions

- Write only unresolved facts or critical choices that need user input. Decide routine
  choices yourself and log them as model decisions.
- Keep each question, recommendation, assumption and scope effect visible. Put source
  searches and option detail in its closed block. No open questions: write `none`.
- Finish the plan using an explicit assumed answer. Tag affected items `(assumes [Q1])`.
  Order questions by impact. Use the full question and resolution rules in `SKILL.md`.

### Proposed solution and decisions

- Explain the change without requiring code knowledge. Show critical risks, mitigations
  and assumptions here, not only in the appendix.
- Summarize only current decisions that explain scope or solution. Each summary names
  User, Model or Pair, gives the reason, and links to the full history entry.
- A summary references an existing decision id; it never defines the id again. Keep full
  wording and superseded decisions in history. Mark replacements there and link them.
- Cite project rules before general practices. Put detailed comparisons in the appendix.
  Keep diagrams optional and use plain words for their labels.
- For each new table, column, flag, constraint or endpoint, name the existing mechanism
  that holds the nearest fact (a sibling feature's table or flow), and say in one line why
  reuse fails. Without that line, reuse the existing mechanism.

### Implementation

- Keep steps in execution order. Each step is small enough to review in one sitting.
- Keep the action and outcome visible. Put files, symbols, dependencies and concrete
  checks in its closed block. Every code step references its proving tests by `V<n>`.
- Add rollout only when deployment order, configuration, migration, flags or rollback
  require work. State meaningful release constraints visibly; expand command details.
- For story planning only, add a closed story-split table with `T<n>`, ticket title,
  steps, assignee, estimate, dependencies and tracker fields. Use the workspace tracker
  rules. Do not create tickets before approval.

### Testing

- Keep this section visible. Show what tests will be added or extended, not just commands.
  Each row needs a type, concrete scenario, expected result, exact file/suite and test
  name, and the acceptance condition and step it proves.
- Read existing tests before naming locations. Extend the existing suite or parameterized
  list before adding a new one. A bug fix gets a test that fails before and passes after.
- Cover each code step and acceptance condition. Include relevant error, edge, retry,
  concurrency and compatibility scenarios in the same table; avoid duplicate matrices.
- Check compatibility with old data, clients, callers, configuration and mixed-version
  deployment when the change affects them. Explain a relevant coverage gap visibly.
- List existing regression runs separately. Put exact commands, setup and environments
  in a closed block. Take mandatory checks from the workspace rules, not guesswork.
- Follow the task test scope: targeted local runs while working, full CI suite at finish.
- A documentation- or configuration-only task names appropriate verification, or says
  `No automated tests — <reason>`. Do not create empty tables or unnecessary tests.

### Documentation

- Write a few hints, or `none — <reason>`. Use no ids or table. Find affected docs with a
  quick search; update them once from the final diff after the last code change and
  before merge (`sadensmol-task` → `references/finish.md` → §6a).

### Appendix

- Keep each `<details>` block closed by default. Retain only supporting detail that
  applies. Keep Sources, Q&A and Decisions; omit empty optional analysis blocks.
- Sources list every input actually read: the whole issue, comments, attachments and
  images, linked issues, messages, docs, code, logs and queries. Never list unread inputs.
- Measurements hold real values, units, environment, time window and repeatable commands.
  Use every applicable platform and test source allowed by the workspace rules.
  Record a specific blocker when a relevant measurement cannot run. Never call an
  estimate a measurement. Read-only test runs use task session branches unchanged.
  For a performance or volume change, give the after-change target in the step's check.
- Compare at least two options when a real choice exists. Do not invent alternatives
  for an obvious change. Link the chosen option to its decision entry.
- Keep `### Q&A` and `### Decisions` outside their detail blocks for navigation.
  Put answered questions and every user/model/pair decision inside their respective blocks.
  Use `####` entries. Copy standalone logs on every plan write, changing
  heading depth only. Preserve bodies and titles, except the log rules in `SKILL.md`.
  Keep `none yet` for an empty log. Open questions never belong in Q&A history.
- Keep stable ids for steps, tests, questions and decisions. Ordinary facts need no ids.
  Preserve existing ids on rework. Define each id once; reference it with `[ID]`.
  After each write, run `plan-links.py <plan> fix`, then `check`.
