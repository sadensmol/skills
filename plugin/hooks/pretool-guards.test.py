#!/usr/bin/env python3
"""Checks for pretool-guards.py: one process gives the verdict of the six separate guard hooks.
The oracle is the guards run the old way, one process each. Run: python3 -I plugin/hooks/pretool-guards.test.py"""
import json
import os
import subprocess
import sys
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
FRONT = HERE / "pretool-guards.py"
SEPARATE = [["secret-scan.py", "--pretooluse"], ["secret-output-guard.py", "--pretooluse"],
            ["test-wrapper-guard.py", "--pretooluse"], ["guard-approval.py"],
            ["autopilot-ask-guard.py", "--pretooluse"], ["gh-scope-guard.py", "--pretooluse"]]
KEY = "AKIA" + "Q" * 16

failed = total = 0


def check(label, ok, detail=""):
    global failed, total
    total += 1
    if not ok:
        failed += 1
        print(f"FAIL {label} {detail}")


def run(argv, payload, cwd):
    r = subprocess.run([sys.executable, "-I", *argv], input=json.dumps(payload), capture_output=True,
                       text=True, cwd=cwd, env={**os.environ, "PATH": os.environ.get("PATH", "")})
    return r.returncode, r.stderr.strip()


tmp = Path(tempfile.mkdtemp())
repo = tmp / "repo"
repo.mkdir()
git = lambda *a: subprocess.run(["git", "-C", str(repo), *a], capture_output=True, check=True)  # noqa: E731
git("init", "-q")
(repo / "conf.txt").write_text(f"key = {KEY}\n")
git("add", "conf.txt")
worktree = tmp / ".worktrees" / "abc-1"
worktree.mkdir(parents=True)
autopilot_run = tmp / ".autopilot-runs" / "abc-1"
autopilot_run.mkdir(parents=True)
asked = tmp / "asked.jsonl"
asked.write_text("\n".join(json.dumps(e) for e in [
    {"type": "user", "message": {"content": "fix it"}},
    {"type": "assistant", "message": {"content": [{"type": "tool_use", "id": "q1", "name": "AskUserQuestion"}]}},
    {"type": "user", "message": {"content": [{"type": "tool_result", "tool_use_id": "q1"}]}}]))

bash = lambda command, cwd=tmp, **extra: {"tool_name": "Bash", "tool_input": {"command": command},  # noqa: E731
                                          "cwd": str(cwd), **extra}
CASES = [
    ("harmless command", bash("ls -la")),
    ("prints secret-bearing config", bash("cat ~/.config/opencode/opencode.json")),
    ("go test in a task worktree", bash("go test ./...", worktree)),
    ("commit with a staged key", bash("git commit -m x", repo)),
    ("commit in a clean folder", bash("git commit -m x")),
    ("write the allow file, no ask", {"tool_name": "Write", "tool_input": {"file_path": str(repo / ".secret-scan-allow")},
                                      "cwd": str(repo)}),
    ("write the allow file after an answer", {"tool_name": "Write", "tool_input": {"file_path": str(repo / ".secret-scan-allow")},
                                              "cwd": str(repo), "transcript_path": str(asked)}),
    ("two guards refuse one command", bash("cat ~/.config/opencode/opencode.json; git commit -m x", repo)),
    ("question in an autopilot run", {"tool_name": "AskUserQuestion", "tool_input": {}, "cwd": str(autopilot_run)}),
    ("question outside an autopilot run", {"tool_name": "AskUserQuestion", "tool_input": {}, "cwd": str(tmp)}),
    ("widened gh login", bash("gh auth refresh -h github.com -s workflow")),
    ("plain edit", {"tool_name": "Edit", "tool_input": {"file_path": str(repo / "conf.txt")}, "cwd": str(repo)}),
]

for label, payload in CASES:
    # the old hooks ran in the session folder; the front door must use the payload's cwd itself
    old = [run([str(HERE / s[0]), *s[1:]], payload, payload["cwd"]) for s in SEPARATE]
    want_code = 2 if any(code == 2 for code, _ in old) else 0
    want = [err for code, err in old if code == 2]
    code, err = run([str(FRONT)], payload, str(HERE))
    check(f"{label}: exit", code == want_code, f"got {code}, want {want_code}")
    check(f"{label}: every refusal", all(w in err for w in want) and (want or not err), f"stderr {err[:120]!r}")
    if label == "two guards refuse one command":
        check(f"{label}: both", len(want) == 2, f"separate refusals {len(want)}")
    if label == "harmless command":
        check(f"{label}: allowed", code == 0 and not err)

code, err = run([str(FRONT)], "not an object", str(HERE))
check("a payload that is no object is allowed", code == 0 and not err, err)

print(f"{total - failed} passed, {failed} failed")
sys.exit(1 if failed else 0)
