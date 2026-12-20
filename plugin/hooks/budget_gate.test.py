#!/usr/bin/env python3
"""Checks for budget_gate.py. Run: python3 -I plugin/hooks/budget_gate.test.py"""
import importlib.util
import json
import os
import subprocess
import sys
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
GATE_PY = HERE / "budget_gate.py"
BUDGET_PY = HERE.parents[1] / "skills" / "task" / "scripts" / "budget.py"

tmp = Path(tempfile.mkdtemp()).resolve()
os.environ["XDG_STATE_HOME"] = str(tmp / "state")
failed = 0
total = 0


def load(name: str, path: Path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


def expect(name: str, got: object, want: object) -> None:
    global failed, total
    total += 1
    if got != want:
        print(f"FAIL {name}: got {got!r}, want {want!r}")
        failed += 1


gate = load("budget_gate", GATE_PY)
budget = load("budget", BUDGET_PY)
expect("same index file as budget.py", gate.index_file(), budget.index_file())

base = tmp / "repo" / ".worktrees" / "feat"
(base / "src").mkdir(parents=True)
plain = tmp / "plain"
plain.mkdir()
link = tmp / "link"
link.symlink_to(base / "src")
index = gate.index_file()
index.parent.mkdir(parents=True)

CASES = [
    # name, index, request, gate answer
    ("no task anywhere", {}, {"session": "s1", "cwd": str(plain), "start_cwd": str(plain)}, False),
    ("started in a worktree", {}, {"session": "s1", "cwd": str(plain), "start_cwd": str(base / "src")}, True),
    ("started through a link", {}, {"session": "s1", "cwd": str(plain), "start_cwd": str(link)}, True),
    ("works in a worktree", {}, {"session": "s1", "cwd": str(base), "start_cwd": str(plain)}, True),
    ("session indexed", {"s1": str(base)}, {"session": "s1", "cwd": str(plain), "start_cwd": None}, True),
    ("parent indexed", {"p1": str(base)}, {"session": "s1", "parent": "p1", "cwd": str(plain)}, True),
    ("forged index entry", {"s1": str(plain)}, {"session": "s1", "cwd": str(plain)}, True),
    ("other session indexed", {"s2": str(base)}, {"session": "s1", "cwd": str(plain)}, False),
    ("no session", {}, {"cwd": str(base), "start_cwd": str(base)}, False),
    ("not an object", {}, ["s1"], False),
]
for name, entries, request, want in CASES:
    index.write_text(json.dumps(entries))
    expect(f"gate: {name}", gate.may_be_task(request), want)
    if isinstance(request, dict) and request.get("session"):
        found = budget.base_for(str(request.get("cwd") or ""), request["session"],
                                request.get("parent"), request.get("start_cwd"))
        expect(f"never hides a task budget.py finds: {name}", found is None or want, True)
index.write_text("not json")
expect("gate: unreadable index", gate.may_be_task({"session": "s1", "cwd": str(plain)}), False)
index.unlink()

stand_in = tmp / "stand-in.py"
stand_in.write_text("import json, sys\nrequest = json.load(sys.stdin)\n"
                    "print(json.dumps({'argv': sys.argv[1:], 'isolated': sys.flags.isolated,"
                    " 'session': request['session']}))\n")


def front_door(command: str, request: object) -> tuple[int, object]:
    done = subprocess.run([sys.executable, "-I", str(GATE_PY), str(stand_in), command,
                           "--harness", "opencode"],
                          input=json.dumps(request), capture_output=True, text=True, timeout=30)
    return done.returncode, json.loads(done.stdout or "null")


expect("cli: no task, check allows", front_door("check", {"session": "s1", "cwd": str(plain)}),
       (0, {"decision": "allow"}))
expect("cli: no task, prompt gives no note",
       front_door("prompt", {"session": "s1", "cwd": str(plain)}), (0, {}))
expect("cli: a task runs the script with its arguments and stdin",
       front_door("check", {"session": "s1", "cwd": str(base)}),
       (0, {"argv": ["check", "--harness", "opencode"], "isolated": 1, "session": "s1"}))

print(f"{total - failed} passed, {failed} failed")
sys.exit(1 if failed else 0)
