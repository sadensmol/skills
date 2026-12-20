# Task token budget — implementation plan

Status: draft · Stage: PLAN · Mode: single · Updated: 2026-12-19

## Problem

A task can spend model tokens without any limit. Nothing counts what a task spends, in any harness, and nothing stops it.
A long plan loop, a stuck pair or a runaway subagent burns quota until the user notices by chance.

The approved design (see Sources) adds an automatic budget per task role, priced in USD at API prices.
The task stops hard when a role goes over its own budget, and only the user can raise it.
It must work the same way in Claude Code, OpenCode and Antigravity, for single and pair tasks.

## Done when

| Id | Observable outcome | Proven by |
|---|---|---|
| AC1 | The first check in a task worktree creates the task's budget record, with one budget per role (`single`, or `writer` and `reviewer`), without a question to the user | [V6](#new-coverage), [V8](#new-coverage) |
| AC2 | Every budget display shows the limit in USD and in tokens, and the spend in USD, tokens by class and percent | [V10](#new-coverage), [V19](#new-coverage) |
| AC3 | A role's spend counts its main sessions across restarts, its subagents and, for the reviewer, its pair threads, from each harness's own records, only after the budget's start | [V2](#new-coverage), [V3](#new-coverage), [V4](#new-coverage), [V5](#new-coverage), [V7](#new-coverage) |
| AC4 | Over its limit, a role's next tool call is refused in Claude Code, OpenCode and Antigravity, with the stop message and the raise choices | [V9](#new-coverage), [V15](#new-coverage), [V16](#new-coverage), [V17](#new-coverage) |
| AC5 | In a pair, the role that goes over stops alone; the other role goes on and gets one note that its peer is stopped | [V11](#new-coverage) |
| AC6 | `task budget raise <n>%` typed by the user adds n% of the first budget to that pane's role and lifts its stop; the model cannot raise a budget | [V12](#new-coverage), [V13](#new-coverage) |
| AC7 | While stopped, `task fresh` and `task switch --single` typed by the user can still run; the role stays stopped until a raise | [V14](#new-coverage) |
| AC8 | A check that fails or takes longer than 2 seconds allows the call and records the error, which `task status` shows | [V9](#new-coverage) |
| AC9 | A model with no price of its own is priced as the most expensive model of its provider, and the display names it | [V1](#new-coverage), [V10](#new-coverage) |
| AC10 | A real session in each harness, with a tiny limit, is stopped, shows the choices, and goes on after a raise | manual — [V19](#new-coverage) |

## Risks and gaps

- **Spend after the last check** — the check runs only before a tool call, so the turn that crosses the limit still finishes its text, and OpenCode spend is read at most every 20 seconds. The overshoot is one model turn. Accepted — the design picks a pre-tool gate ([U2](#decisions)).
- **Wrong prices mean a wrong stop** — the USD is only as good as the price table. [S1](#s1-record-the-api-price-of-every-model-the-tasks-run) records each price with its date and source page; a stale table under-counts or over-counts until it is updated.
- **Tasks that exist when this ships** — their first check starts the budget at that moment, so their past spend is not counted (assumes [Q3](#q3-spend-of-tasks-that-already-run-when-this-ships-2026-12-19-plan)).

## Open questions

### Q3 — Spend of tasks that already run when this ships (2026-12-19, PLAN)

- question: Should a task that already exists count only the spend after its first check, or all its past spend?
- recommendation: only after the first check — counting the past would stop many running tasks at once, right after the update.
- assumed: only after the first check (the record's `started` is the time of the first check).
- affects: [S3](#s3-know-which-task-and-role-every-session-belongs-to), [AC3](#done-when)

<details>
<summary>Q3 details</summary>

- options: (a) from the first check — no task stops at update time; (b) from the worktree's creation time — every long-running task may stop at its next tool call.
- checked: design → *The first budget* ("Only records created at or after the task budget's `started` time count"; lazy init by the first check).
- answer: 2026-12-20 (ask-user): “Only new spend (Recommended)”

</details>

### Q4 — Where the history of finished tasks is kept (2026-12-19, PLAN)

- question: May the check keep a small spend history file per machine, outside the task, so the "past tasks" rule still works after `task cleanup` deletes a worktree?
- recommendation: yes — a worktree and its record are deleted at cleanup, so without the file the history rule never reaches 5 tasks and every budget stays at the shipped default.
- assumed: yes, under the user's state folder (`$XDG_STATE_HOME`, else `~/.local/state`), together with a session-to-task index.
- affects: [S3](#s3-know-which-task-and-role-every-session-belongs-to), [S4](#s4-set-the-first-budget-from-past-tasks-or-the-shipped-default), [AC1](#done-when)

<details>
<summary>Q4 details</summary>

- options: (a) a machine history file, updated by the check at most once a minute per task; (b) only the records of live sibling worktrees — loses every cleaned-up task; (c) scan every transcript on the machine at each new task — too slow for a 2-second check.
- checked: design → *The first budget* ("History first: the task spend of this machine's past task worktrees"); `skills/task/scripts/cleanup-task.sh` removes the worktree base.
- answer: 2026-12-20 (ask-user): “Yes, keep history (Recommended)”

</details>

## Solution

Every check sees which task and role a session belongs to, sums that role's spend from the harness's own records, and compares the USD with the role's limit.
The first check of a role creates its budget: the 90th percentile of past task spend for the same model, times 1.5, rounded up, or the model's shipped default while there are fewer than 5 past tasks.
Under the limit the call goes on. Over it, the role is marked stopped and every tool call of that role is refused with the stop message, until the user types `task budget raise <n>%` in that role's pane.
In a pair the stopped role tells its peer through the pair bus, and again after a raise.
Each harness has one pre-tool caller and one user-prompt caller; all the logic is in one shared script, so the three harnesses behave the same.
`task new` and `task status` show each role's budget line.

```mermaid
flowchart TD
    A[Agent wants to run a tool] --> B{Session in a task worktree?}
    B -- no --> OK[Allow]
    B -- yes --> C[Find the role and its budget, create it if missing]
    C --> D[Add the new spend of the role's sessions]
    D --> E{Spend over the limit?}
    E -- no --> OK
    E -- yes --> F[Mark the role stopped, tell the peer]
    F --> G[Refuse the tool with the stop message]
    G --> H[User types task budget raise n percent]
    H --> I[Limit grows by n percent of the first budget, stop lifted]
    I --> OK
```

**Key decisions**
- USD at API prices is the enforced unit, tokens are shown beside it. [U1](#decisions)
- A pre-tool hook in every harness is the stop, not a model self-check. [U2](#decisions)
- Each pair role has its own budget and stops alone. [U5](#decisions)
- One shared script holds all rules; each harness only calls it. [D1](#decisions)
- Claude Code's plugin hook finds the shared script through the linked task skill, since the plugin copy holds hooks only. [D2](#decisions)

### Examples

#### `harness/model-prices.json` — new (invented values; [S1] fills the real ones)

```json
{"version": 1, "read": "<YYYY-MM-DD>",
 "models": {
  "claude-opus-5-5": {"provider": "anthropic", "source": "<pricing page URL>",
    "input": "<usd/MTok>", "output": "<usd/MTok>", "cache_read": "<usd/MTok>",
    "cache_write": "<usd/MTok>", "cache_write_1h": "<usd/MTok>",
    "tier": "high", "default_task_usd": "<usd>"},
  "claude-opus-5-5-medium": {"price_of": "claude-opus-5-5"},
  "gemini-4-carbon-high": {"price_of": "<google API model id>"},
  "openai/gpt-6.1-sol": {"price_of": "<openai API model id>"}}}
```

#### `<base>/.task-budget.json` — new (invented values)

```json
{"version": 1, "roles": {
  "writer": {"started": "2026-12-19T10:00:00Z", "harness": "claude", "model": "claude-opus-5-5",
    "sessions": ["<claude session uuid>"], "initial_usd": 40, "limit_usd": 60,
    "raises": [{"at": "2026-12-19T14:02:11Z", "pct": 50, "limit_usd": 60}],
    "stopped": null, "pass": null},
  "reviewer": {"started": "2026-12-19T10:00:05Z", "harness": "opencode", "model": "openai/gpt-6.3-astra",
    "sessions": ["<opencode session id>"], "initial_usd": 20, "limit_usd": 20,
    "raises": [], "stopped": {"at": "2026-12-19T15:40:00Z", "spent_usd": 20.31}, "pass": null}}}
```

#### Budget line and stop message — new (invented values)

```
Budget writer: $60 ≈ 12.4M tokens at claude-opus-5-5 API prices (spent $41.20, 69%: in 0.3M, out 0.4M, cache read 9.8M, cache write 0.6M)
TASK BUDGET STOP (reviewer): spent $20.31 (in 1.1M, out 0.2M, cache read 3.9M) of $20. Every tool is blocked.
Show the user these choices and end the turn:
  task budget raise 25%   → new limit $25
  task budget raise 50%   → new limit $30   (recommended for gpt-6.3-astra)
  task budget raise 100%  → new limit $40
  or act on the cause: task fresh, task switch --single, or stop the task.
  The task stays stopped until a raise.
```

## Implementation

### S1 — Record the API price of every model the tasks run

The builder reads each provider's public API pricing page and writes one shared price table with the date and the page of every price. Harness model ids without an API price of their own point to the API model they run.

<details>
<summary>S1 details</summary>

- where: create `harness/model-prices.json`; test in `skills/task/scripts/test_budget.py` → `PriceTableTests`.
- how:
  - Models to price: every model of `MODELS` and `CLAUDE_REVIEWER_MODEL` in `skills/task/scripts/pair.py` (`claude-opus-5-5`, `openai/gpt-6.3-astra`, `openai/gpt-6.1-sol`, `gemini-4-carbon-high`, `gemini-4-neon-high`), every model of `harness/opencode/provider-models.json` (strip the `#variant`), and the model names the harness records write: `claude-opus-5-5-medium` (agy runs Claude, [M4](#appendix)), the OpenCode `model.id` / `model.providerID` pair ([M1](#appendix)).
  - Read the price from the provider's official API pricing page, on the day of the build: input, output, cache read, cache write (Anthropic: 5-minute and 1-hour writes, both used, [M3](#appendix)). Fetch the page; never fill a price from memory. A page that has no row for a model → `price_of` the API model the harness runs it on, with `"note"`. No API model known → leave it out (the check then prices it at its provider's most expensive model).
  - Fields per priced model: `provider`, `source` (URL), `input`, `output`, `cache_read`, `cache_write`, optional `cache_write_1h`, `tier` (`high` | `mid` | `low`: the top third, middle and bottom of output prices in the table), `default_task_usd` (set in [S4](#s4-set-the-first-budget-from-past-tasks-or-the-shipped-default)). Top level: `version`, `read` (ISO date).
  - Output counts reasoning tokens at the output price (OpenCode reports them apart, [M1](#appendix)).
- needs: none
- check: [V1](#new-coverage)

</details>

### S2 — Count a role's spend from each harness's own records

A shared script reads new usage lines from Claude Code transcripts, Antigravity transcripts and the OpenCode server, and turns them into tokens by class and USD. It remembers how far it read each file, so a check reads only what is new.

<details>
<summary>S2 details</summary>

- where: create `skills/task/scripts/budget.py`; tests in `skills/task/scripts/test_budget.py` → `UsageTests`.
- interfaces (produced, used by [S3](#s3-know-which-task-and-role-every-session-belongs-to)–[S6](#s6-let-only-the-user-raise-a-budget-or-act-on-the-cause)):
  - `Usage` dataclass: `input`, `output`, `reasoning`, `cache_read`, `cache_write`, `cache_write_1h` (int); `add(other)`; `usd(price: dict) -> float`; `total() -> int`.
  - `Prices.load(path: Path) -> Prices`; `Prices.price_for(model: str) -> tuple[dict, str | None]` — the price and a note (`no price for <model>: priced as <model>`) when it fell back.
  - `claude_usage(session: str, since: datetime, cache: dict) -> dict[str, Usage]` (model → usage).
  - `agy_usage(conversation: str, since: datetime, cache: dict) -> dict[str, Usage]`.
  - `opencode_usage(roots: list[str], api, cache: dict, now: float) -> dict[str, Usage]`.
- how:
  - Claude Code: the transcript is `<config>/projects/*/<session>.jsonl`, `<config>` = `$CLAUDE_CONFIG_DIR` or `~/.claude` (as `claude_transcript_exists` in pair.py); subagents are `<config>/projects/*/<session>/subagents/agent-*.jsonl` ([M2](#appendix)). Take assistant lines with `message.usage`; one message appears on several lines with the same `message.id` and the same usage ([M2](#appendix)) → count each `message.id` once. Cache writes: `usage.cache_creation.ephemeral_1h_input_tokens` at `cache_write_1h`, the rest of `cache_creation_input_tokens` at `cache_write`. Skip lines whose `timestamp` is before `since`.
  - Antigravity: `<agy data dir>/brain/<conversation>/.system_generated/logs/transcript_full.jsonl`, data dir = `$AGY_DATA_DIR` or `~/.gemini/antigravity-cli` (as `agy_data_dir` in pair.py). Steps of type `PLANNER_RESPONSE` carry `model`, `input_tokens`, `cache_read_tokens`, `output_tokens`, `created_at` ([M4](#appendix)). Count `input_tokens` at the full input price and `cache_read_tokens` at the cache price ([D6](#decisions)).
  - OpenCode: through `pair.OpenCodeApi` (import pair.py; `PAIR_OPENCODE_URL` points tests at a stub). Per root id: `GET /api/session/<id>`, and its children with `GET /api/session?directory=<dir>&limit=200`, keeping every session whose `parentID` chain reaches a root. Fields: `tokens.input`, `tokens.output`, `tokens.reasoning`, `tokens.cache.read`, `tokens.cache.write`, `model.id`, `model.providerID`, `time.created` ([M1](#appendix)). The server `cost` is ignored ([D7](#decisions)). Refresh at most every 20 s per role; between refreshes use the cached totals.
  - Cache file `<base>/.task-budget.cache.json`: per file `{"offset": <bytes>, "seen": [message ids of the last 200 lines], "usage": {...}}`; per OpenCode role `{"at": <epoch>, "usage": {...}}`; `errors`: last 5 errors with time. A file that shrank → read it from 0.
  - Lookup order in `price_for`: exact id → id without `providerID/` → id without `#variant` and `[1m]` → `price_of` chain → most expensive `output` of the same provider (`claude-` anthropic, `gpt-`/`openai/` openai, `gemini-` google) → most expensive in the table.
- needs: [S1](#s1-record-the-api-price-of-every-model-the-tasks-run)
- check: [V2](#new-coverage), [V3](#new-coverage), [V4](#new-coverage), [V5](#new-coverage)

</details>

### S3 — Know which task and role every session belongs to

The script finds the task from the session's folder, or from a machine index of sessions it has seen, and maps the session to its role from the pair config, a parent session or the session list of the role. It keeps the budget record and moves a single session's budget to the writer when the task becomes a pair.

<details>
<summary>S3 details</summary>

- where: `skills/task/scripts/budget.py`; `skills/task/scripts/pair.py` (new pure helper); tests `test_budget.py` → `RoleTests`, `RecordTests`.
- interfaces:
  - `find_base(cwd: str) -> Path | None` — walk up to the folder whose parent is named `.worktrees` (as `harness/opencode/plugin/task-decisions`).
  - `Record.load(base: Path) -> Record`; `Record.save()` — under `fcntl.flock` on `<base>/.task-budget.lock`, atomic replace; `exclude_from_git(base, "/.task-budget*")` from pair.py.
  - `resolve_role(base: Path, rec: Record, harness: str, session: str, parent: str | None) -> str`.
  - pair.py: `role_model(base: Path, role: str, harness: str) -> str` — the model id the role runs now: `CLAUDE_REVIEWER_MODEL` for a Claude reviewer, else `MODELS[stage][kind]`, else the provider table of `harness/opencode/provider-models.json` for a non-inherit provider.
- how:
  - Session → task: `find_base(cwd)`; when none, the machine index `<state>/task-budget/sessions.json` (`<state>` = `$XDG_STATE_HOME` or `~/.local/state`) maps a known session id to its base, so an agent that changed folder is still checked (assumes [Q4](#q4-where-the-history-of-finished-tasks-is-kept-2026-12-19-plan)). Neither → allow.
  - Role, in order: the id is already in a role's `sessions` → that role; `.pair/config.json` → `claude_session[role]`, `opencode.session`, the agy role session files `.pair/agy-<role>.session`, every thread `meta.json` `reviewer_session` → reviewer; `parent` (Claude subagents share the parent `session_id`; agy `rootConversationId`; OpenCode `parentID`) → the parent's role; else `writer` when `.pair/config.json` exists, else `single`.
  - Lazy init of a role: `started` = now (assumes [Q3](#q3-spend-of-tasks-that-already-run-when-this-ships-2026-12-19-plan)), `harness`, `model` = `role_model(...)`, `initial_usd` = [S4](#s4-set-the-first-budget-from-past-tasks-or-the-shipped-default), `limit_usd` = `initial_usd`, `raises` = [], `stopped` = null, `pass` = null.
  - Pair migration on load: a pair config and a `single` role with no `writer` → rename `single` to `writer` (keeps spend, limit, raises). A `--single` session beside a pair resolves to `writer` ([D4](#decisions)).
  - Every new session id is added to the role's `sessions` and to the machine index.
- needs: [S2](#s2-count-a-role-s-spend-from-each-harness-s-own-records)
- check: [V6](#new-coverage), [V7](#new-coverage)

</details>

### S4 — Set the first budget from past tasks or the shipped default

The first budget of a role is the 90th percentile of the spend of past tasks on the same model, times 1.5, rounded up to a round number. With fewer than 5 past tasks it is the model's shipped default, which the builder computes once from the author's own task history.

<details>
<summary>S4 details</summary>

- where: `skills/task/scripts/budget.py` (`initial_usd`, `history`, `seed` command); `harness/model-prices.json` (`default_task_usd`); tests `test_budget.py` → `InitialBudgetTests`.
- interfaces:
  - `initial_usd(harness: str, model: str, prices: Prices, history: list[dict]) -> int`.
  - `round_up(usd: float) -> int` — the next value of 1, 2, 5 × 10^k (37 → 50, 120 → 200, 4.1 → 5).
  - `budget.py seed [--write-defaults]` — scans past task worktrees: Claude transcripts whose line `cwd` has a `/.worktrees/<branch>` part, agy conversations whose `transcript_full.jsonl` names a worktree folder, OpenCode sessions whose `location.directory` has one; groups spend by task base, harness and API model (`price_of` target); appends to the history file; with `--write-defaults` writes `default_task_usd` = `round_up(p90 × 1.5)` per model into the price table.
- how:
  - History file `<state>/task-budget/history.json` (assumes [Q4](#q4-where-the-history-of-finished-tasks-is-kept-2026-12-19-plan)): `{"<base>#<started>": {"<role>": {"harness", "model", "spent_usd", "updated"}}}`. The check upserts its own task at most once a minute. Only entries not updated for 24 hours count as past tasks ([D5](#decisions)).
  - Group key: harness and the API model the role's model prices as.
  - A model with no history at build time gets the default of the model with the most history, scaled by the ratio of their output prices ([D5](#decisions)); the builder notes this in the table's `note`.
  - Builder step: run `python3 skills/task/scripts/budget.py seed --write-defaults` on the author's machine, read the result, and keep only numbers in the repo (no paths, no branch names).
- needs: [S1](#s1-record-the-api-price-of-every-model-the-tasks-run), [S3](#s3-know-which-task-and-role-every-session-belongs-to)
- check: [V8](#new-coverage)

</details>

### S5 — Refuse every tool of a role that is over its budget

The check allows the call when the role is under its limit and refuses it with the stop message when it is over; a broken or slow check allows the call and records why. A role that has just stopped tells its peer once, and no tool call may run the budget's raise path itself.

<details>
<summary>S5 details</summary>

- where: `skills/task/scripts/budget.py` (`check` command, `stop_message`); `skills/task/scripts/pair.py` (`NO_REPLY_KINDS` gets `"BUDGET:"`); tests `test_budget.py` → `CheckTests`.
- interfaces:
  - `budget.py check --harness <claude|opencode|antigravity>`; stdin JSON `{"session", "parent", "cwd", "tool", "command"}`; stdout one JSON object: `{"decision": "allow"}` or `{"decision": "deny", "reason": "<stop message>"}`; exit 0 always.
  - `stop_message(role: str, spent: Usage, spent_usd: float, rec_role: dict, prices: Prices) -> str` — the text of the Examples, with the three steps and the recommended one.
  - `recommended_step(tier: str) -> int` — `high` 25, `mid` 50, `low` 100.
- how:
  - Order: not a task → allow. A `command` that runs `budget.py` with `prompt` → deny always ("only the user raises a budget") ([D3](#decisions)). Role stopped and a valid `pass` → allow the tools of [S6](#s6-let-only-the-user-raise-a-budget-or-act-on-the-cause). Spend ≤ `limit_usd` → allow. Spend > limit → set `stopped` = `{"at", "spent_usd"}` once, notify the peer, deny.
  - Peer note: in a pair, start `pair.py send --base <base> --to <peer> --stdin` detached, body `BUDGET: The <role> hit its budget and is stopped.` A new `BUDGET:` kind needs no reply and is never held ([D8](#decisions)).
  - A 2-second deadline (`signal.alarm` or a timed read loop): on timeout or any exception → allow and append `{"at", "error"}` to the cache file's `errors`.
  - Tokens line: `limit_usd` ÷ the role's USD per token so far, or the table blend when the role has no spend yet.
- needs: [S2](#s2-count-a-role-s-spend-from-each-harness-s-own-records), [S3](#s3-know-which-task-and-role-every-session-belongs-to), [S4](#s4-set-the-first-budget-from-past-tasks-or-the-shipped-default)
- check: [V9](#new-coverage), [V10](#new-coverage), [V11](#new-coverage)

</details>

### S6 — Let only the user raise a budget or act on the cause

The user-prompt callers pass the typed text to the script. `task budget raise <n>%` raises that pane's role and lifts its stop; `task fresh` or `task switch --single` typed while stopped opens a short pass for that command only.

<details>
<summary>S6 details</summary>

- where: `skills/task/scripts/budget.py` (`prompt` command); tests `test_budget.py` → `PromptTests`.
- interfaces:
  - `budget.py prompt --harness <h>`; stdin JSON `{"session", "parent", "cwd", "prompt"}`; stdout `{"context": "<text for the agent>"}` or `{}`.
  - `parse_raise(prompt: str) -> int | None` — `^\s*/?task budget raise\s+(\d{1,4})\s*%\s*$` (case-insensitive), 1–1000.
  - `raise_limit(role: dict, pct: int, now: datetime) -> float` — `limit_usd += initial_usd × pct / 100`; appends to `raises`; clears `stopped` and `pass`.
- how:
  - Raise → context `TASK BUDGET RAISED (<role>): new limit $<x> (<tokens>). Tell the user in one line and go on.`; in a pair, send the peer `BUDGET: The <role> budget was raised to $<x>; it goes on.`
  - Cause command while stopped (`/?task fresh…`, `/?task switch --single`) → `pass` = `{"command", "until": now + 10 min}` and context `TASK BUDGET STOP stays: run only <command>; the role stays stopped until a raise.` During the pass the check allows: shell commands that run `pair.py`, `new-task.sh`, `task-base.sh` or `agtermctl`, and non-edit, non-shell tools (reads, skill loads); it denies edits and other shell commands ([D3](#decisions)).
  - Any other prompt → `{}`. The prompt is never blocked.
- needs: [S5](#s5-refuse-every-tool-of-a-role-that-is-over-its-budget)
- check: [V12](#new-coverage), [V13](#new-coverage), [V14](#new-coverage)

</details>

### S7 — Wire the check into Claude Code

The plugin gets one guard for every tool and one for the user's prompt, both calling the shared script. The guard finds the script through the linked task skill and allows the call when it cannot find it.

<details>
<summary>S7 details</summary>

- where: create `plugin/hooks/task-budget.py` and `plugin/hooks/task-budget.test.py`; modify `plugin/hooks/hooks.json`.
- how:
  - `task-budget.py --pretooluse`: reads the Claude payload (`session_id`, `cwd`, `tool_name`, `tool_input.command`, `agent_id`), calls `budget.py check --harness claude` with `parent` = `session_id` when `agent_id` is set; a deny prints `{"hookSpecificOutput": {"hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": <reason>}}`.
  - `task-budget.py --prompt`: calls `budget.py prompt --harness claude`; prints `{"hookSpecificOutput": {"hookEventName": "UserPromptSubmit", "additionalContext": <context>}}` when there is one.
  - Script lookup, first found ([D2](#decisions)): `${CLAUDE_PLUGIN_ROOT}/../skills/task/scripts/budget.py`, `${CLAUDE_CONFIG_DIR:-~/.claude}/skills/<ns>-task/scripts/budget.py`, `~/.agents/skills/<ns>/task/scripts/budget.py`; `<ns>` from `plugin/.claude-plugin/plugin.json` `name`. None → allow, silently. Subprocess timeout 3 s → allow.
  - `hooks.json`: `PreToolUse` gets a new entry `{"matcher": "*", "hooks": [{"type": "command", "command": "python3 \"${CLAUDE_PLUGIN_ROOT}/hooks/task-budget.py\" --pretooluse", "timeout": 5}]}`; `UserPromptSubmit` gets `task-budget.py --prompt`, timeout 5. Pair panes keep the plugin hooks beside their own settings hooks (design → *The check and the hard stop*).
- needs: [S5](#s5-refuse-every-tool-of-a-role-that-is-over-its-budget), [S6](#s6-let-only-the-user-raise-a-budget-or-act-on-the-cause)
- check: [V15](#new-coverage)

</details>

### S8 — Wire the check into Antigravity

The Antigravity hook runs the check before every tool, not only before shell and file tools, and passes the user's turn text to the prompt handler. Its answer becomes Antigravity's deny or an injected note.

<details>
<summary>S8 details</summary>

- where: `harness/antigravity/hook.py` (`on_pre_tool`, `on_pre_invocation`, new `budget()` helper and `BUDGET_PY`); `harness/antigravity/install.sh` (PreToolUse matcher); `harness/antigravity/install.test.sh`; `harness/antigravity/antigravity.md` (one line on the budget hook).
- how:
  - `BUDGET_PY` = `REPO/skills/task/scripts/budget.py`, overridable by `AGY_HOOK_BUDGET_PY` for tests (as `AGY_HOOK_PAIR_PY`).
  - `on_pre_tool`: first, `budget check --harness antigravity` with `session` = `conversationId`, `parent` = `rootConversationId` when it differs, `cwd`, `tool` = `toolCall.name`, `command` = `args.CommandLine`; deny → `{"decision": "deny", "reason": <reason>}`; then the existing guards.
  - `on_pre_invocation`: on a new user turn (the existing `new_user_turn` branch), `budget prompt` with `lastUserInput`; its context joins the injected texts.
  - `install.sh`: PreToolUse matcher becomes `*` so every tool reaches the check ([D9](#decisions)); the existing guards already filter by tool name.
- needs: [S5](#s5-refuse-every-tool-of-a-role-that-is-over-its-budget), [S6](#s6-let-only-the-user-raise-a-budget-or-act-on-the-cause)
- check: [V16](#new-coverage)

</details>

### S9 — Wire the check into OpenCode

A new OpenCode server plugin runs the check before every tool and passes typed prompts to the prompt handler, the same way the secret guard plugin calls its Python rule. The installer registers it with the other plugins.

<details>
<summary>S9 details</summary>

- where: create `harness/opencode/plugin/task-budget/index.js` and `index.test.mjs`; modify `harness/opencode/install.sh` (plugin list), `harness/opencode/install.test.sh` (section 10b `OURS`), `harness/opencode/opencode.md` if it lists the plugins.
- interfaces: `export const BUDGET` (path to `skills/task/scripts/budget.py`, relative to the plugin file); `export const verdict(input, run = spawnSync)`; `export const makeHook(ctx, run)`; `export const makePromptHook(ctx, run)`; `export const addNote(event)`; default `{ id: "task-budget", setup }`.
- how:
  - `ctx.tool.hook("execute.before", …)`: `session` = `event.sessionID`, `parent` = `parentID` from `ctx.session.get({ sessionID })` (as `provider-follow`), `cwd` = `event.input.workdir` or `ctx.location.directory`, `tool` = `event.tool`, `command` = `event.input.command`; deny → `throw new Error(reason)`. Timeout 3000 ms → allow.
  - `ctx.session.hook("prompt", …)` with `event.prompt.text`: the design names `chat.message`, but OpenCode 2 plugins see typed text through the `prompt` session hook (`skills/task/scripts/pair-opencode-plugin/server.js`) ([D10](#decisions)). The context text waits in memory per session and `ctx.session.hook("context", addNote)` adds it to the next model call's system parts once (as `quote-question`).
  - Pair reviewers load the user's global plugins too, so the reviewer and its threads are covered.
- needs: [S5](#s5-refuse-every-tool-of-a-role-that-is-over-its-budget), [S6](#s6-let-only-the-user-raise-a-budget-or-act-on-the-cause)
- check: [V17](#new-coverage)

</details>

### S10 — Show the budget where the user looks and teach the agents the stop

`task new` and `task status` show the budget line of each role, and the task skill tells the agent what the stop and the raise mean. The pair protocol learns the new budget message kind.

<details>
<summary>S10 details</summary>

- where: `skills/task/scripts/budget.py` (`show` command); `skills/task/SKILL.md` (description triggers `task budget raise`, a row in Step 3's table, a short `## Task budget (MUST FOLLOW)` section); `skills/task/references/new.md` (start line); `skills/task/references/status.md` (budget row and failed-check errors); `skills/task/references/pair-mode.md` (one budget per role); `skills/task/references/fresh.md` (fresh does not lift a stop); `skills/task/pair.md` (`BUDGET:` kind in the kinds list).
- interfaces: `budget.py show --base <base> [--harness <h>]` — creates missing roles (single: `--harness`; pair: the config), prints one budget line per role, then `no price for …` notes and the last errors.
- how:
  - SKILL.md section, at most 10 lines: the budget is automatic and never asked; on `TASK BUDGET STOP` show the choices and end the turn; never try to raise it; `task budget raise <n>%` is handled by the hook, the agent only confirms the new limit from the hook's note.
  - new.md: after the session opens, run `show` and add its lines to the start line.
  - status.md: a `Budget` row per role from `show`.
- needs: [S5](#s5-refuse-every-tool-of-a-role-that-is-over-its-budget), [S6](#s6-let-only-the-user-raise-a-budget-or-act-on-the-cause)
- check: [V18](#new-coverage)

</details>

### S11 — Prove the stop and the raise in a real session of each harness

Run a real task session in Claude Code, OpenCode and Antigravity with a tiny limit, see each one stop with the choices, raise it, and see it go on. Then run every suite and the repository's leak sweep.

<details>
<summary>S11 details</summary>

- where: a throwaway task worktree; no repository file.
- how: per harness — start the session in the worktree, set `limit_usd` to 0.01 in `.task-budget.json`, ask for any tool, quote the deny text; type `task budget raise 100%`, quote the hook's note and the next tool's result. In a pair (Claude writer, OpenCode reviewer): stop only the reviewer, show that the writer still runs tools and got the `BUDGET:` note.
- Leak sweep: `CLAUDE.md` → *Before every commit* commands over `skills/ agents/ commands/ harness/ plugin/`; the price table holds only public prices and numbers.
- No commit: the user decides when to commit ([D11](#decisions)).
- needs: [S1](#s1-record-the-api-price-of-every-model-the-tasks-run)–[S10](#s10-show-the-budget-where-the-user-looks-and-teach-the-agents-the-stop)
- check: [V19](#new-coverage)

</details>

## Testing

### New coverage

| Id | What it proves | Type |
|---|---|---|
| V1 | The price table parses, every model the tasks run has a price or a `price_of` that resolves, every price has a date and a source, and an unknown model falls back to its provider's most expensive | unit |
| V2 | Claude spend counts each message once, splits 1-hour cache writes, adds subagent transcripts and skips lines before the start | unit |
| V3 | A second check reads only the new bytes of a transcript, and a shrunk file is read again from the start | unit |
| V4 | Antigravity spend sums the steps of a conversation after the start | unit |
| V5 | OpenCode spend sums a root session and its children from a stub server, counts reasoning as output, and is refreshed at most every 20 seconds | unit |
| V6 | The first check creates the record with the right roles; a pair created later turns `single` into `writer` with its spend and limit | unit |
| V7 | A session maps to its role from the pair config, a parent, a thread or the machine index after it left the worktree | unit |
| V8 | The first budget uses past tasks when there are at least 5, else the shipped default, and rounds up | unit |
| V9 | Under the limit the check allows; over it denies with the stop message; a timeout or a broken record allows and records the error | unit |
| V10 | The stop message and the budget line show USD, tokens by class, the three raise steps with the tier's recommended step, and the price fallback note | unit |
| V11 | In a pair only the role over its limit is denied, and its peer gets one `BUDGET:` note | unit |
| V12 | A typed raise adds the percent of the first budget, logs it and lifts the stop; a malformed raise changes nothing | unit |
| V13 | A tool call that runs the raise path is denied, under or over the limit | unit |
| V14 | A cause command while stopped opens a 10-minute pass for its own commands only; the role stays stopped | unit |
| V15 | The Claude Code hooks turn the script's answer into a PreToolUse deny and a prompt note, and allow when the script is missing | unit |
| V16 | The Antigravity hook denies any tool of a stopped role, injects the raise note, and the installer registers PreToolUse for every tool | integration |
| V17 | The OpenCode plugin throws the stop message, passes the parent session, injects the raise note once, and the installer registers it | unit |
| V18 | `show` prints one budget line per role and creates missing roles | unit |
| V19 | A real session in each harness stops with the choices and goes on after a typed raise; in a pair only the stopped role stops | manual |

### Regression risk

- The Antigravity PreToolUse matcher widens to every tool; the secret scan, secret output and test wrapper guards must still run only for their own tools (existing `install.test.sh` section 9 and the hook tests).
- A new `PreToolUse` and `UserPromptSubmit` entry in the Claude plugin adds a process per tool call; a slow script must never block a session (V9, V15).
- `pair.py` gains a message kind and a helper; the pair suite must stay green.
- The real-session stop and raise (V19) has no automated test across live harnesses.

<details>
<summary>Test details</summary>

- [V1](#new-coverage)–[V14](#new-coverage), [V18](#new-coverage): add `skills/task/scripts/test_budget.py` (unittest, the style of `test_pair.py`), with temp `CLAUDE_CONFIG_DIR`, `AGY_DATA_DIR`, `XDG_STATE_HOME`, and `PAIR_OPENCODE_URL` at a stub server (reuse `StubOpencode` from `test_pair.py`). Classes: `PriceTableTests`, `UsageTests`, `RoleTests`, `RecordTests`, `InitialBudgetTests`, `CheckTests`, `PromptTests`, `ShowTests`.
  - [V2](#new-coverage) `test_claude_counts_message_once`: 3 lines with one `message.id` → output counted once; `test_claude_1h_cache_write`: `ephemeral_1h_input_tokens` priced at `cache_write_1h`; `test_claude_subagents_added`; `test_claude_skips_before_start`.
  - [V9](#new-coverage) `test_over_limit_denies` asserts `reason` starts with `TASK BUDGET STOP (single)`; `test_timeout_allows_and_records` (a stub reader that sleeps 3 s) asserts `decision == "allow"` and one entry in `errors`.
  - [V12](#new-coverage) `test_raise_adds_percent_of_initial`: initial 40, limit 60, `raise 50%` → 80, `stopped` null, 2 raises.
  - [V13](#new-coverage) `test_tool_running_prompt_path_denied`: command `python3 …/budget.py prompt --harness claude` → deny with the stop not set.
  - [V14](#new-coverage) `test_fresh_pass_allows_pair_py_only`: `pair.py fresh …` allowed, `ls` denied, an edit tool denied, after 11 minutes `pair.py` denied.
- [V15](#new-coverage): add `plugin/hooks/task-budget.test.py` (the style of `secret-output-guard.test.py`) with a stand-in `budget.py` through an env override.
- [V16](#new-coverage): extend `harness/antigravity/install.test.sh` → the `hook.py` section with a stand-in `AGY_HOOK_BUDGET_PY`, and change the matcher assertion to `*`.
- [V17](#new-coverage): add `harness/opencode/plugin/task-budget/index.test.mjs` (the style of `secret-output-guard/index.test.mjs`); extend `harness/opencode/install.test.sh` section 10b `OURS` with the new plugin URL.
- Existing suites to run: `test_pair.py` (pair kinds, config), `secret-output-guard.test.py`, both installer tests, every `harness/opencode/plugin/*/index.test.mjs`.
- Commands:
  - during work: `python3 -m unittest -v skills/task/scripts/test_budget.py`; `python3 -I plugin/hooks/task-budget.test.py`; `node --test harness/opencode/plugin/task-budget/index.test.mjs`; `bash harness/antigravity/install.test.sh`; `bash harness/opencode/install.test.sh`.
  - at finish: `python3 -m unittest skills/task/scripts/test_pair.py`; `node --test harness/opencode/plugin/*/index.test.mjs`; `claude plugin validate ./plugin`; `docker compose -f test/compose.yaml run --rm test`.

</details>

## Documentation

- `README.md` → *Install* of each harness and *Harness differences*: the budget hook, its price table, and that a raise is typed by the user.
- `harness/antigravity/antigravity.md` and `harness/opencode/opencode.md`: the budget hook among the hooks and plugins they list.
- `skills/task/SKILL.md` and its references: covered by [S10](#s10-show-the-budget-where-the-user-looks-and-teach-the-agents-the-stop).

## Appendix

<details>
<summary>Sources, measurements, constraints and options</summary>

### Sources

| Source | Link / path | Evidence it provides |
|---|---|---|
| Design | `docs/superpowers/specs/2026-12-19-task-token-budget-design.md` | the whole behaviour; source of truth |
| Repo rules | `CLAUDE.md`, `AGENTS.md` | public repo, no paths or names, harness parity, the user commits |
| Pair config and roles | `skills/task/scripts/pair.py` (`MODELS`, `CLAUDE_REVIEWER_MODEL`, `stage_note`, `claude_settings`, `stage_flags`, `agy_session_file`, `OpenCodeApi`, `latest_opencode_session`, `cmd_send`, `NO_REPLY_KINDS`, `exclude_from_git`, `bus_lock`) | where every session id of a role is recorded; how to reach the OpenCode server; how to message the peer |
| Claude plugin hooks | `plugin/hooks/hooks.json`, `plugin/hooks/secret-output-guard.py`, `plugin/hooks/skill-activation.sh` | hook entries, deny shape, how a plugin hook finds the linked skills |
| Antigravity hook | `harness/antigravity/hook.py`, `harness/antigravity/install.sh:186-188`, `harness/antigravity/install.test.sh` | payload fields, deny shape, the narrow PreToolUse matcher |
| OpenCode plugins | `harness/opencode/plugin/secret-output-guard`, `test-wrapper-guard`, `provider-follow`, `quote-question`, `task-decisions`; `skills/task/scripts/pair-opencode-plugin/server.js`; `harness/opencode/install.sh`, `install.test.sh` | `execute.before`, `prompt` and `context` hooks; plugin registration |
| OpenCode models | `harness/opencode/provider-models.json` | the Google model ids per role |
| Task skill | `skills/task/SKILL.md`, `references/status.md`, `new.md`, `pair-mode.md`, `fresh.md`, `pair.md` | where the budget line, the triggers and the message kind go |

### Measurements

| Id | What | Tool, environment, time | Command / query | Result | Meaning |
|---|---|---|---|---|---|
| M1 | OpenCode session fields | `opencode api`, this machine, 2026-12-19 | `opencode api GET '/api/session?limit=2&order=desc'`, keys only | `id`, `model.id`, `model.providerID`, `model.variant`, `cost` (0), `tokens.input`, `tokens.output`, `tokens.reasoning`, `tokens.cache.read`, `tokens.cache.write`, `time.created` (ms), `location.directory` | the spend fields; `cost` is 0 on a plan sign-in, so USD comes from the table |
| M2 | Claude transcript usage lines | Python over the newest task transcript, 2026-12-19 | count `message.usage` lines and distinct `message.id` | 560 lines, 256 ids, up to 7 lines per id, 0 ids with differing usage; subagents at `projects/<dir>/<session>/subagents/agent-*.jsonl` | count each message once; subagent location |
| M3 | Claude cache write split | same transcript | read `usage.cache_creation` | `ephemeral_1h_input_tokens` in use (1317 in the last message) | 1-hour writes need their own price |
| M4 | Antigravity step fields | newest `transcript_full.jsonl`, 2026-12-19 | read the first `PLANNER_RESPONSE` | `model` `claude-opus-5-5-medium`, `input_tokens`, `cache_read_tokens`, `output_tokens`, `created_at`; 60 conversations in `brain/` | agy also runs Claude models; it needs a `price_of` entry |

### Global constraints

- Public repo: no workspace names, no local paths, no secrets, no personal data in any file ([S1](#s1-record-the-api-price-of-every-model-the-tasks-run), [S4](#s4-set-the-first-budget-from-past-tasks-or-the-shipped-default), [S11](#s11-prove-the-stop-and-the-raise-in-a-real-session-of-each-harness)).
- Harness parity: Claude Code, OpenCode and Antigravity are changed and verified in the same change.
- The user never sets the first budget; the model never raises one.
- A broken check never blocks a session (2 seconds, then allow).
- Prices are read from the providers' pages at build time, with date and source; none are written from memory.

### Options

| Option | Advantages | Drawbacks | Verdict |
|---|---|---|---|
| Hook gate in every harness | hard, model-independent | one process per tool call | chosen — [U2](#decisions) |
| Model self-check at checkpoints | no hooks | soft, skippable | rejected — design |
| External watcher that kills sessions | stops text turns too | cuts edits, one more process | rejected — design |
| Plugin hook holds the whole logic | no lookup | three copies of the rules | rejected — [D1](#decisions) |

</details>

### Q&A

<details>
<summary>Q&A history</summary>

#### Q1 — Meaning of the USD figure (2026-12-19)

- asked by: agent → user
- question: Task token budget: what should its USD figure mean?
- answer: API price (Recommended)

#### Q2 — How the hard stop works (2026-12-19)

- asked by: agent → user
- question: Which way should the task budget hard stop work?
- answer: Hook gate (Recommended)

</details>

### Decisions

<details>
<summary>Decision history</summary>

#### U1 — USD is the API price of the tokens (2026-12-19)

- asked: 2026-12-19 (ask-user, answer to Q1): “API price (Recommended)”
- decided: I decided to price every token class at the provider's public API price and to enforce the limit in USD.
- done: Written into [S1](#s1-record-the-api-price-of-every-model-the-tasks-run), [S2](#s2-count-a-role-s-spend-from-each-harness-s-own-records), [S5](#s5-refuse-every-tool-of-a-role-that-is-over-its-budget) and the Examples; no implementation recorded.
- where: [S1](#s1-record-the-api-price-of-every-model-the-tasks-run), [S2](#s2-count-a-role-s-spend-from-each-harness-s-own-records), [S5](#s5-refuse-every-tool-of-a-role-that-is-over-its-budget), [AC2](#done-when)

#### U2 — The stop is a hook gate (2026-12-19)

- asked: 2026-12-19 (ask-user, answer to Q2): “Hook gate (Recommended)”
- decided: I decided to stop a role through the pre-tool hook of each harness.
- done: Written into [S5](#s5-refuse-every-tool-of-a-role-that-is-over-its-budget), [S7](#s7-wire-the-check-into-claude-code), [S8](#s8-wire-the-check-into-antigravity), [S9](#s9-wire-the-check-into-opencode); no implementation recorded.
- where: [S5](#s5-refuse-every-tool-of-a-role-that-is-over-its-budget), [S7](#s7-wire-the-check-into-claude-code), [S8](#s8-wire-the-check-into-antigravity), [S9](#s9-wire-the-check-into-opencode), [AC4](#done-when)

#### U3 — Never ask for the first limit; show it in USD (2026-12-19)

- asked: 2026-12-19 (chat): “let's add token limit to each task (max reasonable amount for the harness started the task). if it goes after this amount you HARD STOP THE TASK, AND ASK USER TO INCREASE LIMIT OR MAKE SOME ACTOIN TO SOLVE THIS PROBLEM. increase limit  should be provided with percentage from the main limit (reasonable by model as well). when you calculate limit, please show the amount of subscription in USD. never ask user for initial limit, just calculate it, estimate with USD and save to the task. check when you goes over the limit and HARD STOP. UNDERSTAND?”
- decided: I decided to calculate the first budget per role, save it in the task record, show it with USD, and offer raises as a percentage of the first budget with a step by model price tier.
- done: Written into [S3](#s3-know-which-task-and-role-every-session-belongs-to), [S4](#s4-set-the-first-budget-from-past-tasks-or-the-shipped-default), [S5](#s5-refuse-every-tool-of-a-role-that-is-over-its-budget), [S6](#s6-let-only-the-user-raise-a-budget-or-act-on-the-cause), [S10](#s10-show-the-budget-where-the-user-looks-and-teach-the-agents-the-stop); no implementation recorded.
- where: [S3](#s3-know-which-task-and-role-every-session-belongs-to)–[S6](#s6-let-only-the-user-raise-a-budget-or-act-on-the-cause), [S10](#s10-show-the-budget-where-the-user-looks-and-teach-the-agents-the-stop), [AC1](#done-when), [AC6](#done-when)

#### U4 — Harness parity (2026-12-19)

- asked: 2026-12-19 (repo rule, `CLAUDE.md` / global instructions): “Support Claude Code, OpenCode and Antigravity together.”
- decided: I decided to implement and verify all three harnesses in this one change.
- done: Written into [S7](#s7-wire-the-check-into-claude-code), [S8](#s8-wire-the-check-into-antigravity), [S9](#s9-wire-the-check-into-opencode), [S11](#s11-prove-the-stop-and-the-raise-in-a-real-session-of-each-harness); no implementation recorded.
- where: [S7](#s7-wire-the-check-into-claude-code)–[S9](#s9-wire-the-check-into-opencode), [S11](#s11-prove-the-stop-and-the-raise-in-a-real-session-of-each-harness)

#### U5 — Every pair session has its own limit (2026-12-19)

- asked: 2026-12-19 (chat): “sure go ahead. in pair session - every sessoin has its own limit!”
- decided: I decided to keep one budget per role (writer, reviewer) and to stop each role alone.
- done: Written into [S3](#s3-know-which-task-and-role-every-session-belongs-to), [S5](#s5-refuse-every-tool-of-a-role-that-is-over-its-budget), [S6](#s6-let-only-the-user-raise-a-budget-or-act-on-the-cause); no implementation recorded.
- where: [S3](#s3-know-which-task-and-role-every-session-belongs-to), [S5](#s5-refuse-every-tool-of-a-role-that-is-over-its-budget), [S6](#s6-let-only-the-user-raise-a-budget-or-act-on-the-cause), [AC5](#done-when)

#### D1 — One shared script, thin callers (2026-12-19, PLAN)

- decided: I decided to put every rule in `skills/task/scripts/budget.py` and to make the three harness callers only translate payloads and answers.
- done: Written into [S2](#s2-count-a-role-s-spend-from-each-harness-s-own-records)–[S9](#s9-wire-the-check-into-opencode); no implementation recorded.
- why: the secret output guard already works this way for three harnesses (`harness/opencode/plugin/secret-output-guard/index.js` asks the Python rule).
- rejected: a copy of the rules per harness.
- where: [S2](#s2-count-a-role-s-spend-from-each-harness-s-own-records)–[S9](#s9-wire-the-check-into-opencode)

#### D2 — The Claude plugin finds the script through the linked skill (2026-12-19, PLAN)

- decided: I decided that `plugin/hooks/task-budget.py` looks for `budget.py` in the same places `skill-activation.sh` looks for the router, and allows the call when none exists.
- done: Written into [S7](#s7-wire-the-check-into-claude-code); no implementation recorded.
- why: the plugin is copied into Claude Code's cache with hooks only (`CLAUDE.md` → layout), so it cannot import the skill by a relative path.
- rejected: moving `budget.py` into `plugin/hooks` — the design names `skills/task/scripts/budget.py`, and Antigravity and OpenCode reach the skill directly.
- where: [S7](#s7-wire-the-check-into-claude-code)

#### D3 — How "only the user" is enforced (2026-12-19, PLAN)

- decided: I decided that the raise exists only as `budget.py prompt` reading a hook payload, that the check denies any tool call that runs that path, and that a cause command opens a 10-minute pass limited to task scripts, `agtermctl` and non-edit tools.
- done: Written into [S5](#s5-refuse-every-tool-of-a-role-that-is-over-its-budget), [S6](#s6-let-only-the-user-raise-a-budget-or-act-on-the-cause); no implementation recorded.
- why: the design requires that the model never raises its own budget and that `task fresh` / `task switch --single` still run while stopped.
- rejected: checking the transcript for the typed text — the hook may run before the prompt is written.
- where: [S5](#s5-refuse-every-tool-of-a-role-that-is-over-its-budget), [S6](#s6-let-only-the-user-raise-a-budget-or-act-on-the-cause)

#### D4 — A single session beside a pair uses the writer's budget (2026-12-19, PLAN)

- decided: I decided that a session not recorded as a reviewer in a pair task resolves to `writer`.
- done: Written into [S3](#s3-know-which-task-and-role-every-session-belongs-to); no implementation recorded.
- why: design → "`--single` keeps the writer's".
- where: [S3](#s3-know-which-task-and-role-every-session-belongs-to)

#### D5 — History rules (2026-12-19, PLAN)

- decided: I decided that a past task counts once it has had no update for 24 hours, that groups are harness plus API model, and that a model with no history gets the default of the model with the most history scaled by output price.
- done: Written into [S4](#s4-set-the-first-budget-from-past-tasks-or-the-shipped-default); no implementation recorded.
- why: a running task's partial spend would pull the 90th percentile down; some models (agy Google models) may have no history at build time.
- where: [S4](#s4-set-the-first-budget-from-past-tasks-or-the-shipped-default)

#### D6 — Antigravity input tokens at the full input price (2026-12-19, PLAN)

- decided: I decided to price agy `input_tokens` fully and `cache_read_tokens` at the cache price.
- done: Written into [S2](#s2-count-a-role-s-spend-from-each-harness-s-own-records); no implementation recorded.
- why: the transcript does not say whether `input_tokens` includes the cached part ([M4](#appendix)); this choice can only over-count, never let a task run past its limit.
- where: [S2](#s2-count-a-role-s-spend-from-each-harness-s-own-records)

#### D7 — Ignore OpenCode's own cost field (2026-12-19, PLAN)

- decided: I decided to price OpenCode tokens from the shared table and ignore the server's `cost`.
- done: Written into [S2](#s2-count-a-role-s-spend-from-each-harness-s-own-records); no implementation recorded.
- why: `cost` is 0 on a plan sign-in ([M1](#appendix)), and one table keeps a mixed pair comparable ([U1](#decisions)).
- where: [S2](#s2-count-a-role-s-spend-from-each-harness-s-own-records)

#### D8 — A new `BUDGET:` pair message kind (2026-12-19, PLAN)

- decided: I decided to tell the peer with a `BUDGET:` message that needs no reply and is never held.
- done: Written into [S5](#s5-refuse-every-tool-of-a-role-that-is-over-its-budget), [S10](#s10-show-the-budget-where-the-user-looks-and-teach-the-agents-the-stop); no implementation recorded.
- why: an `FYI:` is held until 5 are batched (`cmd_send`, `FYI_BATCH`), so the peer would not learn of the stop in time.
- rejected: `STOP:` — it means an objection to a change (`pair.md`).
- where: [S5](#s5-refuse-every-tool-of-a-role-that-is-over-its-budget), [S10](#s10-show-the-budget-where-the-user-looks-and-teach-the-agents-the-stop)

#### D9 — Antigravity PreToolUse for every tool (2026-12-19, PLAN)

- decided: I decided to widen the agy PreToolUse matcher to `*`.
- done: Written into [S8](#s8-wire-the-check-into-antigravity); no implementation recorded.
- why: the current matcher covers only shell and file tools (`harness/antigravity/install.sh:187`), so other tools would run past a stop.
- where: [S8](#s8-wire-the-check-into-antigravity)

#### D10 — OpenCode prompt hook instead of `chat.message` (2026-12-19, PLAN)

- decided: I decided to read typed text in OpenCode through the `prompt` session hook and pass the note through the `context` hook.
- done: Written into [S9](#s9-wire-the-check-into-opencode); no implementation recorded.
- why: OpenCode 2 plugins in this repo use `ctx.session.hook("prompt")` for typed text (`pair-opencode-plugin/server.js`) and `context` for system text (`quote-question`).
- where: [S9](#s9-wire-the-check-into-opencode)

#### D11 — No commit steps (2026-12-19, PLAN)

- decided: I decided to leave every commit to the user.
- done: Written into [S11](#s11-prove-the-stop-and-the-raise-in-a-real-session-of-each-harness); no implementation recorded.
- why: `CLAUDE.md` → *Conventions*: "Never commit, push or merge on your own."
- rejected: the per-task commits of the plan-writing skill.
- where: [S11](#s11-prove-the-stop-and-the-raise-in-a-real-session-of-each-harness)

</details>
