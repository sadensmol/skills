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
check("…and by error class", r.get("failed_tool_calls_by_class"), {"exit code 1": 1})
import importlib.util  # noqa: E402
spec = importlib.util.spec_from_file_location("skill_cost", HERE / "skill-cost.py")
sc = importlib.util.module_from_spec(spec)
spec.loader.exec_module(sc)
for text, want in [
    ("PreToolUse:Bash hook error: [python3 \"/r/plugin/hooks/secret-output-guard.py\" --x]: ⛔ guard", "hook refusal: secret-output-guard.py"),
    ("PreToolUse:Bash hook error: TASK BUDGET STOP (writer): used 6%", "hook refusal: task budget"),
    ("### Error\nError: locator timed out", "browser tool error"),
    ("The user doesn't want to proceed with this tool use.", "user rejected the call"),
    ("<tool_use_error>Error: No such tool available: X</tool_use_error>", "unknown tool or skill"),
    ("File does not exist. Note: your current working directory is /x", "file not found"),
    ("MCP error -32602: Invalid input: unknown field parent", "tool input error"),
    ([{"type": "text", "text": "secret-looking text abc123 that matches nothing"}], "other"),
]:
    check(f"class of {str(text)[:40]!r}", sc.error_class(text), want)
check("a previewed hook output counts", r.get("prompt_hooks"), {"count": 1, "chars": 500, "previewed": 1})
sys.exit(1 if failed else 0)
