---
name: sadensmol-task
description: "Task/worktree management entry point: dispatches `/task SUBCOMMAND` to the workspace's `WORKSPACE-task` skill by agterm workspace or cwd, and runs the workspace-agnostic subcommands itself. Use when the user says: \"task new BRANCH\", \"new task\", \"task plan\", \"task list\", \"task status\", \"task switch\", \"task switch --pair\", \"task switch --single\", \"task pair\", \"task fresh\", \"task changes\", \"show changes\", \"task discuss\", \"discuss this aside\", \"task zed\", \"task code\", \"task console\", \"task review\", \"task reviewd\", \"review decisions\", \"task reviewq\", \"review questions\", \"task reviews\", \"review the plan steps\", \"task finish\", \"task cleanup\", \"task pull\", \"task new BRANCH on multica\", \"run this task on Multica\", \"task delegate multica\", \"delegate to a Multica agent\", \"task multica\", \"create worktree\", \"task help\", or a bare \"/task\" or \"/task …\"."
---

# Task (dispatcher)

`/task` is the single visible task entry across the personal plugins. Each workspace's
`<workspace>-task` skill is hidden from the `/` menu (`user-invocable: false`) and is
reached through this dispatcher, or loaded directly through `load-skill`.

**This skill holds the default task flow and knows no workspace (MUST FOLLOW).**
The default flow lives here: `## Subcommands`, `references/defaults/` and the
`scripts/` it names. It serves any workspace with no `<workspace>-task` skill, with the names
of that workspace's registry (`.workspace/settings.json` and `.workspace/projects/<project>.json`). No workspace, repo, path, tracker or
issue prefix appears here. It resolves everything at runtime, handles its own subcommands from the cwd
alone, and passes anything that needs repository knowledge down to the workspace skill.
Logic that special-cases another workspace belongs in that workspace's plugin.

## Workflow identity (MUST FOLLOW)

`/task` and its workspace scripts run the task flow. They never run Autopilot missions.
Keep this identity in every subagent brief. Use `planner-subagent` for task plans and
never select an `autopilot-*` agent. Autopilot's service, QA manifests, engine waves and
result-file protocol are not task prerequisites. Permission flags and autonomous work
do not change the workflow. A role mismatch is a harness installation fault, not a reason
to ask the user for a fallback agent or to skip a task gate.

## Step 1 — detect the workspace (the agterm workspace decides first)

```bash
echo "--- agterm workspace ---"
if [ -n "${AGTERM_WORKSPACE_ID:-}" ] && command -v agtermctl >/dev/null 2>&1; then
  agtermctl tree --json 2>/dev/null | python3 -c "import sys,json,os;d=json.load(sys.stdin);w=os.environ.get('AGTERM_WORKSPACE_ID');print(next((x.get('name') for x in d.get('result',{}).get('tree',{}).get('workspaces',[]) if x.get('id')==w),'(unknown)'))" 2>/dev/null || echo "(unknown)"
else
  echo "(not in agterm)"
fi
echo "--- cwd ---"; pwd
```

The workspace name, when present, is authoritative: a session lives under a workspace
named after it, which stays right even when the cwd wandered (for example into
a `work_<workspace>` skill-source checkout).

## Step 2 — resolve to a workspace skill

You need the plugin namespace `<workspace>`, which gives `<workspace>-task`. In order:

1. **agterm workspace name** → `<name>-task` directly, when that skill is installed. When it
   is not installed (or it is this dispatcher itself), the workspace uses the **default flow**:
   run the delegated subcommands here, from `## Subcommands`, and load no other task skill.
   The default flow needs the registry: no `.workspace/settings.json` above the cwd → stop,
   name the file.
2. **cwd, via the local, unpublished routes file** (when the workspace is `(unknown)` or
   `(not in agterm)`):

   ```bash
   pwd | sed 's|/work_|/|g'                          # normalize a work_<workspace> skill-source checkout
   cat ~/.agents/sadensmol-router-routes.json 2>/dev/null || cat ~/.claude/sadensmol-router-routes.json 2>/dev/null
   ```

   A JSON array of `{ "cwd": "<substring>", "skill": "<plugin>:<skill>" }`. Take the entry
   whose `cwd` appears in the normalized path; the part before `:` is `<workspace>`. When
   several entries match, a route to a workspace skill (a namespace other than `sadensmol`)
   always beats a route to a `sadensmol-*` skill, so drop those. Of the entries left, the
   longest `cwd` (the most specific match) wins.
3. **No match → stop.** A personal session, an unknown workspace, a namespace with no
   `-task` skill, or a route that resolves to `sadensmol` itself (this dispatcher — you
   would loop) all mean: `/task` needs a known workspace. Say so and ask which workspace;
   never guess. The one exception is a folder with a registry `.workspace/settings.json`
   above the cwd and no workspace route: it uses the default flow, as in rule 1.

## Step 3 — handle here, or delegate

**Handled here.** Read the reference when the subcommand runs, and follow it:

| Subcommand | Read now |
|---|---|
| bare `/task` (no args), `help` | `references/help.md` |
| `zed`, `code`, `console` | `references/editor-console.md` |
| `review` (and "open plannotator" / "open annotate") | `sadensmol-review` → `references/diff.md` |
| `changes` ("show changes") | `references/changes.md` |
| `discuss [topic]`, and the lines `task discuss #<n> question …` and `task discuss #<n> decided: …` | `references/discuss.md` |
| `reviewd` ("review decisions") | `sadensmol-review` → `references/decisions.md` |
| `reviewq` ("review questions") | `sadensmol-review` → `references/questions.md` |
| `reviews` ("review the plan steps") | `sadensmol-review` → `references/plan-steps.md` |
| `status`, `status --all`, `list`, `switch` (incl. `--pair` / `--single`) | `references/status.md` |
| `pair` | `references/pair-mode.md` → *`pair`* |
| `fresh` | `references/fresh.md` |
| `new <branch> on multica` (the standard flow run on Multica), `delegate multica [agent]`, `multica [status\|log\|comment\|steer\|takeover\|handback\|cancel\|close]` | `references/delegate.md` |

