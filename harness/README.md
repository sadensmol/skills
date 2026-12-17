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
| Antigravity | `harness/antigravity/hook.py pre-invocation`, a `PreInvocation` hook in `~/.gemini/config/hooks.json`, after the router |

So no detection is needed: whichever file is in context is the harness you are in.

Maintain Claude Code, OpenCode and Antigravity behavior together. Update every runtime implementation and verify each
in the same task. Keep shared instructions shared; use native equivalents for different runtime mechanisms.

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
| `main-subagent` | `spawn-subagent` on the main session's model (the model of the task stage) at the IMPL stage's effort |
| `fan-out` | Run several subagents over independent inputs |
| `background-subagent` | Delegate without blocking, and be told when it finishes |
| `stop-subagent` | Abandon work already started |
| `write-file` | Write a file through the harness's own file operation, not the shell |
| `isolate-work` | Give work its own checkout or session |
| `session-transcript` | Find the full transcript of the current session, or say that only a labelled partial snapshot from context is possible |

## ask-user inside agterm

Inside agterm (`AGTERM_ENABLED=1`), a question longer than 3 lines (with its context) is a
**question page**: a local HTML page that explains the question and takes the answer. It never
goes to the agterm ask dialog (`agtermctl ask`), the harness's question tool or chat text. A
short question still uses the harness tool. So does a guard skip: a hook looks for that call.

The page holds these parts, in this order:

1. **The question**: one sentence, as the title.
2. **What I need from you**: 2 or 3 sentences. What the user decides, and what starts on each
   answer.
3. **What you asked for and what I did**: required when the question is about work that is done
   or planned. A table with one row per request of the user: *You asked* (their words, or the
   ticket's) | *What I did* | *Match* (yes, different, not done yet). The rows that do not match
   come first. Below it, everything the user did not ask for, each with its reason.
4. **How it looks**: a real example, before and after (rows, messages, screens).
5. **The answer**: one button per option, the recommended first, and a text box.

Write for a reader who has not seen the code. Explain each term at its first use. Leave out line
counts, file lists, field numbers and test names. Style it in the plannotator theme
(`sadensmol-review` → `references/plannotator.md` → *Theme*). Look at the page before you ask.

The answer needs no JavaScript. Two forms, because one form must not send `value` twice:

```html
<form data-agterm="session.overlay.submit">
  <button name="value" value="yes">Yes, it matches (recommended)</button>
</form>
<form data-agterm="session.overlay.submit">
  <textarea name="value" required></textarea><button>Send</button>
</form>
```

A page with several items, each with its own answer, needs `--js`: one `type="button"` send
button whose handler joins every item's answer into one string, refuses to send while an item
has no answer, and sends it with `agterm.request('session.overlay.submit', {args: {value}})`.
Never fill a hidden `value` field from a `submit` listener: the bridge reads the form first,
and the page sends an empty answer.

**Test the page before the user sees it (MUST FOLLOW).** Open a copy with a script that, on
load, fills the answers and clicks send, with the same open command and `--block`. The printed
`value` must carry every answer. For a page with several items, also check that one unanswered
item blocks the send. Delete the copies, then open the tested page itself.

Open it from a background shell when the harness has one:

```bash
agtermctl session overlay open --html "$F" --companion --block --target "$AGTERM_SESSION_ID" --socket "$AGTERM_SOCKET"
```

- Then say one line in chat: the question, and that it is on the page under this session.
- The answer is one JSON line: `value` holds it. Exit 2 means that the user closed the page with
  no answer: stop and say so in one line.
- One page per question, one at a time.
- The page cannot open: use the harness question tool, and say why in one line.

A skill never names a tool. It says "fan out one reviewer per area" or "run plannotator as
a background subagent", and the harness file says what that means here.

`load-skill` is idempotent at the instruction layer. Before loading a skill, check whether
its full instructions are already present in the current conversation context. If they are,
do not invoke the tool or read the file again; apply the existing instructions to the new
request. Reload only when the instructions are absent, such as in a fresh context or after
compaction removed them. The harness may not enforce this mechanically.
