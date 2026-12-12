#!/usr/bin/env python3
"""SessionStart hook (matcher "compact"): after a compaction, put the task's user decisions
log back into the context so summaries cannot silently omit them.

It walks up from the session cwd to the first `.task-user-decisions.md` (the worktree base)
and prints it as additional context. No file: prints nothing. Never fails the session.
The OpenCode twin: harness/opencode/plugin/task-decisions/index.js.
"""

import json
import pathlib
import sys

LIMIT = 12000


def find(start: pathlib.Path) -> pathlib.Path | None:
    start = start.resolve()
    boundary = next(
        (d for d in [start, *start.parents] if d.parent.name == ".worktrees"), None
    )
    for d in [start, *start.parents]:
        f = d / ".task-user-decisions.md"
        if f.is_file():
            return f
        if d == boundary:
            break
    return None


def main() -> None:
    try:
        data = json.load(sys.stdin)
    except (json.JSONDecodeError, OSError, UnicodeError):
        data = {}
    if not isinstance(data, dict):
        return
    cwd = data.get("cwd")
    if not isinstance(cwd, str) or not cwd:
        cwd = "."
    f = find(pathlib.Path(cwd))
    if not f:
        return
    text = f.read_text(encoding="utf-8", errors="replace")
    if len(text) > LIMIT:
        text = "…(older entries cut)\n" + text[-LIMIT:]
    ctx = (
        f"The context was compacted. These are the user's logged decisions for this task "
        f"({f}). They win over the summary and over PLAN.md; never re-open one:\n\n{text}"
    )
    print(
        json.dumps(
            {
                "hookSpecificOutput": {
                    "hookEventName": "SessionStart",
                    "additionalContext": ctx,
                }
            }
        )
    )


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, RuntimeError) as error:
        print(f"cannot restore task decisions: {error}", file=sys.stderr)