**`switch` picks an existing worktree, not a session.** It selects the worktree's live
session, or opens one first with the workspace's `new-task.sh <branch> --open`. It never does
git work or setup, so never delegate it to `new`. Follow `references/status.md` → *`switch`*.

**Delegated:** `new`, `plan`, `finish`, `cleanup`, `pull`. Ensure the resolved `<workspace>-task`
skill is loaded (do not reload it when its full instructions are already in context) and
apply the user's **full argument string verbatim** as its args:

- `/task new ABC-1 ABC-2` → `<workspace>-task` with args `new ABC-1 ABC-2`
- `/task finish` → args `finish`. A bare `/task` is never delegated: it is `help`.

Never re-interpret, expand or run a delegated subcommand yourself. The one exception is
the default flow (a workspace with no `<workspace>-task` skill, rule 1 or 3 of Step 2): there
this skill runs them itself, from `## Subcommands` and `references/defaults/`, with the
same full argument string.

**A delegated task.** Before you forward `finish` or `cleanup`, check
`<worktree-base>/.task-delegation.json`. When it exists, read `references/delegate.md` →
*How the other subcommands treat a delegated task* first.

A base on `new` is forwarded verbatim, never interpreted; an issue-tracker URL as the
branch becomes the tracker's real branch name. Before you forward `new` or `plan`, read
`references/delegation.md`.

**Shared phase references for workspace skills.** A workspace's `new` / `plan` / `finish` /
`cleanup` reads the matching shared file in this skill's directory and adds its own
hooks: `references/new.md`, `references/plan.md`, `references/finish.md`,
`references/cleanup.md`. A workspace skill whose scripts need agterm starts every
subcommand with this pre-flight: `[ -n "${AGTERM_ENABLED:-}" ]`, otherwise tell the user
"You need to run Claude inside agterm first." and stop.

## Subcommands

The delegated subcommands of the default flow (Step 2, rules 1 and 3). For a workspace with no
`<workspace>-task` skill, this table takes the place of the workspace skill: run each row here, with the user's full argument
string. First read `references/defaults/project.md` (projects, layout, tracker, project
rules, definition of done). Every subcommand starts with the agterm pre-flight of Step 3.

| Subcommand | Read now, in order |
|---|---|
| `new <branch>` / `<branch>` | `references/new.md`, then `references/defaults/new.md` |
| `plan` | `references/plan.md`, then `references/defaults/plan.md` |
| `finish` | `references/finish.md`, then `references/defaults/finish.md` |
| `cleanup` / `delete` | `references/cleanup.md`, then `references/defaults/cleanup.md` |
| `pull` | nothing — run `bash <sadensmol-task-skill-dir>/scripts/pull-main.sh` and report its output |

`pull` fast-forwards every project checkout in the workspace folder to `origin/main`. From
a task worktree it exits with an error — report it and stop. A repo off `main`, or one that
cannot fast-forward, is listed as `FAILED` (exit 2); never force it.

A bare `<branch>` (or a `<KEY>-<n>` issue key / Linear issue URL) means `new`.

## Worktree helpers

`<sadensmol-task-skill-dir>` is this skill's base directory ("Base directory for this
skill" when it loads). `$root`, `$branch`, `$base`, `$WT` and the `real_changes` filter are
in `references/worktree-helpers.md`.

## Pair mode

`task new <branch> --pair` opens the task session as a split: a writer agent (the only
one that edits) and a read-only reviewer of the other agent kind. It is pair programming
(MUST FOLLOW): the writer decides clear cases alone, a hard decision is made by both
agents BEFORE the writer types it, and the reviewer is in every code review — the full
rule is `references/pair-mode.md` → *Pair programming*.

The protocol is `pair.md` (each agent gets its path in its start brief). Mode question,
mode switches and `pair.py` mechanics: `references/pair-mode.md` and `references/new.md`.
Before creating a new task, ask for Single or Pair unless the user explicitly chose one
(`references/new.md` → *Mode*). This setup gate precedes the task's *Autonomy* rules.

## Session branches — isolate reasoning, automate waiting (MUST FOLLOW)

The operator watches the branch list to see reasoning work and companion sessions to
see commands. Use an agent branch when a unit needs independent reasoning. A build,
test command or wait loop needs a shell process, not a new model context. Use
`references/checks.md` for receipts, host-wide resource locks and completion delivery.

**Wait without blocking (MUST FOLLOW).** Wait for CI, a deploy or a test run through the
harness's background run and its completion notice. Never `sleep N; tail <log>` in the
foreground: it blocks the session, and a long sleep is killed (exit 137). Every
`agtermctl` call passes `--socket "$AGTERM_SOCKET"` as two words after the subcommand;
never `${AGTERM_SOCKET:+--socket …}`, which zsh passes as one word. (Retro 2026-12-19:
119 foreground sleeps, 12 killed; the socket form failed in 7 sessions.)

**A branch is a fresh subagent with a written brief** — `spawn-subagent` as a
`background-subagent`; its tool output stays out of the main context. It NEVER inherits
the conversation: every turn of a forked lane re-reads the whole main context, which
made lanes cost more tokens than the main session. Write what it needs (a user decision,
an agreed approach) into the brief or `PLAN.md`.

