# Task token budget — design

## Intent

A task must not burn subscription quota without limit. Each task gets a token budget, set
automatically when the task starts. When the task's spend goes over it, the task stops hard:
no agent of the task can run another tool until the user raises the budget or acts on the
cause. The user never sets the first budget; it is calculated, shown with its USD value, and
saved with the task.

## Goals

- Every task (single or pair, any harness) has a budget from its first hook run. **In a pair,
  every session has its own limit (the user's decision):** the writer and the reviewer each
  get a budget for their own harness and model, and each stops on its own.
- The budget is calculated, never asked: the "max reasonable amount" for the harness and
  model that started the task.
- Every display of the budget or the spend shows tokens **and** USD at API prices (the user's
  decision: the USD is the API price of the tokens, not a share of a subscription fee).
- Over budget → hard stop in all three harnesses (Claude Code, OpenCode, Antigravity), for
  every session of the task: writer, reviewer, their subagents and pair threads.
- After the stop the user gets the choice: raise the budget by a percentage of the first
  budget, or act on the cause.

## Non-goals

- Autopilot runs (they never use the task flow).
- Sessions outside a task worktree.
- A soft warning before the limit (not asked for).
- Billing accuracy: the USD is an estimate at public API prices.

## Anti-goals

- A stop the model can skip or lift by itself. The model never raises its own budget.
- A stop that breaks a session that is under budget (a slow or failing check must not block
  work; see *Failure behaviour*).

## Approaches

1. **Hook gate — chosen by the user.** A shared `budget.py` sums the task's spend from each
   harness's own records and compares it with the saved budget. The pre-tool hook of each
   harness refuses every tool call while the task is over budget. Hard, and independent of
   the model.
2. Model self-check at checkpoints (plan step, commit). Rejected: soft, can be skipped, and
   spend between checkpoints is unchecked.
3. External watcher that interrupts or kills the sessions. Rejected: it can cut a session in
   the middle of an edit, and adds a process per task to manage in agterm and in pairs.

## Design

### What a task is, and which sessions belong to it

A task is a worktree base `<root>/.worktrees/<branch>/`. A session belongs to the task when
its working folder is the base or below it. This catches every session of the task without
id tracking: the writer, the reviewer, sessions after `/clear` or `fresh`, subagents and pair
threads.

Spend sources (verified in this environment):

| Harness | Record | Fields |
|---|---|---|
| Claude Code | `~/.claude/projects/<encoded cwd>/<session>.jsonl`, plus the subagent transcripts of the session | `message.usage`: `input_tokens`, `cache_creation_input_tokens`, `cache_read_input_tokens`, `output_tokens`; `message.model` |
| Antigravity (`agy`) | `~/.gemini/antigravity-cli/brain/<conversation>/.system_generated/logs/transcript_full.jsonl` | `input_tokens`, `cache_read_tokens`, `output_tokens` per step |
| OpenCode 2 | the server's sessions (`opencode api`), `directory` and `parent_id` | `tokens_input`, `tokens_output`, `tokens_reasoning`, `tokens_cache_read`, `tokens_cache_write`, `cost`, `model` |

Only records created at or after the task budget's `started` time count.

### The unit: tokens, priced in USD

A pair mixes models of different providers, so one raw token count cannot compare their
spend. **The enforced value is the USD at API prices** (my call; the reason is the mixed
pair). Every display also shows the tokens by class (input, output, cache read, cache write)
so the token amount stays visible.

Prices live in one shared table, `harness/model-prices.json`: per model id, USD per million
tokens for input, output, cache read and cache write, plus the date and the provider page it
was read from. A harness model id with no public API price of its own (an `agy` variant
such as `gemini-4-carbon-high`, an OpenCode plan id) maps in the table to the API model it
runs (`"price_of": "<api model>"`), so the USD is that model's price. *My call: a missing
price must not leave a task unlimited.* A model in neither form is priced at the most
expensive model of its provider in the table, and `task status` names it
(`no price for <model>: priced as <model>`).

### The first budget (never asked)

One budget per role: `single` in a single session, `writer` and `reviewer` in a pair (the
user's decision). A role's spend is the spend of its own sessions: its main session (every
id it had, across `/clear`, `fresh` and restarts), that session's subagents, and for the
reviewer its pair threads. A role stops when its own spend passes its own limit; the other
role goes on.

The record `<base>/.task-budget.json` is created by the first check that runs in the task
(lazy init), so no workspace launcher (`new-task.sh` of any workspace) needs a change. It
holds:

```json
{"version": 1, "roles": {"writer": {"started": "<ISO time>", "harness": "claude",
  "model": "claude-opus-5-5", "sessions": ["<id>"], "initial_usd": 0, "limit_usd": 0,
  "raises": [], "stopped": null}, "reviewer": {"...": "the same keys"}}}
```

Each check gets the session id and harness from its hook. It maps the id to a role (the ids
`.pair/config.json` records, a pair thread's metadata, an OpenCode child session's
`parent_id`, a Claude subagent transcript's parent session) and adds a new id to that role's
`sessions`. A single session uses the role `single`.

A role's `harness` and `model` come from `.pair/config.json` in a pair, else from the
session that runs the check. `task switch --pair` adds the `reviewer` role (the `single` role
becomes the `writer`, with its spend and limit); `--single` keeps the writer's. A stage change
keeps the budgets.

A role's `initial_usd` is the "max reasonable amount" for its harness's model:

1. History first: the task spend of this machine's past task worktrees for the same harness
   and model family, 90th percentile, times 1.5, rounded up to a round number.
2. Fewer than 5 past tasks: the shipped default of the model in `harness/model-prices.json`
   (`default_task_usd`), set by the builder from the same calculation on the author's history
   at build time.

The start line of `task new` and `task status` show it as
`Budget: $<limit> ≈ <tokens> tokens at <model> API prices (spent $<n>, <p>%)`.

### The check and the hard stop

`skills/task/scripts/budget.py check --cwd <dir> --harness <h>`:

- not in a task worktree → allow, silently;
- sums the spend (cached per file by byte offset in `<base>/.task-budget.cache.json`, so a
  call reads only the new lines);
- spend ≤ limit → allow;
- spend > limit → set `stopped` (time and spend), deny with the stop message.

Callers, one per harness:

- **Claude Code:** a `PreToolUse` hook in `plugin/hooks/hooks.json` (it also covers subagents
  and the pair roles, whose settings files keep the plugin hooks).
- **Antigravity:** `harness/antigravity/hook.py`, before-tool, returning `decision: deny`.
- **OpenCode:** a new server plugin `harness/opencode/plugin/task-budget`, `tool.execute.before`,
  which throws the stop message.

While stopped, every tool call is denied, the ask-user tool included: the stop message tells
the agent to show the user the choices below and end its turn.

### The stop message and the choices

```
TASK BUDGET STOP: spent $<n> (<tokens>) of $<limit>. Every tool is blocked.
Show the user these choices and end the turn:
  task budget raise 25%   → new limit $<x>
  task budget raise 50%   → new limit $<y>   (recommended for <model>)
  task budget raise 100%  → new limit $<z>
  or act on the cause: task fresh (restart on a short context), task switch --single
  (drop the reviewer), or stop the task.
```

A raise is a percentage of `initial_usd`, added to the current limit. The recommended step
depends on the model's price tier in the price table: the most expensive tier → 25%, middle →
50%, cheapest → 100%.

### Only the user lifts the stop

A raise applies only from a prompt the user typed: `task budget raise <n>%`. The user-prompt
hook of each harness (Claude Code `UserPromptSubmit`, the agy user-prompt hook, the OpenCode
`chat.message` plugin hook) sees the typed text, runs `budget.py raise`, appends to `raises`
(time, percentage, new limit), clears `stopped`, and tells the agent the new limit. `budget.py
raise` refuses to run from a tool call (the deny already blocks it, and it also checks that it
runs from the hook). The actions on the cause (`task fresh`, `task switch --single`) run as
usual once the user types them: the stop blocks the agent's tools, not the user's commands;
the hook lets that one command through while stopped. They lower the spend from then on, but
not the amount already spent: **the task stays stopped until a raise** (*my call*), and the
stop message says so.

A raise applies to the role of the pane the user types it in. When a role stops, its hook
tells the peer through `pair.py send` (`The <role> hit its budget and is stopped.`); after a
raise, `The <role> budget was raised to $<limit>; it goes on.` *My call: the peer must not
wait for a stopped role without knowing.*

### Failure behaviour

A check that fails (an unreadable record, a missing price, a timeout over 2 s) allows the
call and records the error in `<base>/.task-budget.cache.json`; `task status` shows it. A
broken check never blocks a session that may be under budget.

## Harness parity

Shared: `budget.py`, the price table, the record, the messages. Per harness: the pre-tool
caller and the user-prompt caller listed above. Each harness is verified with its own test,
as the existing guards are (`secret-output-guard` has the same three callers).

## Left to the builder

- Read the current API prices of every model in `MODELS` of `pair.py` and the provider tables,
  from the providers' pricing pages, with the date.
- Compute `default_task_usd` per model from the author's task history.
- The encoding of the cwd in Claude Code's projects folder names, and which subagent
  transcripts belong to a session.
- The OpenCode server call that lists sessions by directory with their tokens.
