#!/usr/bin/env python3
"""Antigravity (`agy`) hook handler for this repository, registered in
`~/.gemini/config/hooks.json` by `harness/antigravity/install.sh`, one handler per event:

    hook.py session-start    SessionStart
    hook.py pre-invocation   PreInvocation (before every model call)
    hook.py pre-tool         PreToolUse
    hook.py post-tool        PostToolUse
    hook.py stop             Stop

What they do, the same jobs the Claude Code plugin and the pair settings do there:

- router: at the start of each user turn (invocationNum 0), inject the full router, this
  harness's runtime file and the quote rule, once per conversation segment (until the next
  CHECKPOINT compaction); a later turn gets a one-line reminder and the quote rule (the
  plugin's skill-activation.sh does the same through a router skill load);
- secret scan: deny a `git commit` with a staged finding (secret-scan.py --pretooluse);
- secret output: deny a command that prints secret-bearing config (secret-output-guard.py);
- session file: when the launcher set AGY_SESSION_FILE, keep the main conversation id in
  it, because `agy` cannot be started with a chosen id;
- pair mode: when PAIR_BASE and PAIR_ROLE are set, run `pair.py user-prompt | guard |
  edit-guard | session-start` with the Claude Code payload they read, and turn their
  answer into the `agy` one;
- autopilot: run the plugin's autopilot-inbox-guard.py and autopilot-skill-sync.sh.

The contract differs from Claude Code: `agy` sends camelCase JSON on stdin, runs the
handler in the folder of `hooks.json` (the session folder is the payload's `cwd`), names
the file tools `write_file` / `edit_file` here, and parses stdout strictly. So every path
prints exactly one valid JSON object, never an unknown key, and a failure prints `{}`: a
broken hook must not block the session. PostToolUse cannot add context in `agy`, so a
note for the agent waits in a small file and goes out with the next model call.

Nothing here is machine- or workspace-specific: the repository comes from this file's
own location and the namespace from the marketplace manifest.
"""

import json
import os
import re
import subprocess
import sys
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
REPO = HERE.parent.parent
RUNTIME = HERE / "antigravity.md"
# AGY_HOOK_PAIR_PY points the tests at a stand-in
PAIR_PY = Path(os.environ.get("AGY_HOOK_PAIR_PY") or REPO / "skills" / "task" / "scripts" / "pair.py")
PLUGIN_HOOKS = REPO / "plugin" / "hooks"
FRESH = re.compile(r"^[A-Za-z ]+: your context was cleared on purpose")
COMMIT = re.compile(r"\bgit(\s+-[Cc]\s+\S+)*\s+commit\b")
# the hook payload names (checked on agy 1.5.32), and the names the model sees, in case they reach a hook
FILE_TOOLS = {"write_file": "Write", "edit_file": "Edit", "write_to_file": "Write",
              "replace_file_content": "Edit", "multi_replace_file_content": "Edit"}
QUOTE_RULE = (
    "QUOTE THE QUESTION (HARD RULE, instructions/AGENTS.md): start your chat reply with a quote "
    'of the user message it answers: > <their words, verbatim; shorten a long one with "…">.'
)
TIMEOUT = 20


def namespace() -> str:
    try:
        return json.loads((REPO / ".claude-plugin" / "marketplace.json").read_text())["name"]
    except (OSError, ValueError, KeyError):
        return "sadensmol"


# ----------------------------------------------------------------- router ----

def router_file(ns: str) -> Path | None:
    for candidate in (
        REPO / "skills" / "router" / "SKILL.md",
        Path.home() / ".agents" / "skills" / ns / "router" / "SKILL.md",
    ):
        if candidate.is_file():
            return candidate
    return None


def runtime_block() -> str:
    if not RUNTIME.is_file():
        return ""
    return (
        "\n--- Runtime contract for this harness (how to background, spawn, ask, isolate) ---\n\n"
        + RUNTIME.read_text()
    )