**Stages — the models follow the task stage (MUST FOLLOW).** A task has two stages.
**PLAN** runs from `task plan` (before the clarity gate) until the user explicitly
approves `PLAN.md` (`references/plan.md`, step 6). **IMPL** runs after the approval. PLAN →
IMPL is one-way: the approval ends PLAN for the task. The one exception is the user's
`reviews` (`sadensmol-review` → `references/plan-steps.md`): it reopens PLAN, and the next approval returns to IMPL. Both main sessions (the
writer and the pair reviewer, or the single session) run on the stage model:

| Stage | Claude Code | Antigravity (`agy`) | OpenCode, OpenAI (default) | OpenCode, Google (`google-opencode`) |
|---|---|---|---|---|
| PLAN | `claude-opus-5-5`, effort `high` | `gemini-4-carbon-high` | `openai/gpt-6.3-astra`, variant `medium` (agent `planning`; reviewer `review`) | writer `google-ai-plan/gemini-4-carbon`, variant `high` (agent `planning`); reviewer `google-ai-plan/gemini-4-neon`, variant `high` |
| IMPL | `claude-opus-5-5`, effort `medium` | `gemini-4-neon-high` | `openai/gpt-6.1-sol`, variant `high` (agent `main`; reviewer `review`) | `google-ai-plan/gemini-4-neon`, variant `high` (agent `main`; reviewer `review`) |

A task session, a pair writer and a pair reviewer each run in Claude Code, Antigravity
(`agy`) or OpenCode. An `agy` session gets its model from `--model` at start, and resumes
its conversation from the id its hook wrote (`references/pair-mode.md` → *The agy start
line*). It gets peer messages the way Claude Code does: through `pair.py wait` as a
background command, and the pair hooks.

An OpenCode session gets its agent and model when it is created, not from start flags:
`pair.py` takes them from the stage profile (`profile(stage, role, provider)`), and
switches a recorded session to the new stage's agent and model before it resumes. The
provider (`openai` or `google`) is chosen once, when the pair or the session is created
(`--provider` of `pair.py init`, `launch` and `opencode-args`), and stored in the record
(`opencode_provider`): every later launch, stage change, reviewer and thread of the task
uses it. **Google runs on Antigravity (the user's decision):** `--provider google` starts
the role in `agy` instead of OpenCode, so a Claude Code writer gets an Antigravity
reviewer. OpenCode on Google stays reachable only by name: `--provider google-opencode`.
`--provider claude` makes the reviewer Claude Code, also beside a Claude Code writer. **A
Claude Code reviewer runs `claude-opus-5-5`, effort `high`, in every stage (the user's
decision)**; the Claude Code column above is for the writer and the single session.
Before an OpenCode Google session is created, `pair.py` checks that `opencode auth list`
has a `google-ai-plan` sign-in; without one it stops with the `opencode auth login
google-ai-plan` hint and never falls back to OpenAI. It also checks that the OpenCode server
lists the `provider-follow` plugin at the worktree; without it, it stops with one line that
names `harness/opencode/install.sh`.
The Google models come from `harness/opencode/provider-models.json`. OpenAI task sessions run
the stage models of `pair.py`, and their subagents keep the user's config. A subagent of any
OpenCode session runs on its parent's provider: the `provider-follow` server plugin picks its
model from that table. Known limits: a single-agent Google session without a pair has no task
overlay, so OpenCode titles it with the user's own `small_model`; a re-open that keeps the
reviewer session refuses another `--provider`.

After the approval (MUST FOLLOW):

1. No planner, no plan diff, no plan gate, no stage change — until the user runs `reviews`.
2. **The user asks for a plan change → update `PLAN.md` along the way, with no discussion.**
   The user's rule (2026-11-25): "if we request plan changes (later) we update plan along
   the way without any discussion (in implementation mode)". In the same turn, the main
   session edits every item of `PLAN.md` that carries the old choice (`sadensmol-plan`
   format, `plan-links.py fix`, then `check`), logs the user's words (*User decisions
   log*), and implements the change. The edit needs no question, no decision loop and no
   gate. Only a user request changes `PLAN.md`: a finding or a pair objection does not.
3. All feedback is implementation work: a chat message, a code review, `reviewd` or
   `reviewq` annotation, a pair objection, a new request, a schema change. It goes through the
   decision loop, a builder or fixer, and the review checkpoint with the code delta.
4. A critical decision (*Autonomy*): ask the user through `ask-user`, then implement. A
   plan change that the user asked for is already decided. Any other design choice:
   decide it, log it, implement it. Never a plan gate.
5. The truth is the code, the decision logs and `PLAN.md` as direction. A later user
   decision wins over `PLAN.md`. Ask the user about a contradiction that the words do not
   settle.

In both stages, what only this task added has no old data: `sadensmol-programming` →
*Backward-Compatible Data*, `sadensmol-programming-db` → `references/migrations.md`.

A stage change restarts the sessions: read `references/stages.md` before you run
`pair.py stage`. `pair.py fresh` restarts them in new conversations, with a clean
context: after the plan approval, and at the start of `finish`, where it restarts the
writer only (`references/fresh.md`).
The plan discussion never restarts: it stays in one session until the approval.
The record is `.pair/config.json` (`stage`) in pair mode and `<worktree-base>/.task-stage`
in a single session. A session older than the record counts as PLAN: its hook says so,
and you run `fresh … --then impl` only when the user has explicitly approved `PLAN.md` —
never infer it from the file. Subagents follow the stage too: in PLAN the planner and the
liaisons run on `planner-subagent`; in IMPL builders, fixers, code-review agents and
liaisons run on `main-subagent`; runners run on `cheap-subagent` in both stages.

Every branch runs on its tier's model, and a runner never edits a file. Before you spawn
a branch or merge one back, read `references/session-branches.md` (tiers, the brief, file
ownership, naming, merge-back).

