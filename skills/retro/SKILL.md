---
name: sadensmol-retro
description: "Weekly Scrum retro of the current workspace over the current calendar week; improves the skills it finds wasteful. Use for a retro, retrospective, weekly review, or analysis of agent mistakes, rework, repeated corrections, user frustration, token use or skill efficiency in Claude Code, OpenCode and Antigravity sessions."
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
   the `cwd` of the session's records. OpenCode: the session's `directory`. Antigravity: the
   conversation's `workspace_uris`. A session of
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

Collect the sessions of **every runtime, Claude Code, OpenCode and Antigravity, on every machine of the
workspace** (MUST FOLLOW). A retro of one runtime only is not a retro: never skip a runtime because the
current session runs in another one.

| Where | Claude Code | OpenCode | Antigravity |
|---|---|---|---|
| This machine | the transcripts in `~/.claude/projects/*/*.jsonl` whose records have a `cwd` inside the base directory | `python3 -I scripts/opencode-sessions.py --base <base> --since <window start>` lists the root sessions inside the base with a message in the window; `--dump <id>` reads each, read-only from the database. Never `opencode session export`: it starts the OpenCode service, which resumes old sessions | `sqlite3 "file:$HOME/.gemini/antigravity-cli/conversation_summaries.db?mode=ro&immutable=1" "<query>"` (`-readonly` cannot open it) on the `conversation_summaries` table: root conversations (`parent_conversation_id` empty) whose `workspace_uris` holds a `file://` URI of the base directory or a folder inside it and whose `last_modified_time` (UTC) is in the window; read each from `~/.gemini/antigravity-cli/brain/<id>/.system_generated/logs/transcript_full.jsonl` (one JSON per step: `type` `USER_INPUT` / `PLANNER_RESPONSE` / tool steps, `content`, `tool_calls`, `created_at`) |
| The autopilot box | the same, over `ssh <box_alias>`, inside `box_folder` | the same, over `ssh <box_alias>`, inside `box_folder` | the same, over `ssh <box_alias>`, inside `box_folder` |

- The box row applies when `<base>/.workspace/autopilot/remote.yaml` exists (`box_alias`, `box_folder`). Match
  `box_folder` and its real path (`readlink -f`): the sessions there record either one.
- Never use `opencode session list` to find sessions: it shows one project only and stops at 100.
- On the box, copy `opencode-sessions.py` there and run it with `python3 -I`; it needs no OpenCode server.
- A subagent session (Claude Code `isSidechain`, OpenCode `parent_id`, Antigravity
  `parent_conversation_id`) belongs to its root session.
- Keep the session identifier, machine, project context, timestamps, and complete message order.
- Respect each runtime's access boundary. Use its native reader or an authorized local export; never inspect another harness's configuration or credential tree.
- Zero sessions for a runtime or a machine is a finding to prove, not to assume: show the query that returned none.

If either runtime cannot enumerate or load its sessions, ask the user for access before analysis.
Do not bypass a permission boundary. The user may grant access, provide session identifiers,
or provide exported transcripts. If a runtime stays unavailable, stop until the user
chooses whether to continue without it. Do not analyze the current conversation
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
- Pass the same bounded, sanitized review set from every runtime to exactly eleven reviewers.

**Measure skill cost (MUST FOLLOW).** Read `references/skill-efficiency.md` → *Measure* and
run `scripts/skill-cost.py` over the window. Its tables (skill loads and sizes, per-prompt
hook size, failed tool calls) go into the review set for the Productivity reviewer.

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
11. **Productivity and skill efficiency**: detect skills, hooks, steps, gates, reviewers and
    rules that cost many tokens or tool calls for little output. Start from the skill-cost
    tables and `references/skill-efficiency.md` → *Judge*: large skills loaded often for a
    rare section, large or truncated per-prompt hook output, duplicate sections, long
    descriptions, and failed or repeated tool calls that follow one skill's step. Also: work done twice (a doc updated after each code change instead of once at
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

### 3a. Pair reviewer check (MUST FOLLOW)

Check how the pair reviewers of the window performed: real defects caught, noise, changes
never reviewed, pre-mortems, and forced OpenCode server restarts. Read
`references/pair-review.md` and run its `scripts/pair-scores.py` over the window. Each
confirmed flag joins the incidents of step 3. Its table goes into the report.

### 3b. Task model & harness evaluator check (MUST FOLLOW)

Check how the task model and cross-harness evaluator (`harness/model_eval.py`) performed over
the window: net savings after evaluator cost, fallback and override rates, latency, cheap-pick
retries or rejections, per-domain harness/model effectiveness (`token_multiplier`, `token-bloat`,
`cost-outlier`, `high-retry`, `low-quota-pick`), and mid-task switch outcomes across local and
autopilot-box sessions. Read `references/model-eval-review.md` and run its
`scripts/model-eval-scores.py` (with `--write-stats-proposal` when outcomes exist) over the
window. Each confirmed flag joins the incidents of step 3. Its tables go into the report.

