# OpenCode 2.5.1 fixtures (unattended path, session store, screens)

Recorded on 2026-12-16 with OpenCode 2.5.1 on macOS. Sanitized as described in
`skills/task/scripts/testdata/opencode-v2/README.md`, which also holds the HTTP API, event,
export, plugin-hook, OpenAI and Google facts. Paths are `/work/tmp/probe`; ids and times are real.

## Files

| File | What it is |
|---|---|
| `store.sql` | The real v2 DDL of `session_v2`, `session_message`, `session_part` and the rows of 10 probe sessions. `tests.NewOpenCodeV2Store` loads it. |
| `screens/*.txt` | `agtermctl session text` of a v2 TUI pane, trailing spaces removed |

## Manual checks (unattended path)

Start line under test (the brief's "after" line, with a probe prompt instead of `/autopilot run`):

```sh
AUTOPILOT_HARNESS=opencode \
  OPENCODE_CONFIG_CONTENT='{"permissions":[{"action":"*","resource":"*","effect":"allow"}],"agents":{"main":{"model":"google-ai-plan/gemini-4-hydrogen#low"}}}' \
  opencode --standalone --auto --prompt '<prompt>'
```

1. **`--standalone --prompt` on a new session — FAILED (twice).** The TUI created the session with
   agent `build` and model `openai/gpt-6.1-sol` `high` (not the overlay's), and the turn failed
   with `Agent not found: "build"` (`screens/standalone-prompt-agent-not-found.txt`). A
   session pre-created on the shared server and opened with `--standalone --session <id> --prompt`
   failed the same way ("Switched agent from Main to Build"). Cause: a private server starts
   with a cold location; its first `GET /api/agent` returns `[]`
   (`opencode api --standalone GET /api/agent`), and the startup prompt goes out before the agents
   load, so the session falls back to `Agent.defaultID` = `build`, which the user config disables.
   **Working variant:** pre-create the session on the shared server (`session.create` with agent,
   model, location), start `opencode --standalone --auto --session <id>` with **no** `--prompt`,
   then type the prompt into the pane once the prompt bar shows. The turn ran on the session's
   agent and model (`screens/standalone-typed-prompt-done.txt`). S8 must choose a start path on
   this basis.
2. **Allow-all overlay reaches the private server — PASSED.** On the private server with the
   overlay, a `read` of `/etc/shells` (an external directory) completed. The same `read` on the
   shared server without the overlay failed with `permission.rejected` / `Permission denied:
   external_directory` (the user config denies `external_directory` `*`). Both rows are in
   `store.sql` (sessions `ses_d81bb3cc…` and `ses_d81bf197…`). Note: `opencode debug config`
   inside the session shell does **not** show the overlay — it asks the shared server (count of
   `"action": "*"` rules: 0); `opencode debug config --standalone` does.
3. **`AUTOPILOT_HARNESS` in a shell tool call — PASSED.** The `shell` call printed
   `AUTOPILOT_HARNESS=opencode`. The shell environment also had `OPENCODE`,
   `OPENCODE_CONFIG_CONTENT`, `OPENCODE_SESSION_ID`, `OPENCODE_TERMINAL` (no server address).
4. **Closing the pane ends the private server — PASSED (C36).** Process tree: pane →
   `opencode --standalone --auto …` → `opencode serve --stdio --port 0`. After
   `agtermctl session close`, both were gone; `opencode serve --service` (shared) stayed.
5. **Two private servers and the shared one side by side — PASSED.** Two panes ran
   `opencode serve --stdio --port 0` at once next to `opencode serve --service`; both completed a
   turn (Google `gemini-4-hydrogen` and `gemini-3.5-flash-lite`), and `GET /api/session/<id>` on the
   shared server returned both sessions with `outcome: succeeded`: one database.
6. **Google credential on a private server — PASSED** (checks 1, 3 and 5 ran on `google-ai-plan`).

## Session store (`store.sql`)

- Database path: `opencode debug paths` → `db`. Tables `session_v2`, `session_message`,
  `session_part`.
- **Rows written by v2 keep `session_message.data.content` empty (`[]`).** The assistant's parts are
  rows of `session_part`: `(message_id, session_id, ordinal, type, call_id, time_created,
  time_updated, data)`, `type` in `reasoning`, `text`, `tool`; for a tool, `call_id` is the
  call id and `data` is the tool item `{type:"tool", id, name, executed, state{status, input,
  content, metadata | error}, time{created, ran, completed}}`. (Content inside `session_message`
  rows exists only in sessions converted from v1.)
- `session_message.type`: `user`, `assistant`, `synthetic`, `idle`, `compaction`,
  `agent-switched`, `model-switched`; `seq` orders a session's rows.
- `idle` rows: `{outcome: succeeded|failed|interrupted, error?}`. `session_v2.idle_outcome`
  holds the last outcome; `parent_id` links a subagent child; `agent`, `model` (JSON) hold the
  selection.
- Subagent notice: a `synthetic` row, `data.metadata{source:"subagent", childID, agent, state}`,
  `data.text` starts with `<background-result kind="subagent"`. Its `data.description` and the text's
  `description` attribute are the `description` input of the `subagent` call (OpenCode source); the two probe
  calls keep their recorded descriptions `probe pong` and `probe pong two`, as the notices show.
- Tool statuses in the fixture: `shell` completed ×2, `subagent` completed ×2, `read` completed and
  error (`permission.rejected`).
- Probe sessions: `ses_d81bf197…` main + child `ses_d81bf040…` (explore; two subagent rounds),
  `ses_d81be2c7…` task-planner (interrupted turn), `ses_d81bb3cc…` / `ses_d81ba4cb…` private-server
  runs, `ses_d81c1ff6…` OpenAI quota failure, `ses_d81c3446…` and `ses_d81bc09c…` the `build`
  failures, `ses_d81bd8dc…` OpenAI session with no turn, `ses_d81c109c…` two compactions.

## Screens (`screens/`, C24, C25)

| File | State |
|---|---|
| `busy.txt` | Turn running: bottom line starts with `⬝⬝⬝⬝⬝⬝⬝⬝ esc interrupt` |
| `idle.txt` | Idle: empty input, footer `<path>:<branch> … <tokens> (<pct>%)  ctrl+p commands` |
| `draft.txt` | Idle with unsent text `draft line not sent` in the input box |
| `slash-popup.txt` | `/compact` typed: a command list above the input (`/compact  Compact session` first) |
| `compact-queued.txt` | Just after Enter, a session compacted before: the old summary above, a rule `── ◇ Compaction queued ──` |
| `compact-in-progress.txt` | Compaction running: a rule `── ⠼ Compaction ──` and `esc interrupt` (blank lines removed) |
| `compact-done.txt` | Done: `── Compaction · <n> in · <n> out ──` then the summary |
| `openai-idle-no-prompt.txt` | Session opened with no prompt on an OpenAI model |
| `agent-not-found-cold-location.txt` | Attended start on a cold location: `Agent not found: "build"` toast |
| `standalone-prompt-agent-not-found.txt` | Unattended start line with `--prompt` (blank lines removed) |
| `standalone-typed-prompt-done.txt` | Working unattended variant after the typed prompt (blank lines removed) |

Layout: the input box is the `┃` column above the bar `╹▀▀▀…`; its last line is the prompt bar
`<Agent> auto · <Model> <Provider> · <variant>`. Session tabs are the first line, a side panel
(title, context, MCP) is on the right. A draft is cleared with ctrl-U; `/compact` + Enter compacts.

## The caller's provider (P1)

Measured on 2.5.1 with a Google and an OpenAI sign-in; the probe sessions were deleted.

- Detection: the shell of every OpenCode session has `OPENCODE_SESSION_ID`. `opencode api GET
  /api/session/<id>` on the background service returns `{data:{agent, model:{id, providerID, variant}}}`;
  `.data.model.providerID` is the provider (`openai`, `google-ai-plan`). It also answers for a session of a
  private server, because both use one session store; the private server's `OPENCODE_PASSWORD` must not go
  along (`scripts/provider.sh` unsets it). Every one of the 40 most recent sessions in the store had a model, but
  a session made through the API without a model (`POST /api/session` with no `model`, as an OpenAI control room of
  `autopilot opencode` is) stores none: its `GET /api/session/<id>` has no `model` key. Such a session runs on its
  agent's model, else the config's default model; `provider.sh` reads that chain at the session's location
  (`x-opencode-directory`). On a cold location `GET /api/agent` first answers `[]` and `GET /api/model/default` the
  model of the latest session anywhere, while `GET /api/config` is already complete, so the script waits for the
  agent and reads the default model from the config.
- Overlay: `OPENCODE_CONFIG_CONTENT` is a separate config document. Its `agents.<name>.model`
  `provider/model#variant` becomes `{providerID, model, variant}` and wins over the owner's `agent` (v1)
  entry of the same name; its top-level `model` sets the default. `small_model` accepts `#variant`: OpenCode
  turns it into `agents.title.model` `{providerID, model, variant:"low"}`.
- `GET /api/agent` of a private server, owner config vs. owner config + the Google overlay of
  `harness/opencode/provider-models.json` (and the same with the allow-all rule on both sides): every agent of
  the owner's config changes only `model`; `mode`, `hidden`, `description`, the hash of `system` (the prompt)
  and the hash of `permissions` stay. A table agent that the config does not define appears as a new agent:
  `review` became a visible `primary` agent with no prompt. Autopilot sets only `model` and `small_model`; a
  subagent follows the provider of its parent session through the provider-follow plugin.
- Live run (local, Google): `autopilot opencode --provider google-ai-plan --prompt '/<probe command> 5K'` in a
  scratch folder. `provider.sh` inside the run printed `google-ai-plan`. Stored models: the run session
  `main` `{"id":"gemini-4-neon","providerID":"google-ai-plan","variant":"high"}`, its child `runner`
  `{"id":"gemini-3.5-flash-lite","providerID":"google-ai-plan","variant":"low"}`, both `succeeded`.
