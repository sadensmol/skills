#!/usr/bin/env python3
"""Checks for secret-output-guard.py. Run: python3 -I plugin/hooks/secret-output-guard.test.py"""
import importlib.util
import json
import subprocess
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("guard", HERE / "secret-output-guard.py")
guard = importlib.util.module_from_spec(spec)
spec.loader.exec_module(guard)

REFUSED = [
    "opencode debug config 2>&1 | head -c 600",
    "opencode debug config | grep -vE '(token|secret|key)'",
    "cat ~/.config/opencode/opencode.json",
    "grep -viE '(token|secret)' ~/.config/opencode/opencode.jsonc",
    "head -50 ~/.local/share/opencode/auth.json",
    "cd x && cat opencode.json | grep -v apiKey",
]
ALLOWED = [
    "opencode debug config | python3 -c 'import json,sys;print(sorted(json.load(sys.stdin)))'",
    "jq 'keys' ~/.config/opencode/opencode.json",
    "jq empty opencode.json",
    "grep -c provider opencode.json",
    "sh harness/opencode/install.sh",
    "git diff harness/opencode/install.sh",
    "ls ~/.config/opencode/",
    "echo done",
]
failed = 0
for command in REFUSED:
    if not guard.finding(command):
        print(f"FAIL refused expected: {command}")
        failed += 1
for command in ALLOWED:
    if guard.finding(command):
        print(f"FAIL allowed expected: {command}")
        failed += 1


def run(mode: str, data: str) -> int:
    return subprocess.run([sys.executable, "-I", str(HERE / "secret-output-guard.py"), mode],
                          input=data, capture_output=True, text=True).returncode


checks = [
    (run("--pretooluse", json.dumps({"tool_name": "Bash", "tool_input": {"command": REFUSED[0]}})), 2),
    (run("--pretooluse", json.dumps({"tool_name": "Bash", "tool_input": {"command": ALLOWED[0]}})), 0),
    (run("--pretooluse", json.dumps({"tool_name": "Read", "tool_input": {"file_path": "opencode.json"}})), 0),
    (run("--pretooluse", "not json"), 0),
    (run("--check", REFUSED[2]), 2),
    (run("--check", ALLOWED[1]), 0),
]
for i, (got, want) in enumerate(checks):
    if got != want:
        print(f"FAIL exit check {i}: got {got}, want {want}")
        failed += 1
total = len(REFUSED) + len(ALLOWED) + len(checks)
print(f"{total - failed} passed, {failed} failed")
sys.exit(1 if failed else 0)
