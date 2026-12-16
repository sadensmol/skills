# OpenCode 2.5.1 fixtures (attended path, HTTP API, events, export, plugin hooks)

Recorded on 2026-12-16 with OpenCode 2.5.1 on macOS, against the shared background server and
private `--standalone` servers. Later steps of the v2 port read this file instead of probing again.
The unattended path, the session store and the screens are in
`skills/autopilot/service/tests/testdata/opencode-v2/README.md`.

Sanitized: paths are `/work/tmp/probe` (the probe folder), `/work/user` (home), `/work/scratch`;
`native` provider blobs are `{"redacted": true}`; error `headers` and `body` are `<redacted>`;
agent `system`, `description`, `instructions` and permission path `resource` values are
placeholders; shell commands and output that were not the probe's own are `<command>` / `<output>`;
MCP server names are `browser-a`, `browser-b`, `mcp-c`, `mcp-d` (padded to the original width in
screens); pagination `cursor` values are re-encoded (base64url JSON) with the placeholder path.
Ids, tool names, event names and times are real. Every fixture was scanned, including the decoded
base64 and percent-encoded strings, for local paths, home names, emails and MCP names: no hits.

## Files

| File | What it is |
|---|---|
| `api/session-create.json` | `opencode api session.create` reply: agent `planning`, model Google `gemini-4-hydrogen` variant `high` |
| `api/session-create-openai.json` | Same with model `openai/gpt-6.3-astra` variant `medium` |
| `api/session-prompt.json` | `POST /api/session/<id>/prompt` `{"text":"hello"}` reply: the inbox item |
| `api/session-get.json`, `api/session-list.json` | `GET /api/session/<id>`; `GET /api/session?limit=3&directory=<dir>` |
| `api/session-message-list-subagent.json` | `GET /api/session/<id>/message` of the subagent session (newest first) |
| `api/session-message-list-compacted.json` | The same for a session after two `/compact` runs |
| `api/session-active-busy.json`, `api/session-active-idle.json` | `GET /api/session/active` during and after a turn |
| `api/session-interrupt.json` | `POST /api/session/<id>/interrupt` reply |
| `api/agent-list.json`, `api/agent-get-planning.json` | `GET /api/agent`, `GET /api/agent/planning` |
| `api/info.json` | `GET /api/info` |
| `events/*.sse` | `opencode api GET /api/event` lines, cut to one session (see *Events*) |
| `export/subagent-parent.json`, `export/subagent-child.json` | `opencode session export <id>` of a session with two `subagent` calls, and of its child |
| `hooks/*.json` | Payload shapes from a throwaway server plugin (see *Plugin hooks*) |

## Manual checks

1. **Attended start (C1, C2) — PASSED with a condition.** `opencode api session.create -d
   '{"agent":"planning","location":{"directory":"<dir>"}}'`, then `opencode --auto --session <id>
   --prompt hello` in an agterm pane. The prompt bar shows `Planning auto · <model> <provider> ·
   <variant>` and the prompt is sent (`session.inbox.enqueued`, `session.execution.started`).
   Condition: the TUI must open a location the server already has loaded. With `<dir>` given as a
   symlinked path (macOS temp folder, whose real path starts with `/private`) the TUI loaded the real
   path cold, switched the session to agent `build` ("Switched agent from Planning to Build") and
   the turn failed with `Agent not found: "build"` (`events/agent-not-found.sse`). Pass the
   physical path (`pwd -P`) in `location.directory`. Cause, from the source: a cold location
   answers `GET /api/agent` with `[]`, and the server falls back to `Agent.defaultID` = `build`,
   which the user config disables (`agents.build.disabled`).
2. **Unattended start (C19, C36) — see the autopilot README.** Allow-all overlay and
   `AUTOPILOT_HARNESS` proven; the planned start line with `--prompt` fails the same way as above.
3. **Events, export and screens recorded** — `events/`, `export/`, and `screens/` in the autopilot
   folder. `/compact` typed into the TUI still works in v2 (C25: keep it).
4. **Plugin hook shapes recorded** — `hooks/`.

## OpenAI and Google

The OpenAI account hit its usage limit during the probe (`provider.quota`, HTTP 429
`usage_limit_reached`, `events/turn-failed-quota.sse`). That is an account limit, not a v2 defect.
Every later model turn ran on Google (`google-ai-plan`).

OpenAI, proven without a turn:
- `session.create` with `"model":{"providerID":"openai","id":"gpt-6.3-astra","variant":"medium"}`
  is accepted and stored (`api/session-create-openai.json`; `GET /api/session/<id>` returns the same
  agent and model).