**Delegate substantial independent reasoning, not every task part:**

- A new repo, layer or file alone does not require a new worker. Keep small, bounded
  edits within an accepted decision in the main session. Delegate when the work needs
  a substantial independent investigation, implementation or context boundary.
- Batch related failures and fixes into one existing worker's scope. Continue that
  worker for retries and related follow-ups; do not launch a new agent per finding.
  Run exact commands as logged background shells, keeping full logs out of main context.
- Independent research, implementation and review work. The compact code-review policy
  owns review dispatch; it does not require a full reviewer fan-out.
- Waiting and routine external status reads need no branch. Use passive shell watches,
  one result per batch. A harness without shell completion notifications may use one
  cheap runner for the independent batch, never one agent per PR or per poll.

**Run them in parallel.** Every branch that edits owns its files, and branches that run
at the same time never share one (`references/session-branches.md`).

**One completion path per command (MUST FOLLOW).** The command or its cheap runner
owns the wait and reports the real exit code plus its receipt/log. Do not add a parent
watcher for the same process. A lane's final message is its report, never "waiting".
Silence is not success: after an interrupted session, inspect the saved process/result
once and restore a completion path. Do not poll progress through repeated model turns.

**Retain context, stop obsolete work.** Save each worker's id and scope. A completed
worker needs no extra stop; continue it for related follow-ups. Stop a still-running
worker only when its work is obsolete, cancelled or stuck, and close its finished test
sessions. Without `stop-subagent`, report the running worker for the user to stop;
never claim you stopped it. `cleanup` is the backstop.

**Stays in the main session:** the plan-approval and pre-commit review gates; every
question to the user (a branch that needs a decision reports back); `git commit` /
`push` / `gh pr merge`; quick reads, greps and single-file edits; the one-line status read
that decides whether to spawn or close a branch (`gh pr view <pr> --json
state,mergedAt`, `gh run list -L 1`) — once it needs diagnosis, that reasoning moves into
a branch. Pending stays in a passive wait.

## User decisions log (MUST FOLLOW)

In both modes, every decision the user accepts — an answer to a question, a plan-gate
annotation, an approved suggestion, a disputed finding settled — is logged as the user's
words, verbatim, with the date:

- **PLAN:** the planner appends it to `<worktree-base>/PLAN.md` → Appendix → `### Decisions` as a
  `U<n>` entry: the user's words under `asked:`, what was decided from them under
  `decided:`, and what was done according to it under `done:` (`sadensmol-plan` → *The
  logs*). Without a `PLAN.md` yet, keep the entries and write them in when the planner
  creates it.
- **IMPL:** run `python3
  <sadensmol-task-skill-dir>/scripts/pair.py user-decided --base <worktree-base> --stdin`
  with the user's words. It appends them to `<worktree-base>/.task-user-decisions.md`. A
  plan change also updates the `PLAN.md` items (*Stages*).

Every entry is passed to the planner (PLAN) and to every builder or fixer brief verbatim,
never paraphrased. Read both logs; a later explicit decision supersedes an earlier one.
Before any plan or diff goes to the user, check it against them. A proposal that reverses
an entry needs the user's explicit yes first.

## Model decisions log (MUST FOLLOW)

The user reads few diffs while a task runs, so every decision the model makes without
the user is logged, for review later with `reviewd` (`sadensmol-review` → `references/decisions.md`). A model
decision is one of these: the approach, a new file, type, package, endpoint, table,
migration or dependency, where code lives, reuse or replacement of existing code, a
choice between two options, a deviation from `PLAN.md`, or how a vague request was read.
Mechanical edits, and small changes to one existing file inside an agreed decision, are
not logged. A decision the user made is not a model decision: it goes to the *User
decisions log*. The model decisions log is a standalone file in every stage, and needs no
`PLAN.md`. On PLAN the planner copies it into `PLAN.md` → Appendix → `### Decisions`, next to the
`U<n>` entries (`references/plan.md`, step 5).

- **The planner** lists its own choices in the appendix's `### Decisions` as `#### D<n>` entries
  (`references/plan.md`, step 5).
- **Single mode:** the main session logs each one when it is made — its own, and every
  `DECISION:` line of a branch report. Only the main session logs, and only through
  `pair.py`, which numbers the entry `D<n>` and appends it to
  `<worktree-base>/.task-decisions.md`, in every stage.

  ```bash
  python3 <sadensmol-task-skill-dir>/scripts/pair.py model-decided --base <worktree-base> \
    --topic "<topic>" --by main|builder|fixer --stdin <<'MSG'
  - decided: <the choice, first person: "I decided to …">
  - done: <what was done according to it: file:symbol, ticket or plan id; else "not done yet: <what waits>">
  - why: <the reason from the code, the ticket or a convention>
  - rejected: <the alternative not taken>
  - where: <file:symbol, or PLAN.md>
  MSG
  ```

  It writes `### D<n> — <topic> (<YYYY-MM-DD>, <PLAN|IMPL>, <by>)` and the body.

- **Pair mode:** the pair log `<worktree-base>/.pair/decisions.md` is the log
  (`pair.md` → *The decision loop*, step 6). The writer logs a decision of this list that
  it made alone (a clear one, `pair.md` → *Decision weight*) there too, with `pair.py
  decided`. `pair.py` writes it nowhere else; on PLAN the planner copies it into
  `PLAN.md`. Do not write it a second time. Its body has `decided:`, `done:` (the state
  when it is logged) and `where:`.

## Q&A log (MUST FOLLOW)

Every question of the task and its answer is logged, in both modes, for `reviewq`
(`sadensmol-review` → `references/questions.md`): a user question to either agent, and a question an agent asks
the user (an `ask-user` item or a question in reply text) with the user's answer. A
command that only runs something (`pair.md` → *Running a command is not a decision*) is
not a question.

