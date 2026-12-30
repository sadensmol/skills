#!/usr/bin/env python3
"""PreToolUse guard: in a task worktree, `go test` runs only through run-check.py.

`run-check.py` (sadensmol-task → references/checks.md) writes the full log and a receipt
with the exit code, so a later step can prove that a test passed. The user's choice
(retro 2026-12-19): plain `go test` runs in task worktrees left no receipt, and one
reviewer reported a pass whose output it never read.

A command is refused when it runs `go test` as a command, not in a quoted argument or a
search pattern (not `go test -list`), has no `run-check.py`
in it, and runs in a task worktree: the cwd or a path in the command is under
`.worktrees/<branch>/`. Outside a task worktree nothing changes.

Modes:
  --pretooluse        Claude Code hook: JSON payload on stdin, exit 2 with the reason.
  --check [--cwd D]   Other harnesses: the command on stdin, exit 2 with the reason.
On any error the guard allows the call: it must never break normal work.
"""
from __future__ import annotations

import json
import os
import re
import sys

# `go test` as a command: at the start of the command or after a chain, pipe or `$(`, also
# after `VAR=…`, `env`, `time`, `nice`, `timeout <n>` or `xargs`; never inside a quoted
# argument or a search pattern (retro 2026-12-27: ~28 of 34 refusals were `pgrep -f "go test"`,
# `grep "go test"` and other reads)
GO_TEST = re.compile(r"(?:^|[;&|(\n]|\$\()\s*(?:[A-Za-z_]\w*=\S*\s+)*"
                     r"(?:(?:env|time|nice|xargs|timeout\s+\S+)\s+(?:-\S+\s+)*"
                     r"(?:[A-Za-z_]\w*=\S*\s+)*)*go\s+test\b(?![^;&|\n]*\s-list\b)")
QUOTED = re.compile(r"'[^']*'|\"(?:[^\"\\]|\\.)*\"")
SHELL_C = re.compile(r"\b(?:ba|z)?sh\s+(?:-\w+\s+)*-\w*c\s*$")
WRAPPER = "run-check.py"
WORKTREE = re.compile(r"/\.worktrees/[^/\s'\"]+")
REASON = ("⛔ guard: in a task worktree every local test runs through run-check.py, for its "
          "log and receipt (sadensmol-task → references/checks.md). Run: python3 "
          "<task-skill-dir>/scripts/run-check.py --base <worktree-base> --repo <repo> "
          "--name \"test <suite>\" -- go test …")


def runs_go_test(command: str) -> bool:
    """The command runs `go test` itself: outside quotes, or in the quoted script of a
    `bash -c` / `sh -c`."""
    if GO_TEST.search(QUOTED.sub("Q", command)):
        return True
    for m in QUOTED.finditer(command):
        if SHELL_C.search(command[:m.start()]) and runs_go_test(m.group()[1:-1]):
            return True
    return False


def finding(command: str, cwd: str) -> str | None:
    if not runs_go_test(command) or WRAPPER in command:
        return None
    in_task = bool(WORKTREE.search(os.path.realpath(cwd) + "/")) if cwd else False
    if in_task or WORKTREE.search(command):
        return REASON
    return None


def pretooluse_reason(payload: dict) -> str | None:
    """The refusal for a Claude Code PreToolUse payload, or None (pretool-guards.py calls it too)."""
    if payload.get("tool_name") not in ("Bash", None):
        return None
    return finding(str((payload.get("tool_input") or {}).get("command", "")),
                   str(payload.get("cwd") or os.getcwd()))


def main() -> int:
    try:
        if "--pretooluse" in sys.argv:
            reason = pretooluse_reason(json.load(sys.stdin))
        else:
            command = sys.stdin.read()
            cwd = sys.argv[sys.argv.index("--cwd") + 1] if "--cwd" in sys.argv else os.getcwd()
            reason = finding(command, cwd)
    except Exception:  # never break normal work
        return 0
    if reason:
        sys.stderr.write(reason + "\n")
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main())
