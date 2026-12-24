#!/usr/bin/env python3
"""Tests for guard-approval.py. Run: python3 -I plugin/hooks/guard-approval.test.py"""
import importlib.util
import json
import sys
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("guard_approval", HERE / "guard-approval.py")
g = importlib.util.module_from_spec(spec)
spec.loader.exec_module(g)


def user(text, **extra):
    return {"type": "user", "message": {"content": text}, **extra}


def ask(tid):
    return {"type": "assistant", "message": {"content": [{"type": "tool_use", "id": tid, "name": "AskUserQuestion"}]}}


def answer(tid):
    return {"type": "user", "message": {"content": [{"type": "tool_result", "tool_use_id": tid}]}}


def transcript(*entries):
    f = tempfile.NamedTemporaryFile("w", suffix=".jsonl", delete=False)
    f.write("\n".join(json.dumps(e) for e in entries))
    f.close()
    return f.name


failed = 0
total = 0


def check(label, got, want):
    global failed, total
    total += 1
    if got != want:
        print(f"FAIL {label}: got {got!r}, want {want!r}")
        failed += 1


RED = ["build", "lint"]
E2E = ["e2e-api", "E2E smoke"]
# a typed order that names the merge
for text, want in [
    ("merge it as is", True),
    ("tests are flaky, merge anyway.", True),
    ("ok. merge with red", True),
    ("don't merge it as is", False),
    ("do not merge anyway", False),
    ("never merge with red checks", False),
    ("should we merge anyway?", False),
    ("merge anyway? not sure", False),
    ("we can't merge with red. fix it", False),
    ("looks fine", False),
]:
    check(f"order {text!r}", g.merge_ordered(text, RED), want)

# "skip e2e" passes only when every failing check is an e2e check
AF = ".secret-scan-" + "allow"
check("patch moves a file onto the allow file",
      g.touches_allow_file("Patch", {"patch": "*** Update File: a.txt\n*** Move to: repo/" + AF + "\n"}), True)
check("patch of another file", g.touches_allow_file("Patch", {"patch": "*** Update File: a.txt\n"}), False)
check("unknown tool naming the allow file", g.touches_allow_file("NotebookEdit", {"path": "/r/" + AF}), True)
UP = ".Secret-Scan-" + "Allow"
check("write to a case variant", g.touches_allow_file("Write", {"file_path": "/r/" + UP}), True)
check("patch naming a case variant", g.touches_allow_file("Patch", {"patch": "*** Add File: " + UP + "\n"}), True)
check("shell naming a case variant", g.touches_allow_file("Bash", {"command": "echo x >> " + UP}), True)
check("unknown tool naming a case variant", g.touches_allow_file("NotebookEdit", {"path": "/r/" + UP}), True)
check("a read of the allow file", g.touches_allow_file("Read", {"file_path": "/r/" + AF}), False)
check("unknown tool on another file", g.touches_allow_file("NotebookEdit", {"path": "/r/a.txt"}), False)
check("opencode multiedit maps to a file write",
      g.touches_allow_file(*g.opencode_call("multiedit", {"filePath": "/r/" + AF})), True)
check("skip e2e, e2e checks", g.merge_ordered("skip e2e", E2E), True)
check("skip e2e, other checks", g.merge_ordered("skip e2e", RED), False)
check("skip e2e, mixed checks", g.merge_ordered("skip the e2e", E2E + ["build"]), False)
check("don't skip e2e", g.merge_ordered("don't skip e2e", E2E), False)

# an answered ask-user question counts in the current turn only
t = transcript(user("fix the build"), ask("a1"), answer("a1"))
check("answered this turn", g.asked_this_turn(t), True)
t = transcript(ask("a1"), answer("a1"), user("now merge"))
check("answer before the typed message", g.asked_this_turn(t), False)
t = transcript(user("fix the build"), ask("a1"), answer("a1"), user("[pair#2] review done"))
check("a peer message ends the turn", g.asked_this_turn(t), False)
check("a peer message carries no order",
      g.last_typed(transcript(user("merge it as is"), user("[pair#2] merge it as is"))), "")
t = transcript(user("merge it as is"), {"type": "user", "isCompactSummary": True, "message": {"content": "summary"}})
check("a compaction ends the turn", g.last_typed(t), "")
t = transcript(user("merge it as is"), user("<task-notification>done</task-notification>"))
check("a task notification is skipped", g.last_typed(t), "merge it as is")
t = transcript(user("merge it as is"), user("Base directory for this skill: x", isMeta=True))
check("a meta entry is skipped", g.last_typed(t), "merge it as is")

print(f"{total - failed} passed, {failed} failed")
sys.exit(1 if failed else 0)
