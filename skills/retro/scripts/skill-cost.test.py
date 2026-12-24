#!/usr/bin/env python3
"""Checks for skill-cost.py. Run: python3 -I skills/retro/scripts/skill-cost.test.py"""
import json
import subprocess
import sys
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
failed = 0


def check(label, got, want):
    global failed
    print(("ok   " if got == want else "FAIL ") + label + ("" if got == want else f": got {got!r}, want {want!r}"))
    failed += got != want


def rec(t, **kw):
    return json.dumps({"timestamp": t, "cwd": kw.pop("cwd", "/ws/acme/app"), "sessionId": "s1", **kw})


IN, OUT = "2026-01-07T10:00:00Z", "2026-01-01T10:00:00Z"
body = "Base directory for this skill: /x/skills/acme-task\n\n# Task\n" + "x" * 100
lines = [
    rec(IN, type="user", message={"content": [{"type": "text", "text": body}]}),
    rec(OUT, type="user", message={"content": [{"type": "text", "text": body}]}),
    rec(IN, type="assistant", message={"content": [
        {"type": "tool_use", "id": "t1", "name": "Bash", "input": {"command": "false"}},
        {"type": "tool_use", "id": "t2", "name": "Read", "input": {"file_path": "/r/skills/task/references/plan.md"}},
        {"type": "tool_use", "id": "t3", "name": "Read", "input": {"file_path": "/r/skills/plugin/hooks/x.py"}}]}),
    rec(IN, type="user", message={"content": [{"type": "tool_result", "tool_use_id": "t1", "is_error": True, "content": "Exit code 1"}]}),
    rec(IN, type="attachment", attachment={"type": "hook_success", "hookEvent": "UserPromptSubmit",
                                          "stdout": "y" * 500, "content": "<persisted-output>"}),
]
with tempfile.TemporaryDirectory() as d:
    proj = Path(d) / "p"
    proj.mkdir()
    (proj / "a.jsonl").write_text("\n".join(lines) + "\n")
    # a session of another workspace (a whole session is in or out of scope, by its cwd)
    (proj / "b.jsonl").write_text(rec(IN, cwd="/elsewhere", type="user", message={"content": [
        {"type": "text", "text": body.replace("acme-task", "other")}]}) + "\n")
    out = subprocess.run([sys.executable, "-I", str(HERE / "skill-cost.py"), "--base", "/ws/acme", "--since",
                          "2026-01-05T00:00:00Z", "--until", "2026-01-11T00:00:00Z", "--projects", d, "--json"],
                         capture_output=True, text=True)
    r = json.loads(out.stdout or "{}")
check("one load in the window, of this workspace", r.get("skills", {}).get("acme-task", {}).get("loads"), 1)
check("a load outside the window does not count", len(r.get("skills", {})), 1)
check("a session of another workspace does not count", "other" not in r.get("skills", {}), True)
check("a skill reference read counts", r.get("skill_references"), {"task/references/plan.md": {"reads": 1}})
check("a failed call counts by tool", r.get("failed_tool_calls_by_tool"), {"Bash": 1})
check("…and by the skill loaded last", r.get("failed_tool_calls_by_last_skill"), {"acme-task": 1})
check("a previewed hook output counts", r.get("prompt_hooks"), {"count": 1, "chars": 500, "previewed": 1})
sys.exit(1 if failed else 0)
