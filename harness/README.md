# Harness runtime contract

A skill describes *what* to do. How to actually run something in the background, launch a
subagent, ask the user, or isolate work differs per harness, and those differences are
properties of the harness, not of the skill. They are written here once instead of being
restated in every process skill.

Each harness injects its own file the same way it injects the router:

| Harness | Injected by |
| --- | --- |
| Claude Code | the plugin's `UserPromptSubmit` hook, after the router |
| Codex | `harness/codex/router-inject.sh`, the `UserPromptSubmit` hook in `~/.codex/hooks.json`, after the router |
| OpenCode | the `instructions` list in `opencode.json`, beside the router |

So no detection is needed: whichever file is in context is the harness you are in.

## The contract

A skill refers to these capability names. Each harness file answers all of them, or says
the capability is absent.

| Capability | Meaning |
| --- | --- |
| `load-skill` | Bring another skill's instructions into context once, then reuse them while they remain present |
| `ask-user` | Put a short choice or question to the user and wait |
| `track-todos` | Keep a visible, live task list |
| `browser` | Act in the user's authenticated browser through the workspace server the workspace policy names: reuse its tabs, never another browser |
| `run-background-shell` | Start a long-running command, keep working, collect it later |
| `spawn-subagent` | Delegate one unit of work to a fresh context |
| `cheap-subagent` | `spawn-subagent` on the harness's cheapest model that can still run commands and read their output |
| `planner-subagent` | `spawn-subagent` on the harness's planning model, allowed to write the plan file |
| `main-subagent` | `spawn-subagent` on the main session's model (the model of the task stage) at high effort |
| `fan-out` | Run several subagents over independent inputs |
| `background-subagent` | Delegate without blocking, and be told when it finishes |
| `stop-subagent` | Abandon work already started |
| `isolate-work` | Give work its own checkout or session |
| `session-transcript` | Find the full transcript of the current session, or say that only a labelled partial snapshot from context is possible |

## ask-user inside agterm

Inside agterm (`AGTERM_ENABLED=1`), a question longer than 3 lines (with its context) never
goes to the harness's question tool or to chat text. It goes to the agterm ask dialog on
this session. A short question still uses the harness tool. Run the call as a background
shell when the harness has one, and wait for it to exit:

```bash
agtermctl ask "<the question, one line>" \
  --message "<the change: what it is, its size, what it touches>" \
  --choice rec="<option> (Recommended)" --checked rec \
  --choice-subtitle rec="<what happens on this choice>
Suggestion: <how the existing code does it, with the file, and why>" \
  --choice alt="<option>" --choice-subtitle alt="<what happens on this choice>" \
  --other "Type something" --button ok=Answer --button cancel=Cancel \
  --target "$AGTERM_SESSION_ID" --pane-id "$AGTERM_PANE_ID" --timeout 86400 \
  --socket "$AGTERM_SOCKET"
```

- **Title**: the question itself. **`--message`**: a good description of the change, in
  plain sentences. It must be one line: a newline fails with `ask text must not contain
  control characters`. Separate the points with ` · `.
- **Options**: one `--choice` per option, each with a `--choice-subtitle`. A subtitle can
  span lines. It says what happens next, and gives a suggestion: when the existing code
  does it one way or another, say so there, and name the file.
- Put the recommended option first, label it `(Recommended)` and preselect it with
  `--checked`. Use `--multiple` when the choices are not exclusive.
- One dialog per question, one at a time: a session holds one pending ask.
- The answer is one JSON line. `selected` holds the choice id, and `text` the typed
  answer. `escaped` or `cancelled` means no answer: stop and say so in one line.
- `agtermctl ask` missing or failing: use the harness question tool, and say why in one line.

A skill never names a tool. It says "fan out one reviewer per area" or "run plannotator as
a background subagent", and the harness file says what that means here.

`load-skill` is idempotent at the instruction layer. Before loading a skill, check whether
its full instructions are already present in the current conversation context. If they are,
do not invoke the tool or read the file again; apply the existing instructions to the new
request. Reload only when the instructions are absent, such as in a fresh context or after
compaction removed them. The harness may not enforce this mechanically.
