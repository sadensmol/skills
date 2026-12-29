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
    beat = "<task-notification>\n<summary>Background command \"autopilot heartbeat\" completed (exit code 0)</summary>"
    out = subprocess.run(["sh", str(HOOK)], input=json.dumps({"transcript_path": str(t), "prompt": beat}),
                         text=True, capture_output=True, env=env).stdout
    check("a heartbeat turn gets the silent rule", "AUTOPILOT HEARTBEAT" in out, True)
    check("a heartbeat turn gets no quote rule", "QUOTE THE QUESTION" in out, False)
    out = subprocess.run(["sh", str(HOOK)], input=json.dumps({"transcript_path": str(t), "prompt": "autopilot heartbeat?"}),
                         text=True, capture_output=True, env=env).stdout
    check("a user message that names it keeps the quote rule", "QUOTE THE QUESTION" in out, True)

    run = subprocess.run(["sh", str(HOOK)], text=True, capture_output=True, env=env,
                         input=json.dumps({"transcript_path": str(t), "prompt": "go", "cwd": "/w/.autopilot-runs/ABC-1"})).stdout
    check("a run worktree gets the run line", "AUTOPILOT RUN: no routing pass" in run, True)
    check("a run worktree gets no router directive", "sadensmol-router" in run.replace("sadensmol-router → Rules", ""), False)
    check("a run worktree keeps the quote rule", "QUOTE THE QUESTION" in run, True)
    rt = next((l.split("read ", 1)[1].split(" once")[0] for l in out.splitlines() if l.startswith("Runtime contract")), None)
    check("the hook names the runtime file", rt is not None, True)
    if rt:
        read = rec(type="assistant", message={"content": [{"type": "tool_use", "name": "Read", "input": {"file_path": rt}}]})
        t.write_text(read + "\n")
        out = subprocess.run(["sh", str(HOOK)], input=json.dumps({"transcript_path": str(t), "prompt": "hi"}),
                             text=True, capture_output=True, env=env).stdout
        check("a read runtime file drops the runtime line", "Runtime contract" in out, False)
        t.write_text(read + "\n" + BOUNDARY + "\n")
        out = subprocess.run(["sh", str(HOOK)], input=json.dumps({"transcript_path": str(t), "prompt": "hi"}),
                             text=True, capture_output=True, env=env).stdout
        check("after compaction the runtime line is back", "Runtime contract" in out, True)

sys.exit(1 if failed else 0)