- `GET /api/agent/planning` resolves the agent's OpenAI model and variant from the config.
- `opencode --auto --session <id>` with no prompt opens on it: prompt bar
  `Planning auto · GPT-6.3 Astra OpenAI · medium` (`screens/openai-idle-no-prompt.txt`).
- Not run because of the limit: any completed OpenAI turn.

Google:
1. `session.create` with agent `planning` and `{"providerID":"google-ai-plan","id":"gemini-4-hydrogen","variant":"high"}`,
   then `opencode --auto --session <id> --prompt hello`: the turn runs; the prompt bar shows
   `Planning auto · Gemini 4 Hydrogen Google AI Ultra plan · high`.
2. Variants (`GET /api/model`, `variants[].id`):

   | Model | Variants |
   |---|---|
   | `google-ai-plan/gemini-4-neon` | low, medium, high, xhigh |
   | `google-ai-plan/gemini-4-hydrogen` | low, medium, high, xhigh |
   | `google-ai-plan/gemini-4-carbon` | low, medium, high (no xhigh) |
   | `google-ai-plan/gemini-3.5-flash-lite` | minimal, low, medium, high |
   | `google-ai-plan/gemini-flash-lite-latest` | minimal, low, medium, high |
   | `openai/gpt-6.3-astra`, `gpt-6.2-*`, `gpt-6.1-sol*` | low, medium, high, xhigh, max |
   | `openai/gpt-6.1-terra`, `gpt-6-sol`, `gpt-6-luna`, `gpt-5.6-luna` | none, low, medium, high, xhigh, max |

   A Google variant becomes `generation_config.thinking_level` in the request.
3. `effort:` in agent frontmatter becomes `request.body.effort` on the agent (`GET /api/agent/task-planner`
   → `"request":{"body":{"effort":"medium"}}`). On a Google model it is **ignored**: the turn
   succeeds, and the request body (seen by the `http.request` hook, `hooks/http-request.json`) has
   no `effort` key; its keys are `model, input, stream, store, system_instruction, tools,
   generation_config`. No error.
4. A `subagent` call on Google: `export/subagent-*.json` (parent on `gemini-4-hydrogen` `low`,
   child agent `explore`).
5. Private server with a Google model: yes, the `--standalone` server uses the Google credential
   (turns completed on `gemini-4-hydrogen` and `gemini-3.5-flash-lite`; autopilot README).

## Server calls (`opencode api`)

- `opencode api <operationId> [--param k=v] [-d body]` or `opencode api <METHOD> <path>`.
  `--param` fills path and query parameters only in the operation-id form; in the path form put
  the query in the path (`GET "/api/session?limit=3&directory=<dir>"`). The list also takes
  `parentID=null` (top-level sessions only), `archived=false` and `order=desc` (checked on
  2.5.1; an invalid `parentID` gets HTTP 400). The reply is `{data:[Session.Info], cursor}`. `--param
  location[directory]=…` does not reach the server.
- Location: without one, a request runs in the server process's cwd (the home folder of the
  shared server). Pass `-H "x-opencode-directory:<dir>"` or `?location[directory]=<dir>`.
  `session.create` takes it in the body (`location.directory`).
- Replies wrap the payload in `data` (lists also carry `location`).
- `session.create` body keys: `id, parentID, title, agent, model{providerID,id,variant},
  location{directory}, metadata, permissions`. `id` makes the call idempotent. The reply has no
  `model` key when none was given.
- `POST /api/session/<id>/prompt {"text":…}` returns the inbox item `{id: msg_…, sessionID,
  time.created, type:"user", payload{text}, delivery:"steer"}`.
- `GET /api/session/active` → `{"data":{"<sessionID>":{"type":"running"}}}`; idle sessions are
  absent (`{"data":{}}`).
- `POST /api/session/<id>/interrupt` → `{"interrupted":true}`.
- `GET /api/session/<id>/message` lists **newest first**; `opencode session export` lists oldest
  first. Message `type`s seen: `user`, `assistant`, `synthetic`, `idle` (`outcome`
  succeeded/failed, `error` on failure), `compaction`, `agent-switched`, `model-switched`.
- `opencode session export <id>` → `{info, messages}`; tool calls are items of an assistant
  message's `content` (`type:"tool"`, `name`, `state.input`, `state.metadata`, `time`).
- `POST /api/location/reload` rebuilds every location of the shared server, not one folder, and cancels its
  pending permissions and forms: never call it. The config watcher of a location loads a changed config file in
  about 0.7 s.
