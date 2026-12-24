#!/usr/bin/env python3
"""Claude Code hook of the task token budget: hands each tool call and each typed prompt of
a session to `budget.py` of the linked task skill (sadensmol-task → scripts/budget.py), which
holds every rule.

Modes:
  --pretooluse  PreToolUse: a deny from `budget.py check` becomes a PreToolUse deny.
  --prompt      UserPromptSubmit: the note of `budget.py prompt` (a raise, a cause command)
                becomes additional context; the prompt itself always runs. A headless run
                is sent as `"interactive": false`, so its raise is refused.

The plugin is copied into Claude Code's cache with its hooks only, so `budget.py` is found
where the skills are linked, first found: `$TASK_BUDGET_PY`, the plugin's own repository,
`${CLAUDE_CONFIG_DIR:-~/.claude}/skills/<ns>-task`, `~/.agents/skills/<ns>/task`.
No `budget.py`, a slow one or a broken answer → no output, so the call goes on as usual.
A session that can belong to no task (budget_gate.py) never starts budget.py.
"""
from __future__ import annotations

import importlib.util
import itertools
import json
import os
import subprocess
import sys
from pathlib import Path

TIMEOUT_SECONDS = 3
SCRIPT = Path("scripts") / "budget.py"
# a tool whose name holds one of these writes the file in tool_input.file_path,
# tool_input.path or tool_input.notebook_path (Edit, Write, MultiEdit, NotebookEdit, MCP tools)
WRITE_WORDS = ("write", "edit")
# the first `cwd` of a transcript is in its first lines; a longer search reads tool output
START_LINES = 200


def plugin_root() -> Path:
    return Path(os.environ.get("CLAUDE_PLUGIN_ROOT") or Path(__file__).resolve().parents[1])


def budget_script() -> Path | None:
    override = os.environ.get("TASK_BUDGET_PY")
    if override:
        return Path(override)
    root = plugin_root()
    manifest = root / ".claude-plugin" / "plugin.json"
    try:
        namespace = str(json.loads(manifest.read_text(encoding="utf-8"))["name"])
    except (OSError, ValueError, KeyError, TypeError):
        namespace = ""
    candidates = [root.parent / "skills" / "task" / SCRIPT]
    if namespace:
        config = Path(os.environ.get("CLAUDE_CONFIG_DIR") or Path.home() / ".claude")
        candidates += [config / "skills" / f"{namespace}-task" / SCRIPT,
                       Path.home() / ".agents" / "skills" / namespace / "task" / SCRIPT]
    return next((path for path in candidates if path.is_file()), None)


def may_be_task(request: dict) -> bool:
    """budget_gate.py beside this file decides; without it every session goes to budget.py."""
    spec = importlib.util.spec_from_file_location(
        "budget_gate", Path(__file__).resolve().parent / "budget_gate.py")
    if spec is None or spec.loader is None:
        return True
    gate = importlib.util.module_from_spec(spec)
    try:
        spec.loader.exec_module(gate)
    except OSError:
        return True
    return gate.may_be_task(request)


def ask_budget(command: str, request: dict) -> dict:
    """The answer of `budget.py <command>`, or {} when it is missing, slow or broken, or when
    the session can belong to no task (budget.py then answers allow, or no note)."""
    if not may_be_task(request):
        return {}
    script = budget_script()
    if script is None:
        return {}
    try:
        done = subprocess.run([sys.executable, "-I", str(script), command, "--harness", "claude"],
                              input=json.dumps(request), capture_output=True, text=True,
                              timeout=TIMEOUT_SECONDS, check=False)
        answer = json.loads(done.stdout)
    except (OSError, subprocess.TimeoutExpired, ValueError):
        return {}
    return answer if isinstance(answer, dict) else {}


def start_folder(payload: dict) -> str | None:
    """The folder Claude Code started the session in: the first `cwd` of its transcript. A
    transcript that is missing or empty belongs to a session that has not moved yet, so the
    call's own folder is its start."""
    path = payload.get("transcript_path")
    lines = 0
    try:
        with open(path, encoding="utf-8") as transcript:
            for line in itertools.islice(transcript, START_LINES):
                lines += 1
                try:
                    entry = json.loads(line)
                except ValueError:
                    continue
                cwd = entry.get("cwd") if isinstance(entry, dict) else None
                if isinstance(cwd, str) and cwd:
                    return cwd
    except (OSError, TypeError, ValueError):
        pass
    cwd = payload.get("cwd")
    return cwd if not lines and isinstance(cwd, str) and cwd else None


def session_fields(payload: dict) -> dict:
    """A subagent's call carries its parent's `session_id` and its own `agent_id`."""
    session = payload.get("session_id")
    return {"session": session, "parent": session if payload.get("agent_id") else None,
            "cwd": payload.get("cwd"), "start_cwd": start_folder(payload)}


def pretooluse(payload: dict) -> dict | None:
    tool = payload.get("tool_name")
    tool_input = payload.get("tool_input")
    tool_input = tool_input if isinstance(tool_input, dict) else {}
    command = tool_input.get("command")
    writes = isinstance(tool, str) and any(word in tool.lower() for word in WRITE_WORDS)
    path = (tool_input.get("file_path") or tool_input.get("path")
            or tool_input.get("notebook_path")) if writes else None
    answer = ask_budget("check", {**session_fields(payload), "tool": tool,
                                  "command": command if isinstance(command, str) else None,
                                  "path": path if isinstance(path, str) else None})
    reason = answer.get("reason")
    if answer.get("decision") != "deny" or not isinstance(reason, str):
        return None
    return {"hookSpecificOutput": {"hookEventName": "PreToolUse",
                                   "permissionDecision": "deny",
                                   "permissionDecisionReason": reason}}


def interactive() -> bool:
    """Claude Code marks a headless run (`claude -p`, the SDK) itself, whatever the caller's
    environment says: CLAUDE_CODE_SESSION_ATTENDED 0 and an `sdk-` entrypoint."""
    return (os.environ.get("CLAUDE_CODE_SESSION_ATTENDED") != "0"
            and not os.environ.get("CLAUDE_CODE_ENTRYPOINT", "").startswith("sdk"))


def prompt(payload: dict) -> dict | None:
    answer = ask_budget("prompt", {**session_fields(payload), "prompt": payload.get("prompt"),
                                   "interactive": interactive()})
    context = answer.get("context")
    if not isinstance(context, str) or not context:
        return None
    return {"hookSpecificOutput": {"hookEventName": "UserPromptSubmit",
                                   "additionalContext": context}}


def main() -> int:
    mode = sys.argv[1] if len(sys.argv) > 1 else ""
    try:
        payload = json.loads(sys.stdin.read())
    except ValueError:
        return 0
    if not isinstance(payload, dict) or mode not in ("--pretooluse", "--prompt"):
        return 0
    output = pretooluse(payload) if mode == "--pretooluse" else prompt(payload)
    if output is not None:
        print(json.dumps(output, ensure_ascii=False))
    return 0


if __name__ == "__main__":
    sys.exit(main())