def router_text(prompt: str) -> str:
    ns = namespace()
    if FRESH.match(prompt or ""):
        return (
            "TASK FRESH START: no routing pass for this prompt (sadensmol-router → Rules → Task fresh "
            "start). Load only the skills this prompt names, and any other skill only when a step of "
            "its work needs it.\n" + runtime_block() + "\n" + QUOTE_RULE
        )
    router = router_file(ns)
    parts = [
        '<SKILL_ACTIVATION_REQUIRED priority="override-default-behavior">\n',
        f"EXTREMELY IMPORTANT: The {ns}-router rules are reproduced IN FULL below and are therefore "
        "ALWAYS in context. Evaluate them against the current cwd and prompt NOW, and load (read the "
        "SKILL.md from the skill list) EVERY downstream skill they name that is not already loaded — "
        "BEFORE reading files, editing, running tools, or answering. A different router having run is "
        "NOT this router having run; never assume routing is already handled or was cached.\n",
    ]
    if router:
        parts.append(f"(`references/…` paths below are relative to {router.resolve().parent})\n")
        parts.append(router.read_text())
    else:
        parts.append(
            f"router SKILL.md not found in any install location — load `{ns}-router` from the skill "
            "list now if it is not already loaded."
        )
    parts.append(runtime_block())
    parts.append("\n</SKILL_ACTIVATION_REQUIRED>\n")
    parts.append(QUOTE_RULE)
    return "\n".join(parts)


ROUTER_MARK = "-router rules are reproduced IN FULL"


def router_in_context(p: dict) -> bool:
    """The full router is in the conversation since its last compaction.

    agy keeps the injected router as a SYSTEM_MESSAGE step of the transcript and marks a
    compaction with a CHECKPOINT step. So the router (and the runtime file injected with it)
    is still in context when a SYSTEM_MESSAGE carrying it follows the last CHECKPOINT. Then a
    turn needs only a reminder: a full copy on every turn cost ~27 KB each time. No transcript,
    or an unreadable one, counts as not in context, so a failure never hides the rules."""
    mark = namespace() + ROUTER_MARK
    seen = False
    try:
        with open(p.get("transcriptPath") or "", encoding="utf-8") as fh:
            for line in fh:
                if '"CHECKPOINT"' in line and json.loads(line).get("type") == "CHECKPOINT":
                    seen = False
                elif mark in line and '"SYSTEM_MESSAGE"' in line:
                    seen = json.loads(line).get("type") == "SYSTEM_MESSAGE" or seen
    except (OSError, ValueError):
        return False
    return seen


def router_reminder() -> str:
    ns = namespace()
    return (
        f"ROUTER: the {ns}-router rules and this harness's runtime file were injected in full earlier "
        "in this conversation, after its last compaction. Before you act on this prompt, apply the "
        "router's ALWAYS-ON rules (worktree confinement, scratch dir, companion page, browser gate, "
        "Docker credentials, planning model) and its Re-route on drift rules: load every skill they "
        "name that is not loaded yet.\n" + QUOTE_RULE
    )


# ------------------------------------------------------------------ state ----

def is_main(p: dict) -> bool:
    """A subagent has its own conversation id under the root one."""
    root = p.get("rootConversationId")
    return not root or root == p.get("conversationId")


def session_file() -> Path | None:
    value = os.environ.get("AGY_SESSION_FILE")
    return Path(value) if value else None


def remember_session(p: dict) -> str | None:
    """Write the main conversation id to AGY_SESSION_FILE; return the id it held before."""
    f, conv = session_file(), p.get("conversationId")
    if not f or not conv or not is_main(p):
        return None
    try:
        old = f.read_text().strip()
    except OSError:
        old = ""
    if old != conv:
        f.parent.mkdir(parents=True, exist_ok=True)
        tmp = f.with_name(f.name + ".tmp")
        tmp.write_text(conv + "\n")
        os.replace(tmp, f)
    return old


def notes_file(p: dict) -> Path:
    d = Path(tempfile.gettempdir()) / f"{namespace()}-agy-notes-{os.getuid()}"
    d.mkdir(mode=0o700, exist_ok=True)
    return d / re.sub(r"[^A-Za-z0-9_-]", "_", str(p.get("conversationId") or "none"))


def keep_note(p: dict, text: str) -> None:
    if not text:
        return
    f = notes_file(p)
    with f.open("a") as fh:
        fh.write(text.rstrip() + "\n\n")


def take_notes(p: dict) -> str:
    f = notes_file(p)
    try:
        text = f.read_text().strip()
        f.unlink()
    except OSError:
        return ""
    return text


def last_user_step(p: dict) -> int | None:
    """The step index of the newest USER_INPUT in the conversation's transcript."""
    last = None
    try:
        with open(p.get("transcriptPath") or "", encoding="utf-8") as fh:
            for line in fh:
                if '"USER_INPUT"' not in line:
                    continue
                step = json.loads(line)
                if step.get("type") == "USER_INPUT" and isinstance(step.get("step_index"), int):
                    last = step["step_index"]
    except (OSError, ValueError):
        return None
    return last


