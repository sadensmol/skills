#!/usr/bin/env python3
"""End of a turn in a task worktree: tell the user when the task is safe to clean up.

The user's choice (retro 2026-12-19): about 70 "are you done / can I cleanup?" questions
in one week, and the agents rarely sent the notification that finish asks for.

- The last reply has a line `Cleanup: safe` → one `agtermctl notify` per task
  ("<KEY>: cleanup is safe"). A marker file in the worktree base keeps it to one.
- The last reply names a pull request but ends with none of the finish report's closing
  lines (`Cleanup: safe`, `Cleanup: not yet — …`, `Waiting on you: …`) → block the stop
  once and ask for that line (Claude Code and Antigravity; OpenCode cannot continue a turn).

Input (stdin JSON), one of:
  Claude Code Stop:   {"transcript_path", "cwd", "stop_hook_active"}
  Antigravity Stop:   the same keys, from harness/antigravity/hook.py (agy transcript)
  OpenCode idle:      {"opencode_session", "cwd"}  (harness/opencode/plugin/cleanup-notify)

Output: `{"decision": "block", "reason": …}` or nothing. Any error allows the stop: the
hook must never break normal work.
"""
from __future__ import annotations

import json
import os
import re
import subprocess
import sys
from pathlib import Path

SAFE_RE = re.compile(r"^\s*\**Cleanup:\s*safe\b", re.I | re.M)
CLOSING_RE = re.compile(r"^\s*\**(Cleanup:\s*(safe|not yet)|Waiting on you:)", re.I | re.M)
PR_RE = re.compile(r"github\.com/[\w.-]+/[\w.-]+/pull/\d+")
KEY_RE = re.compile(r"^([a-z]+)-(\d+)")
MARKER = ".task-cleanup-notified"
ASK = ("End this report with one line: `Cleanup: safe`, `Cleanup: not yet — <what remains>`, "
       "or `Waiting on you: <action>` (sadensmol-task → references/finish.md, the finish "
       "report). Add only that line.")


def task_base(cwd: str) -> Path | None:
    """The worktree base `<root>/.worktrees/<branch>` that holds cwd, or None."""
    parts = Path(cwd).resolve().parts
    if ".worktrees" not in parts:
        return None
    i = parts.index(".worktrees")
    if i + 1 >= len(parts):
        return None
    return Path(*parts[: i + 2])


def task_key(base: Path) -> str:
    m = KEY_RE.match(base.name)
    return f"{m.group(1).upper()}-{m.group(2)}" if m else base.name


def text_of(content) -> str:
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return "\n".join(b.get("text", "") for b in content
                         if isinstance(b, dict) and b.get("type") == "text")
    return ""


def last_reply_from_transcript(path: str) -> str:
    """The text of the newest assistant reply: Claude Code or Antigravity transcript."""
    try:
        lines = Path(path).read_text(encoding="utf-8").splitlines()
    except (OSError, ValueError):
        return ""
    for raw in reversed(lines):
        try:
            entry = json.loads(raw)
        except ValueError:
            continue
        if not isinstance(entry, dict):
            continue
        if entry.get("type") == "assistant":  # Claude Code
            text = text_of((entry.get("message") or {}).get("content"))
        elif entry.get("type") == "PLANNER_RESPONSE":  # Antigravity
            text = text_of(entry.get("content"))
        elif entry.get("type") in ("user", "USER_INPUT"):
            return ""
        else:
            continue
        if text.strip():
            return text
    return ""


def last_reply_from_opencode(session: str) -> str:
    try:
        out = subprocess.run(["opencode", "api", "GET",
                              f"/api/session/{session}/message?limit=1&type=assistant"],
                             capture_output=True, text=True, timeout=20, check=False).stdout
        data = json.loads(out or "null")
    except (OSError, ValueError, subprocess.TimeoutExpired):
        return ""
    if isinstance(data, dict):
        data = data.get("data", data)
    if isinstance(data, list) and data and isinstance(data[0], dict):
        return text_of(data[0].get("content"))
    return ""


def notify(key: str) -> bool:
    argv = [os.environ.get("AGTERMCTL", "agtermctl"), "notify", f"{key}: cleanup is safe",
            "--title", key]
    if os.environ.get("AGTERM_SESSION_ID"):
        argv += ["--target", os.environ["AGTERM_SESSION_ID"]]
    if os.environ.get("AGTERM_SOCKET"):
        argv += ["--socket", os.environ["AGTERM_SOCKET"]]
    try:
        return subprocess.run(argv, capture_output=True, timeout=10).returncode == 0
    except (OSError, subprocess.TimeoutExpired):
        return False


def main() -> int:
    try:
        payload = json.load(sys.stdin)
    except (ValueError, OSError):
        return 0
    if not isinstance(payload, dict):
        return 0
    base = task_base(str(payload.get("cwd") or os.getcwd()))
    if base is None or not base.is_dir():
        return 0
    if payload.get("opencode_session"):
        reply = last_reply_from_opencode(str(payload["opencode_session"]))
    else:
        reply = last_reply_from_transcript(str(payload.get("transcript_path") or ""))
    if not reply:
        return 0
    if SAFE_RE.search(reply):
        marker = base / MARKER
        if not marker.exists() and notify(task_key(base)):
            marker.write_text("notified\n")
        return 0
    if (PR_RE.search(reply) and not CLOSING_RE.search(reply)
            and not payload.get("stop_hook_active") and not payload.get("opencode_session")):
        print(json.dumps({"decision": "block", "reason": ASK}))
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Exception:  # never break the stop
        sys.exit(0)
