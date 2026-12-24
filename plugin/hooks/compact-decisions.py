#!/usr/bin/env python3
"""SessionStart hook (matcher "compact"): after a compaction, put the task's user decisions
log back into the context so summaries cannot silently omit them.

It walks up from the session cwd to the first `.task-user-decisions.md` (the worktree base)
and prints it as additional context. No file: prints nothing. Never fails the session.
The OpenCode twin: harness/opencode/plugin/task-decisions/index.js; Antigravity: its hook.py
calls `decisions_context` on the first model call after a CHECKPOINT compaction.

The whole context stays within `max_chars` of task-decisions.json (shared with the twin):
Claude Code replaces an `additionalContext` over 10,000 characters with a file path and a
2,000-character preview, which the model is never told to read. A longer log keeps its newest
entries.
"""

import json
import pathlib
import sys

SIZE_FILE = pathlib.Path(__file__).resolve().parent / "task-decisions.json"
CUT = "…(older entries cut)\n"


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


def decisions_context(cwd: str) -> str | None:
    """The context that restores the decisions log of the task at `cwd`, or None when there is
    no log (the Antigravity hook calls this after a CHECKPOINT compaction)."""
    f = find(pathlib.Path(cwd or "."))
    if not f:
        return None
    text = f.read_text(encoding="utf-8", errors="replace")
    head = (
        f"The context was compacted. These are the user's logged decisions for this task "
        f"({f}). They win over the summary and over PLAN.md; never re-open one:\n\n"
    )
    room = json.loads(SIZE_FILE.read_text(encoding="utf-8"))["max_chars"] - len(head)
    if len(text) > room:
        keep = room - len(CUT)
        text = CUT + (text[-keep:] if keep > 0 else "")
    return head + text


def main() -> None:
    try:
        data = json.load(sys.stdin)
    except (json.JSONDecodeError, OSError, UnicodeError):
        data = {}
    if not isinstance(data, dict):
        return
    cwd = data.get("cwd")
    ctx = decisions_context(cwd if isinstance(cwd, str) else ".")
    if not ctx:
        return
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
