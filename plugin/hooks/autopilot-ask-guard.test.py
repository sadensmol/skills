#!/usr/bin/env python3
"""Checks for autopilot-ask-guard.py: in an autopilot run worktree the harness question tool and
`agtermctl ask|pick` are refused; outside one everything is allowed.
Run: python3 -I plugin/hooks/autopilot-ask-guard.test.py"""
import json
import subprocess
import sys
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
GUARD = HERE / "autopilot-ask-guard.py"
FRONT = HERE / "pretool-guards.py"
AGY_HOOK = HERE.parent.parent / "harness" / "antigravity" / "hook.py"
MARK = "Autopilot run: never ask the owner here."

failed = total = 0


def check(label, ok, detail=""):
    global failed, total
    total += 1
    if not ok:
        failed += 1
        print(f"FAIL {label} {detail}")


def run(argv, stdin, cwd):
    r = subprocess.run([sys.executable, "-I", *argv], input=stdin, capture_output=True, text=True, cwd=cwd)
    return r.returncode, r.stdout.strip(), r.stderr.strip()


tmp = Path(tempfile.mkdtemp())
RUN = tmp / "repo" / ".autopilot-runs" / "abc-1"
PLAIN = tmp / "repo" / "work"
(RUN / "service").mkdir(parents=True)
PLAIN.mkdir(parents=True)
(tmp / "x.autopilot-runs").mkdir()

ask = lambda cwd, tool="AskUserQuestion", **i: {"tool_name": tool, "tool_input": i, "cwd": str(cwd)}  # noqa: E731
bash = lambda command, cwd: {"tool_name": "Bash", "tool_input": {"command": command}, "cwd": str(cwd)}  # noqa: E731

REFUSED = [
    ("AskUserQuestion in a run", ask(RUN, questions=[{"question": "pick?"}])),
    ("AskUserQuestion in a run subfolder", ask(RUN / "service")),
    ("OpenCode question in a run", ask(RUN, "question")),
    ("Antigravity ask_question in a run", ask(RUN, "ask_question")),
    ("agtermctl ask in a run", bash("agtermctl ask --text 'which one?'", RUN)),
    ("agtermctl pick in a run", bash("x=$(agtermctl --json pick a b)", RUN)),
]
ALLOWED = [
    ("AskUserQuestion outside a run", ask(PLAIN)),
    ("agtermctl ask outside a run", bash("agtermctl ask --text hi", PLAIN)),
    ("autopilot ask in a run", bash("autopilot ask ABC-1 'which price?'", RUN)),
    ("agtermctl notify in a run", bash("agtermctl notify 'please ask later'", RUN)),
    ("a plain edit in a run", {"tool_name": "Edit", "tool_input": {"file_path": str(RUN / "a.go")}, "cwd": str(RUN)}),
    ("a folder named like a run", ask(tmp / "x.autopilot-runs")),
]

for label, payload in REFUSED:
    code, _, err = run([str(GUARD), "--pretooluse"], json.dumps(payload), str(tmp))
    check(f"{label}: refused", code == 2 and MARK in err and "autopilot ask <KEY>" in err
          and "autopilot fault <KEY>" in err and "run/run-log.md" in err, f"{code} {err[:120]!r}")
for label, payload in ALLOWED:
    code, _, err = run([str(GUARD), "--pretooluse"], json.dumps(payload), str(tmp))
    check(f"{label}: allowed", code == 0 and not err, f"{code} {err[:120]!r}")

# no cwd in the payload: the process cwd decides
code, _, err = run([str(GUARD), "--pretooluse"], json.dumps({"tool_name": "AskUserQuestion", "tool_input": {}}), str(RUN))
check("no payload cwd, process in a run: refused", code == 2 and MARK in err, f"{code}")
code, _, err = run([str(GUARD), "--pretooluse"], json.dumps({"tool_name": "AskUserQuestion", "tool_input": {}}), str(PLAIN))
check("no payload cwd, process outside a run: allowed", code == 0, f"{code}")

# --check: the OpenCode plugin's form (tool name, cwd; a shell command on stdin)
code, _, err = run([str(GUARD), "--check", "--tool", "question", "--cwd", str(RUN)], "", str(tmp))
check("--check question in a run: refused", code == 2 and MARK in err, f"{code}")
code, _, err = run([str(GUARD), "--check", "--tool", "question", "--cwd", str(PLAIN)], "", str(tmp))
check("--check question outside a run: allowed", code == 0, f"{code}")
code, _, err = run([str(GUARD), "--check", "--tool", "shell", "--cwd", str(RUN)], "agtermctl pick a b", str(tmp))
check("--check agtermctl pick in a run: refused", code == 2 and MARK in err, f"{code}")
code, _, err = run([str(GUARD), "--check", "--tool", "shell", "--cwd", str(RUN)], "ls", str(tmp))
check("--check ls in a run: allowed", code == 0, f"{code}")

code, _, err = run([str(GUARD), "--pretooluse"], "not json", str(RUN))
check("a broken payload is allowed", code == 0 and not err, f"{code}")

# the Claude Code front door asks this guard, and its matcher reaches AskUserQuestion
code, _, err = run([str(FRONT)], json.dumps(ask(RUN)), str(tmp))
check("pretool-guards.py refuses AskUserQuestion in a run", code == 2 and MARK in err, f"{code} {err[:120]!r}")
code, _, err = run([str(FRONT)], json.dumps(ask(PLAIN)), str(tmp))
check("pretool-guards.py allows AskUserQuestion outside a run", code == 0 and not err, f"{code} {err[:120]!r}")
matchers = [m.get("matcher", "") for m in json.loads((HERE / "hooks.json").read_text())["hooks"]["PreToolUse"]
            if any("pretool-guards.py" in h.get("command", "") for h in m.get("hooks", []))]
check("hooks.json sends AskUserQuestion to pretool-guards.py", any("AskUserQuestion" in m.split("|") for m in matchers),
      str(matchers))

# the Antigravity hook denies ask_question in a run
agy = lambda cwd: json.dumps({"toolCall": {"name": "ask_question", "args": {}}, "cwd": str(cwd)})  # noqa: E731
code, out, _ = run([str(AGY_HOOK), "pre-tool"], agy(RUN), str(tmp))
try:
    answer = json.loads(out or "{}")
except ValueError:
    answer = {}
check("antigravity hook denies ask_question in a run", answer.get("decision") == "deny" and MARK in answer.get("reason", ""),
      out[:160])
code, out, _ = run([str(AGY_HOOK), "pre-tool"], agy(PLAIN), str(tmp))
check("antigravity hook allows ask_question outside a run", out == "{}", out[:160])

print(f"{total - failed}/{total} passed")
sys.exit(1 if failed else 0)
