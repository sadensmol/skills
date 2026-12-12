#!/usr/bin/env python3
"""SessionStart hook (matcher "compact"): after a compaction, put the task's user decisions
log back into the context. Retro 2026-12-12: 45 of 161 sessions were compacted in one week,
and the user had to repeat decisions that the summary had dropped.

It walks up from the session cwd to the first `.task-user-decisions.md` (the worktree base)
and prints it as additional context. No file: prints nothing. Never fails the session.
The OpenCode twin: harness/opencode/plugin/task-decisions/index.js.
"""
import json
import pathlib
import sys

LIMIT = 12000


def find(start: pathlib.Path):
    for d in [start, *start.parents]:
        f = d / ".task-user-decisions.md"
        if f.is_file():
            return f
    return None


def main() -> None:
    try:
        data = json.load(sys.stdin)
    except Exception:
        data = {}
    f = find(pathlib.Path(data.get("cwd") or "."))
    if not f:
        return
    text = f.read_text(errors="replace")
    if len(text) > LIMIT:
        text = "…(older entries cut)\n" + text[-LIMIT:]
    ctx = (f"The context was compacted. These are the user's logged decisions for this task "
           f"({f}). They win over the summary and over PLAN.md; never re-open one:\n\n{text}")
    print(json.dumps({"hookSpecificOutput": {"hookEventName": "SessionStart", "additionalContext": ctx}}))


if __name__ == "__main__":
    try:
        main()
    except Exception:
        pass