```bash
python3 <sadensmol-task-skill-dir>/scripts/pair.py qa --base <worktree-base> --topic "<topic>" --stdin <<'MSG'
- asked by: user → writer | user → reviewer | user | writer → user | reviewer → user | agent → user
- question: <verbatim>
- answer: <single mode, or the user's answer to an agent question: verbatim>
- writer: <pair: the writer's first answer>
- reviewer: <pair: the reviewer's answer>
- merged: <pair: the joint answer>
- result: <pair: agreed | changed after review | disputed | answered alone>
MSG
```

- **Single mode:** `asked by`, `question`, `answer`. Log it BEFORE the reply, so the
  turn ends with the answer itself, never with "I logged this answer".
- **Pair mode:** the agent that closes the loop with the user logs it, once (`pair.md` →
  *User requests go through the pair*, step 5): its own first answer, the peer's view and
  the merged answer, under `writer:` / `reviewer:` / `merged:`. A plain fact gets
  `answer:` and `result: answered alone`. A question the pair asks the user gets the joint
  recommendation under `merged:` and the user's words under `answer:`.
- **Routing (by `pair.py`):** into `<worktree-base>/.task-qa.md`, in every stage, with or
  without `PLAN.md`. The command numbers the entry `Q<n>` and adds the date and stage.

The logs are standalone files and the source of truth: `.task-qa.md`, `.task-decisions.md`
(single mode) and `.pair/decisions.md` (pair mode). `pair.py qa`, `model-decided` and
`decided` never write `PLAN.md`. Each time the planner writes or revises `PLAN.md`, it
copies their entries into the appendix's `### Q&A` and `### Decisions`, using `####` entry
headings (`references/plan.md`, step 5), so
the plan gate shows them. After the approval nobody copies them, and the logs keep
growing. `reviewd` and `reviewq` read the logs, so they work with or without `PLAN.md`.
An older `pair.py` held PLAN-stage entries in `.scratch/plan-log-pending.json`;
`pair.py plan-log-flush` moves them into the logs.

**Item links in PLAN-stage entries.** While `PLAN.md` exists on PLAN, an entry that cites
plan items writes them as `[S3]` in the agent's own fields (`decided`, `done`, `why`,
`rejected`, `where`, `writer`, `reviewer`, `merged`; `sadensmol-plan` → *Item links*): the
planner copies the entry into `PLAN.md`, where the links work. Pipe such an entry through
the read-only filter before `pair.py`: `python3 <sadensmol-plan-skill-dir>/scripts/plan-links.py
<worktree-base>/PLAN.md resolve <<'MSG' | python3 <pair.py> qa … --stdin`. The user's words
(`asked`, `question`, `answer`) go in unbracketed and pass unchanged. Old entries keep
their bytes. Without `PLAN.md`, and on IMPL, entries keep plain ids.

## Quote the question in every answer (MUST FOLLOW)

The standing instructions hold the rule for every session (`instructions/AGENTS.md` →
*Communication*): every reply that answers a user question or reports on a user request starts
with a quote of it. In a task it also covers a pair joint answer and a report from a branch
(`<task-notification>`), because such an answer often arrives after the user moved on.

- **The answer text is in this chat reply.** A message to the pair peer (`FYI:`,
  `DECISION:`) or a Q&A log entry never replaces it. A reply of only `Logged.` or "I sent
  this answer to the reviewer" is no answer: the user cannot see the peer or the log.
- **Plain words in chat.** Never use a plan item id (`S3`, `M4`, `U18`, `Q8`) alone. Say
  what the item is in plain words; the id may follow in parentheses. Never use a term that
  the plan, the pair or you coined: use the user's or the code's word, or define it inline.
  Every question opens with one plain line of context.
- **A flow question gets steps.** "What is the flow", "how does it work", "when does X
  happen" → numbered steps only, one actor and action per step, at most 10 lines, no
  `file:line` refs unless asked. A when/what/why question: the first sentence holds the
  time, the item or the reason.

## Never move the user's focus unless asked (MUST FOLLOW)

**Explicit `switch` is the exception:** select the task session as requested, and open it
first when it is missing (`references/status.md` → *`switch`*). Never run setup.

Every agterm session a task flow opens (task, single-mode, pair respawn, console, infra,
test run, plannotator) is created with `agtermctl session new … --no-select`, so it
opens in the background. Never pass `--follow`, and never run `session select` /
`session go` / `workspace select` on it. When the session already exists, reuse it and
leave it unselected. This binds every workspace's `<workspace>-task` script too.

## Every extra session is a companion (MUST FOLLOW)

Only the task session itself is a top-level session: the workspace's `new-task.sh` and
`pair.py respawn` open it. Every other session a task flow opens (test run, infra, review,
console, any later helper) is a companion of the task session. Open it only through
`<sadensmol-task-skill-dir>/scripts/child-session.sh`. This binds plans, runner briefs and
scratch scripts too. The one exception is a page companion (next section): it has no
shell, and agterm creates it from the page.

- Never call `agtermctl session new` for it directly.
- Never pass `--after` for it, and never write `└─` or `├─` into a session name.
- Name it by what it runs only (`infra api`, `test core`, `review`). The sidebar shows it
  under the task session, so never repeat the task id, the branch or any part of the
  parent's name in it.
- There is no fallback. If the helper fails, stop and report the error.

## The user sees two things only: the plan gate and the diff gate (MUST FOLLOW)

The user's rule (2026-11-19): "you show me only plans (until accepted), then diff (until
accepted). i don't need all other shit to be shown in 'task' flow until i explicitly ask
about it".

