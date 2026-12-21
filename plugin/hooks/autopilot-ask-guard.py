#!/usr/bin/env python3
"""PreToolUse guard: an autopilot run never asks the owner through the harness.

Autopilot is fully autonomous (AGENTS.md). Inside an autopilot run worktree (a cwd with a
path part `.autopilot-runs`) the harness question tool (Claude Code `AskUserQuestion`,
OpenCode `question`, Antigravity `ask_question`) and `agtermctl ask|pick` are refused. The
only owner question is `autopilot ask <KEY>` (sadensmol-autopilot → references/run.md →
*Ask the owner*). Outside a run worktree nothing changes.

Modes:
  --pretooluse                    Claude Code hook: JSON payload on stdin, exit 2 with the reason.
  --check --tool T [--cwd D]      Other harnesses: a shell command (if any) on stdin, exit 2.
On any error the guard allows the call: it must never break normal work.
"""
from __future__ import annotations

import json
import os
import re
import sys

RUNS = ".autopilot-runs"
QUESTION_TOOLS = {"AskUserQuestion", "question", "ask_question"}
SHELL_TOOLS = {"Bash", "bash", "shell", "run_command", "background_shell"}
AGTERM_ASK = re.compile(r"\bagtermctl(?:\s+-\S+)*\s+(?:ask|pick)\b")
REASON = ("⛔ guard: Autopilot run: never ask the owner here. Decide yourself (pick the option that "
          "keeps every guard, write it in run/run-log.md, go on). Only a critical business-logic "
          "question goes through `autopilot ask <KEY>`; a fault goes through `autopilot fault <KEY>`.")


def in_run(cwd: str | None) -> bool:
    path = cwd if isinstance(cwd, str) and cwd else os.getcwd()
    return RUNS in os.path.abspath(path).split(os.sep)


def finding(tool: str | None, command: str, cwd: str | None) -> str | None:
    if not in_run(cwd):
        return None
    if tool in QUESTION_TOOLS:
        return REASON
    if tool in SHELL_TOOLS and AGTERM_ASK.search(command or ""):
        return REASON
    return None


def pretooluse_reason(payload: dict) -> str | None:
    """The refusal for a Claude Code PreToolUse payload, or None (pretool-guards.py calls it too)."""
    tool = payload.get("tool_name")
    command = (payload.get("tool_input") or {}).get("command")
    return finding(tool, command if isinstance(command, str) else "", payload.get("cwd"))


def main() -> int:
    try:
        if "--pretooluse" in sys.argv:
            payload = json.load(sys.stdin)
            reason = pretooluse_reason(payload) if isinstance(payload, dict) else None
        else:
            tool = sys.argv[sys.argv.index("--tool") + 1] if "--tool" in sys.argv else None
            cwd = sys.argv[sys.argv.index("--cwd") + 1] if "--cwd" in sys.argv else None
            reason = finding(tool, sys.stdin.read(), cwd)
    except Exception:  # never break normal work
        return 0
    if reason:
        sys.stderr.write(reason + "\n")
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main())
