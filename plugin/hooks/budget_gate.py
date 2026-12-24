#!/usr/bin/env python3
"""The cheap first step of the task budget hooks: can this session belong to a task?

`budget.py check` allows, and `budget.py prompt` gives no note, for every session that
belongs to no task (`base_for` in sadensmol-task → scripts/budget.py). Starting budget.py
costs about 100 ms, so the hooks of every harness ask this gate first, in their own process,
and start budget.py only on a yes. The gate answers yes for every session `base_for` can
match, and for some it cannot: its rule is a superset, so no verdict changes.

A session can belong to a task when its session or parent id has an entry in the machine
index (`<state>/task-budget/sessions.json`), or its start folder or its folder is inside a
task worktree base (a folder whose parent is named `.worktrees`).

Use:
  import: `may_be_task(request)` with the request the hooks send to budget.py.
  CLI:    `budget_gate.py <budget-script> <check|prompt> [args …]` with the request on stdin
          (OpenCode, whose plugin runs in node): no task → the default answer, else it runs
          the budget script in this process with the same arguments and stdin.
"""
from __future__ import annotations

import io
import json
import os
import runpy
import sys
from pathlib import Path

DEFAULT_ANSWERS = {"check": {"decision": "allow"}, "prompt": {}}


def index_file() -> Path:
    state = os.environ.get("XDG_STATE_HOME") or Path.home() / ".local" / "state"
    return Path(state) / "task-budget" / "sessions.json"


def in_task_base(folder: object) -> bool:
    if not isinstance(folder, str) or not folder:
        return False
    path = Path(folder).resolve()
    return any(candidate.parent.name == ".worktrees" for candidate in (path, *path.parents))


def indexed(ids: list[str]) -> bool:
    if not ids:
        return False
    try:
        index = json.loads(index_file().read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return False
    return isinstance(index, dict) and any(isinstance(index.get(sid), str) for sid in ids)


def may_be_task(request: object) -> bool:
    if not isinstance(request, dict):
        return False
    session = request.get("session")
    if not isinstance(session, str) or not session:
        return False
    parent = request.get("parent")
    ids = [session] + ([parent] if isinstance(parent, str) and parent else [])
    return (in_task_base(request.get("start_cwd")) or in_task_base(request.get("cwd"))
            or indexed(ids))


def main(argv: list[str]) -> int:
    if len(argv) < 2 or argv[1] not in DEFAULT_ANSWERS:
        print("usage: budget_gate.py <budget-script> <check|prompt> [args …]", file=sys.stderr)
        return 2
    script, command = argv[0], argv[1]
    raw = sys.stdin.read()
    try:
        request = json.loads(raw or "{}")
    except ValueError:
        request = None
    if not may_be_task(request):
        print(json.dumps(DEFAULT_ANSWERS[command]))
        return 0
    sys.argv = [script, *argv[1:]]
    sys.stdin = io.StringIO(raw)
    try:
        runpy.run_path(script, run_name="__main__")
    except SystemExit as done:
        return done.code if isinstance(done.code, int) else 0
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