- The task flow opens exactly two things for the user: the `PLAN.md` gate, until the user
  approves it, and the diff gate (`references/finish.md` → §4b), until the user approves the
  exact diff. Every later change (a review finding, CI, PR feedback) reopens only the diff
  gate, with the delta, and then updates the PR. A pin-only re-pin needs no gate
  (`references/finish.md` → *Authorization and the approval gate*).
- Open nothing else unless the user asks for it: no code-review report, no review document,
  no per-file `annotate` page, no page companion, no explainer. Findings, results and
  reports go in the chat reply. One exception: a question that only the user can answer
  opens its question page (the harness file → *ask-user*).
- The rest of this section applies only when the user asks to see something.

## Show the user anything in a page companion — only on request (MUST FOLLOW)

Review documents the user asks for open in Plannotator `annotate`
(`sadensmol-review` → `references/plannotator.md` → *Review documents*).

Other material the user asks to see to look at or listen to goes in a local HTML page under
the scratch dir, opened as a page companion of the task session. Never ask the user to
open a scratch file, an `.md` file or any other path. Chat answers stay in chat.

```bash
agtermctl session overlay open --html "$F" --companion --target "$AGTERM_SESSION_ID" --socket "$AGTERM_SOCKET"
```

- Style the page in the plannotator theme (`sadensmol-review` → `references/plannotator.md` → *Theme*).
- No `--follow` (*Never move the user's focus*). `--cwd DIR` only when the page loads files,
  and only the directory of those files; `--js` only when the page needs it.
- Save the printed id. Check the node in `tree --json`: `content` is `page`, `parent` is
  this session, `htmlOverlays[0].state` is `loaded`.
- After you rewrite the page: `agtermctl session overlay reload --target <saved id>`.
- A failed open inside agterm is an error: report it. Outside agterm (`AGTERM_ENABLED`
  unset), run `open "$F"` on the HTML page and say so in chat.
- `pair.py` `stage`, `fresh` and `respawn` exit 5 while a companion is open. Before a
  restart, close only this task's passive pages by saved id. For live reviews, follow
  `sadensmol-review` → `references/plannotator.md`. Never restart while a current gate waits for the user.

## Running infra (MUST FOLLOW)

Before the main session starts a local stack, read `references/infra.md` and follow it.
**The main session owns every stack**: no subagent (runner, fixer, builder) ever starts or
stops a stack or touches the lock.

## Reviews and plannotator — `sadensmol-review` (MUST FOLLOW)

Every review of this flow lives in `sadensmol-review`: the plan gate, the diff review and
the pre-PR diff gate, `reviewd`, `reviewq`, `reviews`, review documents, and every
`plannotator …` launch (helper, version check, one instance per worktree, result
delivery, theme). Load `sadensmol-review` before any of them, and before you edit a `.md`
that an open `annotate` shows.

## Mermaid

Before you open plannotator on, hand over, or commit any `.md` containing a mermaid
block, read `references/mermaid.md` and validate every block.

## Test scope — targeted while working, full suite in CI at `finish` (MUST FOLLOW)

This overrides any workspace skill wording that asks for the whole suite earlier.

- **Local tests run in parallel, like CI:** the project's own package and subtest
  parallelism (its CI values, at least 4 workers; never one). Several test commands may
  run at the same time across repos, worktrees and sessions. Every local test goes
  through `run-check.py` (`references/checks.md`) for its receipt and log, including
  unit tests, implementation checks and retries.
- While the functionality is in progress (coding, iterating, fixing a finding, reworking
  after `review`), run **only** the tests that cover the code you change — the test file,
  package, suite or `-run`/`--name` filter, plus direct callers. A full-repo run here is
  waste; do not ask the operator to stage shared infra for it.
- The full suite runs only after the user says `task finish`, in each PR's CI (every
  changed repo: unit, integration, frontend, e2e — whatever the workspace skill lists). Locally
  `finish` runs build, lint and the changed packages' suites (`references/finish.md` §4).
- `review` needs only the targeted tests for the changed behaviour to be green.
- "Never commit red" is enforced at `finish`. In-progress code may leave untouched parts
  unverified; it may not have its own tests failing.
- No targeted run possible → run the narrowest scope that covers it and say which.
- Every run, targeted or full, uses a logged command and one completion path
  (`references/checks.md`). Start a reasoning branch only for diagnosis or a fix.

## Test sessions — close what is done (MUST FOLLOW)

The user's rule (2026-11-23): "testws should always be closed once done (doesn't matter as
failed or not)." A finished test session is closed, pass or fail. The result lives in the
run's log file, never in an open terminal.

- **The session closes itself.** Start a test run with `--command` and WITHOUT `--wait`:
  agterm then closes the session when the command exits, pass, fail or crash, even when the
  lane that started it stalls or dies. `tee` the output to a log file under the scratch dir
  and read the result from that file.
- Capture each test session id. Before a lane reports, it checks that none of its sessions
  is left in `agtermctl tree` and closes any that is: `agtermctl session close --target
  <id>`. Pass `--socket "$AGTERM_SOCKET"` when set.
- **Stopping or replacing a lane closes its sessions.** The main session lists the lane's
  test sessions in `agtermctl tree` and closes each whose run has ended. Closing an agent
  branch does not close its agterm session.
- A failed run is diagnosed from its log. Name the log path in the report, never an open
  session.
- Never hide a close error. Verify that the id left `agtermctl tree`.
- Close only test sessions that this task opened.
- Infra teardown and lock release happen on pass or fail.

## A story is split into tasks, never implemented (MUST FOLLOW)

When the branch's issue is a story (the tracker marks it as one, its title says so, or it
has child issues), the task delivers only the split: the child tasks in the tracker, each
with its title, description, estimate and assignee from the workspace tracker skill. The
user's rule (2026-12-15): "story should be never implemented, but just tasks should be
created".

