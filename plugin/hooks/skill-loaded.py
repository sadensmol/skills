#!/usr/bin/env python3
"""Tell a Claude Code hook whether a skill is loaded in the model's current context.

    printf '%s' "$hook_input_json" | python3 -I skill-loaded.py <skill-name> [<skill-name> ...]
    printf '%s' "$hook_input_json" | python3 -I skill-loaded.py --read <file>

Reads `transcript_path` from the hook input on stdin. A skill counts as loaded when, after the
last compaction (a `compact_boundary` record), the main conversation either called the skill
tool for one of the names, or the compaction re-attached it (an `invoked_skills` attachment).
Subagent records (`isSidechain`) do not count: their context is not the main one.
With `--read <file>`, the file counts as loaded when, after the last compaction, the main
conversation read it with the Read tool (the same real path).

Exit 0: loaded. Exit 1: not loaded. Exit 2: unknown (no transcript, unreadable, bad input).
A caller treats 2 like 1 and injects the full directive, so a failure never hides a rule.

The router hooks use it to inject a short reminder instead of a full router on every prompt:
Claude Code shows only a 2 KB preview of a hook output above about 10 KB, so a full router
injected on every prompt cost tokens and still never reached the model whole.
"""

import json
import sys
from pathlib import Path


def names_of(argv: list[str]) -> set[str]:
    out = set()
    for n in argv:
        out.add(n)
        if ":" in n:
            out.add(n.split(":", 1)[1])
    return out


def loaded(lines: list[bytes], names: set[str]) -> bool:
    needles = [n.encode() for n in names]
    for raw in lines:
        if not any(n in raw for n in needles):
            continue
        try:
            rec = json.loads(raw)
        except ValueError:
            continue
        if rec.get("isSidechain"):
            continue
        att = rec.get("attachment")
        if isinstance(att, dict) and att.get("type") == "invoked_skills":
            for s in att.get("skills") or []:
                if isinstance(s, dict) and (s.get("name") in names or str(s.get("path", "")).split(":")[-1] in names):
                    return True
        msg = rec.get("message")
        content = msg.get("content") if isinstance(msg, dict) else None
        if rec.get("type") == "assistant" and isinstance(content, list):
            for c in content:
                if isinstance(c, dict) and c.get("type") == "tool_use" and c.get("name") == "Skill":
                    skill = str((c.get("input") or {}).get("skill", ""))
                    if skill in names or skill.split(":")[-1] in names:
                        return True
    return False


def file_read(lines: list[bytes], target: str) -> bool:
    want = str(Path(target).resolve())
    for raw in lines:
        if b'"Read"' not in raw:
            continue
        try:
            rec = json.loads(raw)
        except ValueError:
            continue
        msg = rec.get("message")
        content = msg.get("content") if isinstance(msg, dict) else None
        if rec.get("isSidechain") or rec.get("type") != "assistant" or not isinstance(content, list):
            continue
        for c in content:
            if isinstance(c, dict) and c.get("type") == "tool_use" and c.get("name") == "Read":
                path = str((c.get("input") or {}).get("file_path", ""))
                if path and str(Path(path).resolve()) == want:
                    return True
    return False


def main() -> int:
    read = sys.argv[2] if len(sys.argv) == 3 and sys.argv[1] == "--read" else None
    names = set() if read else names_of(sys.argv[1:])
    if not names and not read:
        return 2
    try:
        hook = json.loads(sys.stdin.read() or "{}")
        path = Path(hook.get("transcript_path") or "")
        data = path.read_bytes() if path.is_file() else None
    except (ValueError, OSError):
        return 2
    if data is None:
        return 2
    cut = data.rfind(b'"compact_boundary"')
    if cut >= 0:
        cut = data.find(b"\n", cut)
        data = data[cut + 1:] if cut >= 0 else b""
    found = file_read(data.splitlines(), read) if read else loaded(data.splitlines(), names)
    return 0 if found else 1


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Exception:  # a hook helper must never break the prompt
        sys.exit(2)
