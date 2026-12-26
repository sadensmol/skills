#!/usr/bin/env python3
"""PreToolUse front door: the Bash and file guards in one Python process per tool call.

secret-scan.py, secret-output-guard.py, test-wrapper-guard.py, guard-approval.py,
autopilot-ask-guard.py (the question tool in an autopilot run worktree) and gh-scope-guard.py
(a widened gh OAuth login) each keep
their rule and stay runnable on their own (their tests, the git pre-commit hook, the OpenCode
plugins). This file imports them and asks each `pretooluse_reason(payload)` in turn, so a call
starts one interpreter instead of six. A call that any guard refuses exits 2 with every
refusal on stderr, as the separate hooks did. A guard that is missing or raises allows the
call: no guard may break normal work. The Antigravity hook calls `reasons()` in its own
process.

Usage (Claude Code hook): pretool-guards.py < payload.json
"""
from __future__ import annotations

import importlib.util
import json
import os
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
GUARDS = ("secret-scan", "secret-output-guard", "test-wrapper-guard", "guard-approval", "autopilot-ask-guard",
          "gh-scope-guard")


def load(name: str):
    spec = importlib.util.spec_from_file_location(name.replace("-", "_"), HERE / f"{name}.py")
    if spec is None or spec.loader is None:
        return None
    module = importlib.util.module_from_spec(spec)
    try:
        spec.loader.exec_module(module)
    except (OSError, SyntaxError, ImportError):
        return None
    return module


def reasons(payload: dict, harness: str = "claude-code") -> list[str]:
    """Every refusal of the guards for this payload, in GUARDS order. The guards that run
    git or gh run in the payload's `cwd`, as their own hook processes did."""
    cwd, back = payload.get("cwd"), os.getcwd()
    if isinstance(cwd, str) and os.path.isdir(cwd):
        os.chdir(cwd)
    found = []
    try:
        for name in GUARDS:
            module = load(name)
            if module is None:
                continue
            try:
                reason = (module.pretooluse_reason(payload, harness) if name == "guard-approval"
                          else module.pretooluse_reason(payload))
            except Exception:  # noqa: BLE001 — a broken guard allows the call
                continue
            if reason:
                found.append(reason.strip())
    finally:
        os.chdir(back)
    return found


def refusal(payload: dict, harness: str = "claude-code") -> str | None:
    """The joined refusals for this payload, marked when the same command was refused before
    (guard-repeat.py), or None."""
    found = reasons(payload, harness)
    if not found:
        return None
    text = "\n\n".join(found)
    command = str((payload.get("tool_input") or {}).get("command") or "")
    repeat = load("guard-repeat")
    if repeat is not None and command:
        try:
            text = repeat.note(command, text)
        except Exception:  # noqa: BLE001 — never lose the refusal
            pass
    return text


def main() -> int:
    try:
        payload = json.load(sys.stdin)
    except (json.JSONDecodeError, ValueError):
        return 0
    if not isinstance(payload, dict):
        return 0
    text = refusal(payload)
    if not text:
        return 0
    sys.stderr.write(text + "\n")
    return 2


if __name__ == "__main__":
    sys.exit(main())
