---
name: sadensmol-retro
description: "Run a weekly Scrum retrospective of the current workspace over the current calendar week. Use when the user asks for a retro, retrospective, weekly review, or analysis of agent mistakes, rework, repeated corrections, or user frustration in Claude Code and OpenCode sessions."
---

# Retro

## Scope

### One workspace per run (MUST FOLLOW)

A retro covers one workspace: the workspace of the session that runs it. Run `/retro` once in
each workspace. The workspace hook (step 4) needs that workspace's own tools and settings,
and a session outside the workspace does not load them.

1. Resolve `<workspace>` the same way `sadensmol-task` does (Step 1 and Step 2: the agterm
   workspace, then the routes file). It cannot be resolved: ask the user which workspace.
   Never guess.
2. Find its base directory: `python3 -I <sadensmol-workspace dir>/scripts/workspace.py base`
   (add `--name <workspace>` when the agterm workspace is unknown).
3. The cwd of this session is outside that base directory: say so in one line, name the
   workspace, and stop. Do not collect sessions.
4. Review only the sessions whose working directory is inside the base directory. Claude Code:
   the `cwd` of the session's records. OpenCode: the session's `directory`. A session of
   another workspace is out of scope, also in the same week.

### Time window

Review only sessions from the current local calendar week through the present moment:

```text
[start of the current calendar week, now]
```

Use Monday 00:00 as the start of the calendar week and the runtime's local timezone.
State the exact start and end timestamps before analysis. Do not include older sessions.

## Workflow

### 1. Collect sessions

Inspect both Claude Code and OpenCode session histories of the workspace (*Scope*).
Use each runtime's session-history capability or its documented local session store.
Enumerate sessions by timestamp, then load every session from each runtime in the time window.
Keep the session identifier, project context, timestamps, and complete message order.

If either runtime cannot enumerate or load its sessions, ask the user for access before analysis.
Do not bypass a permission boundary. The user may grant access, provide session identifiers,
or provide exported transcripts. If only one runtime remains available, stop until the user
chooses whether to continue without the other runtime. Do not analyze the current conversation
as a substitute for missing history.

Before delegation, create a sanitized review set:

- Preserve user requests, agent responses, tool calls, errors, retries, and rework messages.
  User requests include the messages the user sent while a turn ran. Claude Code keeps them
  as queued-command attachments, not as user text. A set without them hides requests and
  makes requested work look unrequested.
- Remove tokens, passwords, cookies, private keys, authorization headers, and unrelated personal data.
  Key-name patterns are not enough: also mask bare opaque tokens (24+ characters mixing upper case,
  lower case and digits, outside paths), quoted shell assignments such as `T='…'`, and UUIDs
  that follow a key word, also across a line break (`prod api key:\n<uuid>`).
- Keep timestamps and turn boundaries so reviewers can cite evidence.
- Pass the same bounded, sanitized review set from both runtimes to exactly eleven reviewers.

### 2. Fan out eleven reviewers

Fan out exactly one reviewer for each role below. Ask each reviewer to return evidence, not edits.
Each reviewer must identify the session and turn that supports every finding.

1. **Requirements**: detect missed, invented, or misunderstood requirements.
2. **Rework**: detect explicit corrections, repeated attempts, and avoidable retries.
3. **Tool use**: detect wrong tools, invalid commands, stale reads, or skipped verification.
4. **Scope**: detect unrequested work, unsafe changes, and missed boundaries.
5. **Technical quality**: detect bugs, regressions, weak error handling, or bad implementation choices.
6. **Testing**: detect missing, incorrect, or misleading validation.
7. **Communication**: detect unclear questions, unsupported claims, or poor progress updates.
8. **User experience**: detect evidence of frustration, urgency, confusion, or repeated explanation.
9. **Safety and privacy**: detect secret exposure, destructive actions, or unsafe data handling.
10. **Prevention**: independently propose the smallest evidence-backed skill, hook, config, or process fix.
11. **Productivity**: detect skill steps, gates, reviewers and rules that cost much effort for
    little output: work done twice (a doc updated after each code change instead of once at
    the end), a gate or reviewer whose result nobody used, a check that duplicates another
    one or an automation, waits and polling with no result, context loaded and never used.
    For each, propose the change that gives the same or more output with less effort:
    remove, merge, move later, run once, or automate. Cite the turns that show the cost.

Treat a user request to redo, rework, correct, revert, or try again as a high-value signal.
Treat strong frustration or urgency as a signal only when the transcript shows it explicitly.
Do not infer emotion from short messages alone.

### 3. Consolidate findings

Merge duplicate findings into incidents. Keep only incidents supported by transcript evidence.
For each incident, record:

- The exact problem and a short evidence quote.
- The likely cause, separating facts from hypotheses.
- The smallest prevention change.
- The target owner: skill, hook, configuration, workspace guidance, or operator process.
- Confidence: `clear`, `probable`, or `unclear`.
- For a productivity incident: the effort spent (turns, tool calls, reruns, waits) and what the
  change saves.

Do not treat reviewer agreement as proof. A finding still needs direct evidence.

### 4. Workspace retro steps (hook)

When a `<workspace>-retro` skill exists for the workspace of *Scope*, load it and run its
steps here. Its findings join the incidents of step 3, and its tables go into the report. A
workspace with no `<workspace>-retro` skill adds no step.

### 5. Apply learning

**Who fixes what (MUST FOLLOW).** The cause decides the target, not the workspace of the run:

- A cause in a workspace's own workflow or data: fix that workspace's skills or registry.
- A cause in a base workflow or a `sadensmol-` skill: fix the base skill, also from the retro of
  a project workspace. Every workspace retro may check and fix the base layer.
- The sessions that edit the base skills belong to the workspace whose base directory holds
  the base skills' source. That workspace's retro reviews them.

For `clear` findings, update only the smallest relevant target and preserve unrelated user changes.
Load `sadensmol-learn` when a lesson belongs to a shared `sadensmol-*` skill. Use the owning
workspace skill for workspace-specific lessons. Update hooks or configuration only when the transcript
shows that they caused or could directly prevent the incident.

Do not add speculative rules, broad refactors, duplicate guidance, or secrets.
Do not edit the retro skill from a retro unless the user explicitly approves that change.
Run the narrowest available validation after each change.

For `unclear` findings, ask the user before editing. Include the evidence, the unresolved choice,
and these options: `learn this`, `fix a different target`, or `skip this incident`.
Wait for the user's decision, then apply only the selected action.

### 6. Report

**Mandatory completion gate:** Applying changes and running validation are
intermediate steps, not the final deliverable. Do not stop after step 5. Before
the final response, verify that it contains the reviewed time window, separate
Claude Code and OpenCode counts, and the complete table below. If no incidents
remain, include a table row stating that no supported incidents were found.

Finish with a concise Markdown table. Use one row per consolidated incident and
these columns. Put the runtime and incident date in the `Problem` cell using
this format: `<problem> (`YYYY-MM-DD`, Claude Code|OpenCode|Both)`. Use the
runtime's local timezone for the date.

| Problem | Why it happened | What changed | Improve next time or operator suggestion |
|---|---|---|---|

Below it, add every table that a workspace retro skill asks for in step 4.

Link each changed file or configuration path. Mark unresolved incidents as `needs user decision`.
Include the workspace, the reviewed time window and separate Claude Code and OpenCode session
counts above the table.
The workflow is incomplete until this table appears in the same final response as the retro result.