def new_user_turn(p: dict) -> bool:
    """A turn that starts with a user input, not a wake-up after a background task.

    agy starts a new turn (invocationNum 0, the old lastUserInput) when a background
    command or subagent finishes; that turn adds no USER_INPUT step to the transcript, which
    agy writes before this hook runs. So a turn is the user's when its newest USER_INPUT is
    one this hook has not handled yet."""
    step = last_user_step(p)
    if step is None:
        return True
    f = notes_file(p).with_suffix(".user")
    try:
        if f.read_text().strip() == str(step):
            return False
    except OSError:
        pass
    f.write_text(f"{step}\n")
    return True


# ------------------------------------------------------- claude adapters ----

def claude_payload(p: dict, event: str, **extra) -> dict:
    out = {"session_id": p.get("conversationId"), "cwd": p.get("cwd"), "hook_event_name": event,
           "transcript_path": p.get("transcriptPath") or ""}
    if not is_main(p):
        out["agent_id"] = p.get("conversationId")
    out.update(extra)
    return out


def tool_payload(p: dict) -> dict:
    call = p.get("toolCall") or {}
    name, args = call.get("name", ""), call.get("args") or {}
    if name == "run_command":
        return {"tool_name": "Bash", "tool_input": {"command": args.get("CommandLine", "")}}
    if name in FILE_TOOLS:
        return {"tool_name": FILE_TOOLS[name], "tool_input": {"file_path": args.get("Path") or args.get("TargetFile", "")}}
    return {"tool_name": name, "tool_input": args}


def run_hook(cmd: list, payload: dict, cwd: str | None) -> tuple[int, str, str]:
    try:
        r = subprocess.run(cmd, input=json.dumps(payload), capture_output=True, text=True,
                           cwd=cwd if cwd and os.path.isdir(cwd) else None, timeout=TIMEOUT)
    except (OSError, subprocess.SubprocessError):
        return 0, "", ""
    return r.returncode, r.stdout, r.stderr


def context_of(out: str) -> str:
    """The model-visible text of a Claude Code hook answer: plain text or additionalContext."""
    out = out.strip()
    if not out:
        return ""
    try:
        data = json.loads(out)
    except ValueError:
        return out
    if isinstance(data, dict):
        return str((data.get("hookSpecificOutput") or {}).get("additionalContext") or "")
    return ""


def block_of(code: int, out: str, err: str) -> str:
    """The reason of a Claude Code block (decision block, permission deny or exit 2), or ''."""
    try:
        data = json.loads(out.strip() or "{}")
    except ValueError:
        data = {}
    if isinstance(data, dict):
        if data.get("decision") == "block":
            return str(data.get("reason") or "blocked")
        spec = data.get("hookSpecificOutput") or {}
        if spec.get("permissionDecision") == "deny":
            return str(spec.get("permissionDecisionReason") or "denied")
    if code == 2:
        return err.strip() or "blocked"
    return ""


def pair_env() -> tuple[str, str] | None:
    base, role = os.environ.get("PAIR_BASE"), os.environ.get("PAIR_ROLE")
    if base and role in ("writer", "reviewer") and PAIR_PY.is_file():
        return base, role
    return None


def pair(cmd: str, payload: dict, cwd: str | None) -> tuple[int, str, str]:
    base, role = pair_env()
    return run_hook([sys.executable, "-I", str(PAIR_PY), cmd, "--base", base, "--role", role], payload, cwd)


def inbox_guard(payload: dict, cwd: str | None) -> tuple[int, str, str]:
    script = PLUGIN_HOOKS / "autopilot-inbox-guard.py"
    if not script.is_file() or not os.environ.get("AGTERM_SESSION_ID"):
        return 0, "", ""
    return run_hook([sys.executable, "-I", str(script)], payload, cwd)


# --------------------------------------------------------------- handlers ----

def inject(*texts: str) -> dict:
    text = "\n\n".join(t for t in texts if t)
    return {"injectSteps": [{"systemMessage": {"systemMessage": text}}]} if text else {}


def on_session_start(p: dict) -> dict:
    old = remember_session(p)
    texts = []
    # a new conversation in a running pair pane is a /clear: the Claude Code matcher "clear"
    if pair_env() and is_main(p) and old:
        _, out, _ = pair("session-start", claude_payload(p, "SessionStart", source="clear"), p.get("cwd"))
        texts.append(context_of(out))
    return inject(*texts)