### 4. Workspace retro steps (hook)

When a `<workspace>-retro` skill exists for the workspace of *Scope*, load it and run its
steps here, on that workspace only. Its findings join the incidents of step 3, and its tables go into the report. A
workspace with no `<workspace>-retro` skill adds no step.

### 5. Apply learning

**Only this workspace (MUST FOLLOW).** A retro reads and changes only its own workspace: its sessions
(*Scope*), its registry (`.workspace/` of its base directory), its project repos and its own `<workspace>-*`
skills. It never reads, reviews or edits another workspace's sessions, registry, repos or skills, and it never
compares workspaces.

- A cause in this workspace's workflow or data: fix this workspace's skills or registry.
- A cause in a shared `sadensmol-` skill: fix it only when the source of the base skills lives in this
  workspace's base directory. Else it is a `needs user decision` item: name the base skill and the proposed text,
  and change nothing outside this workspace.

For `clear` findings, update only the smallest relevant target and preserve unrelated user changes.

**Make wasteful skills cheaper (MUST FOLLOW).** For each `clear` skill-efficiency incident in a
skill this retro may change, apply the fix from `references/skill-efficiency.md` → *Fix*
(move a rare section to a reference with a trigger, a pointer instead of a pasted document,
a shorter description, one owner for a duplicate, a fixed step for a failed-call pattern).
Keep every rule reachable: no rule is deleted to save tokens. Record the chars saved per load.
Load `sadensmol-learn` for a lesson in a shared `sadensmol-*` skill that this retro may fix. Use this
workspace's own skill for its lessons. Update hooks or configuration only when the transcript
shows that they caused or could directly prevent the incident.

Do not add speculative rules, broad refactors, duplicate guidance, or secrets.
Do not edit the retro skill from a retro unless the user explicitly approves that change.
Run the narrowest available validation after each change.

An `unclear` finding, a rule conflict, a hook or code change, and an action outside the skills
(a token to rotate, a file to delete) are not edited here: mark them `needs user decision` and
decide them with the user in step 7.

### 6. Report

**Mandatory completion gate:** Applying changes and running validation are
intermediate steps, not the final deliverable. Do not stop after step 5. Before
the final response, verify that it contains the reviewed time window, separate
Claude Code, OpenCode and Antigravity counts per machine, and the complete table below. If no incidents
remain, include a table row stating that no supported incidents were found.

Finish with a concise Markdown table. Use one row per consolidated incident and
these columns. Put the runtime and incident date in the `Problem` cell using
this format: `<problem> (`YYYY-MM-DD`, Claude Code|OpenCode|Antigravity|several)`. Use the
runtime's local timezone for the date.

| Problem | Why it happened | What changed | Improve next time or operator suggestion |
|---|---|---|---|

Below it, add the skill-efficiency table: one row per skill or hook that the retro changed or
proposes to change, from the skill-cost measurement.

| Skill or hook | Loads (window) | Chars per load: before → after | Saved per week (~tokens) | Change or decision |
|---|---|---|---|---|

Then add the pair reviewer table of step 3a (`pair-scores.py` output, with a `Verdict` column
per pair: healthy, or the incident it became), the task model and harness evaluator tables of
step 3b (`model-eval-scores.py` output: per-harness evaluator summary, per-domain harness/model
effectiveness, and switch summary), and every table that a workspace retro skill asks for in
step 4.

Link each changed file or configuration path. Mark unresolved incidents as `needs user decision`.
Include the workspace, the reviewed time window and separate Claude Code, OpenCode and Antigravity
session counts, per machine (this machine, the autopilot box), above the table.
The workflow is incomplete until this table appears in the same final response as the retro result.
Below the table, list the open decisions, numbered in the order of step 7, one line each.

### 7. Walk the open decisions (MUST FOLLOW)

Right after the report, decide each `needs user decision` item with the user, one at a time.
Never hand over the list and stop. Order: secrets and safety first, then rule conflicts, then
the rest by cost.

For each item, open one question page (MUST FOLLOW): `harness/README.md` → *ask-user inside
agterm*, whatever the length of the question. Never ask a decision with the harness question
tool, `agtermctl ask` or chat text. Only outside agterm, or when the page cannot open (say why in
one line), use the harness `ask-user` capability. The page holds:

- The problem in plain words, with the numbers and one real example from the transcripts.
- How it looks: today, and after each answer.
- What changes on each answer: the file and the new text, or the action.
- The options as buttons, the recommended one first: `apply <the concrete fix>`, then any real
  alternative, `fix a different target`, and `skip`, plus a text box. Give a recommendation;
  never a bare menu.

Do every part of the chosen action yourself (`instructions/AGENTS.md` → no hand-off), validate
it, and update that row's *What changed* in the report page: the same page, updated in place,
never a second copy. Then ask the next question. A skipped item is dropped without comment. After the last one, give the updated table.