- The plan of a story holds the problem, the decisions and the child tasks. It has no code
  steps, no PRs and no release order.
- After the plan approval, create or update the child tasks, then do the story's own
  tracker step at `finish`. Write no code, open no PR, run no test.
- Each child task is implemented later in its own task, on its own branch.

## Autonomy — the user is needed at three points only (MUST FOLLOW)

The user's rule (2026-11-11): "I ONLY NEEDED - REVIEW PLAN - REVIEW DIFF BEFORE PR -
APPROVE ONLY CRITICAL DECISIONS." Nothing else stops the task.

1. **The plan gate** (`references/plan.md`, step 6).
2. **The pre-PR diff gate** (`references/finish.md` → §4b). Get there on your own:
   implement, test, code-review, fix, then open it. A diff with a persisted or contract
   change first gets a short design check, before the local code review (§4).
3. **A critical decision.** A decision is critical when it:
   - destroys data or cannot be undone: drop data, force-push over another person's
     work, delete a branch or an env, rewrite shared history;
   - touches production: a deploy, a prod config or data change, a run against prod;
   - changes the scope beyond the ticket and the user's words, or adds an unrequested
     addition (an `Add …?` plan question);
   - reverses an explicit user decision (*User decisions log*);
   - breaks a released contract, or drops a backward-compatibility path, even inside a
     change the user asked for;
   - skips or bends a guard (*Guards*);
   - settles a security, money or compliance trade-off that the ticket, the code and the
     conventions do not settle;
   - depends on a missing fact that changes the deliverable or its acceptance, after you
     searched every source;
   - adds or changes a DB schema or data migration (*DB and data migrations*).

Every other decision is yours: the approach, a new file, type, package, endpoint or
dependency, how to read a vague request, a pair dispute, a review finding.
Decide from the code, the ticket and the conventions, log it
(*Model decisions log*), and go on. The user checks it later with `reviewd`.

- Ask a critical decision through `ask-user`: the recommended option first, with its
  reason. Ask all critical decisions that are due at the same time in one call. Open
  each question with its case in one plain sentence, and spell out every code, status or
  term it uses.
- **On PLAN, a critical decision never stops the planning.** It goes into `PLAN.md` →
  `## Open questions` with the answer the plan assumes. The user answers these
  after the plan is written and before the plan gate opens, one question per `ask-user`
  call (`references/plan.md`, step 6).