def on_pre_invocation(p: dict) -> dict:
    remember_session(p)
    texts, cwd = [], p.get("cwd")
    if p.get("invocationNum", 0) == 0 and is_main(p) and new_user_turn(p):
        prompt = p.get("lastUserInput") or ""
        texts.append(router_reminder() if not FRESH.match(prompt) and router_in_context(p) else router_text(prompt))
        payload = claude_payload(p, "UserPromptSubmit", prompt=prompt)
        if pair_env():
            texts.append(context_of(pair("user-prompt", payload, cwd)[1]))
        texts.append(context_of(inbox_guard(payload, cwd)[1]))
    texts.append(take_notes(p))
    return inject(*texts)


def on_pre_tool(p: dict) -> dict:
    call = p.get("toolCall") or {}
    name, cwd = call.get("name"), p.get("cwd")
    if name == "run_command":
        guard = PLUGIN_HOOKS / "secret-output-guard.py"
        if guard.is_file():
            command = (call.get("args") or {}).get("CommandLine", "")
            code, out, err = run_hook([sys.executable, "-I", str(guard), "--pretooluse"],
                                      {"tool_name": "Bash", "tool_input": {"command": command}}, cwd)
            if code == 2:
                return {"decision": "deny", "reason": (err or out).strip()}
        wrapper = PLUGIN_HOOKS / "test-wrapper-guard.py"
        if wrapper.is_file():
            command = (call.get("args") or {}).get("CommandLine", "")
            code, out, err = run_hook([sys.executable, "-I", str(wrapper), "--pretooluse"],
                                      {"tool_name": "Bash", "tool_input": {"command": command},
                                       "cwd": cwd or ""}, cwd)
            if code == 2:
                return {"decision": "deny", "reason": (err or out).strip()}
    if name == "run_command" and COMMIT.search((call.get("args") or {}).get("CommandLine", "")):
        scanner = PLUGIN_HOOKS / "secret-scan.py"
        if scanner.is_file():
            code, out, err = run_hook([sys.executable, "-I", str(scanner), "--pretooluse"],
                                      tool_payload(p), cwd)
            if code == 2:
                return {"decision": "deny", "reason": (err or out).strip() or "secret scan found a possible secret"}
    env = pair_env()
    if env and env[1] == "writer" and name in FILE_TOOLS:
        reason = block_of(*pair("edit-guard", claude_payload(p, "PreToolUse", **tool_payload(p)), cwd))
        if reason:
            return {"decision": "deny", "reason": reason}
    return {}


def on_post_tool(p: dict) -> dict:
    cwd = p.get("cwd")
    payload = claude_payload(p, "PostToolUse", **tool_payload(p))
    if pair_env():
        keep_note(p, context_of(pair("guard", payload, cwd)[1]))
    if is_main(p):
        keep_note(p, context_of(inbox_guard(payload, cwd)[1]))
    return {}


def on_stop(p: dict) -> dict:
    if not is_main(p):
        return {}
    cwd = p.get("cwd")
    payload = claude_payload(p, "Stop", stop_hook_active=bool(p.get("continuationActive")))
    reasons = []
    if pair_env():
        reasons.append(block_of(*pair("guard", payload, cwd)))
    reasons.append(block_of(*inbox_guard(payload, cwd)))
    cleanup = PLUGIN_HOOKS / "cleanup-notify.py"
    if cleanup.is_file():
        reasons.append(block_of(*run_hook([sys.executable, "-I", str(cleanup)], payload, cwd)))
    sync = PLUGIN_HOOKS / "autopilot-skill-sync.sh"
    if sync.is_file():
        run_hook(["bash", str(sync)], payload, cwd)
    reasons = [r for r in reasons if r]
    if reasons and not p.get("continuationActive"):
        return {"decision": "continue", "reason": "\n\n".join(reasons)}
    return {}


HANDLERS = {
    "session-start": on_session_start,
    "pre-invocation": on_pre_invocation,
    "pre-tool": on_pre_tool,
    "post-tool": on_post_tool,
    "stop": on_stop,
}


def main() -> int:
    mode = sys.argv[1] if len(sys.argv) > 1 else ""
    try:
        payload = json.load(sys.stdin)
        if not isinstance(payload, dict):
            payload = {}
    except (ValueError, OSError):
        payload = {}
    try:
        out = HANDLERS.get(mode, lambda _p: {})(payload)
    except Exception:  # a hook must never break the session
        out = {}
    sys.stdout.write(json.dumps(out))
    return 0


if __name__ == "__main__":
    sys.exit(main())