- `GET /api/plugin` lists every plugin of the location (about 100 built-ins); a local one reads
  `{"id":…,"source":{"type":"local","path":…},"features":{"server":true},"state":{"status":"active"}}`.
  `opencode plugin list` printed `No plugins found` at the same time.

## Events (`GET /api/event`)

- Stream format: `data: <json>` blocks separated by a blank line, plus `: heartbeat` comment
  lines. The first event is `server.connected` (`events/stream-start.sse`).
- Event JSON: `{id, created, type, location?, data, durable?{aggregateID, seq, version}, metadata?}`;
  the session id is `data.sessionID`.
- A turn: `session.inbox.enqueued` → `session.execution.started` → `session.instructions.updated`
  (first turn) → `session.inbox.delivered` →
  `session.step.started` → `session.step.first-token` → `session.text.*` / `session.reasoning.*` /
  `session.tool.*` → `session.step.ended` → `session.usage.updated` → one of
  `session.execution.succeeded`, `session.execution.failed` (`data.error{type,message}`), or
  `session.execution.interrupted` (`data.reason:"user"`, after `session.step.failed`
  `error.type:"aborted"`). `session.viewed` may follow.
- `session.idle` and `session.status` exist in the schema but were **never emitted** on this
  stream; use the `session.execution.*` events.
- Compaction: `session.compaction.started`, `…delta`, `…ended` inside one execution.
- A subagent child's events carry the child's `sessionID`; the parent wakes with a new
  `session.execution.started` when the child's `<background-result>` notice arrives.
- Events of a `--standalone` server's sessions do not appear on the shared server's stream.

## Subagents (`export/`)

- Call: tool item `name:"subagent"`, `state.input{agent, description, prompt}`, follow-up adds
  `sessionID`; `state.metadata{sessionID, status:"running", truncated}`; the result text says the
  subagent runs in the background.
- Notice: a `synthetic` message, `metadata{source:"subagent", childID, agent:"Explore",
  state:"completed"}`, `text` `<background-result kind="subagent" sessionID="ses_…"
  state="completed" description="…">\n<reply>\n</background-result>`; one notice per round, also
  after a follow-up. Note `metadata.agent` is the display name (`Explore`), not the id.
- The child session has `parentID` (store: `parent_id`).

## Plugin hooks (`hooks/`)

Throwaway plugin: a folder with `server.js` exporting `default {id, setup}`, listed in
`<dir>/.opencode/opencode.json` as `"plugins": ["file://<folder>"]` (a file path is rejected:
"configured plugin path must be a directory"; entry names `server`, `index`, `tui`, `rpc`).
`setup(ctx)` ran for each loaded location (twice here). `ctx` keys and `ctx.session` keys: `hooks/setup.json`.

- `prompt`: `{sessionID, messageID, prompt{text, files, agents, skills}, metadata, delivery}`.
- `context`: `{sessionID, model, system, messages, options, agent, tools}`. `system` is an array
  of `{type:"text", text, cache?, metadata?}`; push `{type:"text", text}` to add text (done in the
  probe, accepted). The instructions part carries `metadata.experimental.instructions`.
  `tools` is a map name → `{description, input}`. `options` keys: `maxTokens`.
- `compaction`: the same keys as `context`; set `result` to skip the model; `result` absent by default.
- `http.request`: `{sessionID, agent, model, kind:"primary", request: Request}`.

Tools the model saw (`context.tools` keys): `main`, `planning`, `task-planner`: edit, execute,
glob, grep, question, read, shell, skill, subagent, webfetch, websearch, write. `explore`: glob,
grep, question, read, shell, webfetch, websearch. `cancel` and `todo` were not in the list
(`cancel` is registered as `opencode.tool.cancel`; how it is reached was not determined in S1).

## Config facts

- `opencode debug config` asks the **shared** server; it does not show an `OPENCODE_CONFIG_CONTENT`
  overlay of the calling shell. `opencode debug config --standalone` does (a document without `path`).
- In the v2 key `agents`, a separate `"variant"` next to `"model"` is **dropped**. Write
  `"model":"openai/gpt-6.3-astra#medium"` or `{"providerID","model","variant"}`. The v1 key `agent`
  with `model` + `variant` is migrated correctly. (The brief's `.opencode/opencode.json` example
  needs this change.)
- The server reads `OPENCODE_DISABLE_CLAUDE_CODE_SKILLS` / `OPENCODE_DISABLE_CLAUDE_CODE`
  (`packages/cli/src/server-process.ts`) to stop loading skills from the Claude Code folder.