- **Every question shows its source and its check.** Under the question, one line
  `from:` (the ticket line or the user's words it comes from) and one line `checked:`
  (the code, the merged sibling tickets and `.task-qa.md` / `.task-user-decisions.md`
  you read). No source in the ticket or the user's words, or the code or a log already
  answers it → drop the question; decide it yourself or log it as a follow-up. This
  binds the planner's questions too: never pass one on unchecked.
- Before you ask, finish all work that does not need the answer.
- Never end a turn on a question outside these three points. A status line is not a stop.
- A pair agreement is never user approval. A plan approval never approves a diff.

## Run the task to completion — never stop in the middle (MUST FOLLOW)

A task runs start to finish in one push. Do not halt to report progress, describe the
next step, or ask permission to continue. **Not reasons to stop:** a step finished and
the next is big; you want to share findings; a command failed, a test went red, a linter
complained, CI is running (diagnose and fix — that is the task); a dependency PR is
unmerged, a review or deploy is pending (do the independent work, then drive the
blocker); two reasonable implementations where the ticket or code implies one (pick the
one matching existing code, say so in one line at the end); the task is bigger than
expected.

**Stop only at the three points of *Autonomy*.** Then report the finished result, not a
mid-way status.

### Approval resumes work automatically (MUST FOLLOW)

An explicit plan approval is an instruction to implement, not a status to acknowledge.
Consume the gate result and start the approved work in the same continuation. Never end
with only "approved", "I see it", or "ready to implement". Do not require a second command.
Complete implementation, targeted checks, and pre-PR preparation; then open the diff gate.
The plan approval does not authorize a commit, push, PR, merge, or production action.

Keep a live completion path for every user gate (`sadensmol-review` → `references/plannotator.md`). A log file
without a notifier or an active runner does not monitor approval. Before going idle after
a side request, consume any completed gate result and resume the active task.
A question about progress needs a short answer, then continued work. It does not cancel
the task. Only an explicit pause, cancellation, or incompatible replacement stops it.

Resolve routine choices from the ticket, code, conventions, and approved scope. A heading
called "Open questions" does not itself make a choice critical. Ask only questions
that still meet *Autonomy*, and continue independent approved work while they remain open.

## Guards — skip only with `ask-user` permission (MUST FOLLOW)

A guard is any gate or MUST rule the task skills state (the workspace skill names its own:
merge conditions, required checks, e2e gates, review approval, ...).

**A guard that does not apply is not a skip — decide it alone (MUST FOLLOW).** When the
change cannot touch what the guard protects, drop the guard without asking and say so in
one line of the report: no code change (docs and tracker work only) → no test run, e2e
gate or deploy watch. The user's rule (2026-11-12): "you should decide such things
automatically without my attention!!!". Ask only when the guard applies and you want to
bend it.

- Skipping or bending a guard needs the user's explicit permission through `ask-user`:
  one question per guard, naming the guard, the evidence and the risk. Never ask it in
  chat text.
- Only the answer to that `ask-user` question counts. A chat reply is never permission:
  not "go", "continue", "what are we waiting?", nor a yes to a plan that only contained
  the skip.
- Exception: a message the user typed that names the guard and orders the skip is the
  permission ("skip e2e", "merge with red", "merge it as is", `cleanup --force`). Do not
  ask again. Quote the order in the report; in pair mode log it with `pair.py
  user-decided`. (The user's choice, retro 2026-12-19: "bro i asked you no more e2e
  runs. just merge it as is".)
- No permission = the guard holds: stop and report it as `needs you`.
- One permission covers one guard on one PR or check, never the next.
- Dismissing a review is its own guard: ask before it. Permission to merge over a finding
  does not cover the dismissal of the review that holds it. (The user's choice, retro
  2026-12-19: three bot reviews were dismissed on PR 1858 without a question.)

## Pre-PR diff gate — the user sees the diff once, before any commit (MUST FOLLOW)

Do not stop after a batch of code changes. Finish the work first: every step of
`PLAN.md` or of the user request, its targeted tests green, then the pre-PR preparation
of `references/finish.md` (local green gate, local code review and its fixes, task-scope
check, docs). Then open the gate with `review` (`references/finish.md` → §4b). The gate
always shows the diff with `review`, docs included; it never opens one `annotate` page per
changed `.md` file. No commit, push or
PR before the user approves that exact diff. A re-opened code `review` with a non-empty
delta shows the whole diff, every file in the file browser, plus a plannotator Guided
Review of the changes since the last one and a chat notice that explain what changed and why
(`sadensmol-review` → `references/diff.md` → *Changes since the last review*). An empty delta opens the whole
current uncommitted worktree diff, without a guide. The first review opens the whole diff
too. Plan and code reviews keep separate baselines. Before a code `review` opens, discard
the `go.mod`/`go.sum` changes of every repo that has no other real change
(`sadensmol-review` → `references/diff.md` → *Drop go mod churn before a code review*). The user can still
ask for `review` or `changes` at any time.

**The local code review runs in the pre-PR preparation, or on the user's request (MUST
FOLLOW).** Run `sadensmol-code-review` in Local mode in `references/finish.md` §4, before
the pre-PR diff gate. The user's rule of 2026-11-11 (*Autonomy*) is the request, and the
mode is Local: do not ask the mode. Never run it at another time: not after each batch,
not when tests go green, not on pair agreement. There, **fix every P0 and every P1**; report every P2
and fix it only when it is critical or trivially easy; say which P2s you fixed and which
you left. Re-run until no P0/P1 remains. Green tests, a clean plannotator review, or an
agentic PR review never replace it. Each workspace's `finish` places this gate.

## DB and data migrations — the user approves each one explicitly (MUST FOLLOW)

The user's rule (2026-12-04): every DB or data migration is named at the gate, its diff is
shown, and the user approves it explicitly. Agents add migrations that the task does not need.

- A migration is any schema migration file, data migration, backfill, or one-off data-change
  script, new or changed.
- **Unrequested = a deviation.** The task (title, description, criteria, comments) and the
  user's words do not ask for a migration → the migration diverges from the task. Say so in
  every question about it: "The task does not ask for a migration." Offer the option without
  the migration too.
- **Plan gate** (`references/plan.md`, step 6): `PLAN.md` lists each migration. The gate
  message in chat names each one. An unrequested migration is a critical open question
  that the user answers before the gate opens.
- **Diff gate** (`references/finish.md` → §4a, §4b): the chat message lists each migration
  file and shows its full diff inline. Ask one `ask-user` per migration: approve or drop.
- A plan approval or a diff approval never approves a migration. Only the user's explicit
  answer about that migration does. Log it (*User decisions log*).
- Dropped → remove the migration and its dependent code. It is new code: targeted gate,
  `review`, then the gate again. A new migration, or a change to an approved one, needs a
  new approval.

## Docs — once, at the end, before the diff gate (MUST FOLLOW)

Never update docs while the code still changes. The user's rule (2026-11-19): "you should
update docs before you're merging". Write them once, when the code and its local review
fixes are final, in the pre-PR preparation: `references/finish.md` → §6a. They are part
of the diff the user approves at §4b and of the PR. A later code change (PR review, CI)
updates the docs in the same delta. No merge and no `cleanup` before it is done.

## Never suggest cleanup while work remains

Never end `review`, `changes`, `status` or `finish` by proposing `cleanup` (or "remove the
worktree?"). Mention it only when every PR of the branch is **merged** (not just
approved), the workspace's definition-of-done gates are green (for example an e2e PR and its
regression run), and no work is left — or when the user asks. Otherwise the next step is
`finish` or more work. An operator-accepted final state with failed or bypassed checks is
reported as complete with accepted exceptions, and cleanup as `force required`.

## Read on demand

**When a trigger below matches what you are about to do, read that file first** — before
you write, review or answer. The summary in this skill is not the full rule.

| When | Read |
|---|---|
| A handled-here subcommand runs | its file in the Step 3 table |
| You forward `new` or `plan` | `references/delegation.md` |
| A workspace's `new` / `plan` / `finish` / `cleanup` runs | `references/new.md`, `plan.md`, `finish.md`, `cleanup.md` |
| You need `$root`, `$branch`, `$base`, `$WT` or `real_changes` | `references/worktree-helpers.md` |
| You spawn a session branch or merge one back | `references/session-branches.md` |
| You run local checks, reuse verification, or wait for CI | `references/checks.md` |
| You change the task stage | `references/stages.md` |
| You work in a pair session | `references/pair-mode.md` → *Pair programming*, then `pair.md` |
| You launch plannotator, edit a `.md` that an open `annotate` shows, or generate a page for it (theme) | `sadensmol-review` → `references/plannotator.md` |
| You start a local stack | `references/infra.md` |
| A `.md` with a mermaid block goes to plannotator, a hand-over or a commit | `references/mermaid.md` |
| You add a new workspace | `references/adding-a-workspace.md` |
| A task is delegated (`.task-delegation.json`), or the user names Multica | `references/delegate.md` |
