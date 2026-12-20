#!/usr/bin/env python3
"""Checks for skill-loaded.py and the router hook. Run: python3 -I plugin/hooks/skill-loaded.test.py"""
import json
import os
import subprocess
import sys
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
HELPER = HERE / "skill-loaded.py"
HOOK = HERE / "skill-activation.sh"
failed = 0


def rec(**kw) -> str:
    return json.dumps(kw)


def skill_call(name: str, sidechain: bool = False) -> str:
    return rec(type="assistant", isSidechain=sidechain,
               message={"content": [{"type": "tool_use", "name": "Skill", "input": {"skill": name}}]})


BOUNDARY = rec(type="system", subtype="compact_boundary")
REATTACH = rec(type="attachment", attachment={"type": "invoked_skills", "skills": [
    {"name": "acme-router", "path": "userSettings:acme-router", "content": "…"}]})
HOOK_ECHO = rec(type="attachment", attachment={"type": "hook_success", "stdout": "acme-router is NOT loaded"})


def run(lines, *names, transcript=True) -> int:
    with tempfile.TemporaryDirectory() as d:
        t = Path(d) / "t.jsonl"
        if transcript:
            t.write_text("\n".join(lines) + "\n")
        payload = json.dumps({"transcript_path": str(t)})
        return subprocess.run([sys.executable, "-I", str(HELPER), *names], input=payload,
                              text=True, capture_output=True).returncode


def check(label, got, want):
    global failed
    if got == want:
        print(f"ok   {label}")
    else:
        failed += 1
        print(f"FAIL {label}: got {got!r}, want {want!r}")


check("a skill call loads it", run([skill_call("acme-router")], "acme-router"), 0)
check("the colon form counts", run([skill_call("acme:router")], "acme-router", "acme:router"), 0)
check("another skill does not", run([skill_call("acme-task")], "acme-router"), 1)
check("a hook output naming it does not", run([HOOK_ECHO], "acme-router"), 1)
check("a subagent's call does not", run([skill_call("acme-router", sidechain=True)], "acme-router"), 1)
check("a load before compaction is gone", run([skill_call("acme-router"), BOUNDARY], "acme-router"), 1)
check("a re-attach after compaction keeps it", run([skill_call("acme-router"), BOUNDARY, REATTACH], "acme-router"), 0)
check("a load after compaction counts", run([BOUNDARY, skill_call("acme-router")], "acme-router"), 0)
check("no transcript is unknown", run([], "acme-router", transcript=False), 2)
check("no name is unknown", run([skill_call("acme-router")]), 2)

# the hook: a short directive when not loaded, a short reminder when loaded, never the full router
with tempfile.TemporaryDirectory() as d:
    t = Path(d) / "t.jsonl"
    env = dict(os.environ, CLAUDE_PLUGIN_ROOT=str(HERE.parent))
    for lines, want in (([], "is NOT loaded"), ([skill_call("sadensmol-router")], "is loaded in this context")):
        t.write_text("\n".join(lines) + "\n")
        out = subprocess.run(["sh", str(HOOK)], input=json.dumps({"transcript_path": str(t), "prompt": "hi"}),
                             text=True, capture_output=True, env=env).stdout
        check(f"hook says '{want}'", want in out, True)
        check(f"hook output stays small ({len(out)} chars)", len(out) < 2000, True)
        check("hook keeps the quote rule", "QUOTE THE QUESTION" in out, True)

sys.exit(1 if failed else 0)
