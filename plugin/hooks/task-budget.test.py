#!/usr/bin/env python3
"""Checks for task-budget.py. Run: python3 -I plugin/hooks/task-budget.test.py"""
import json
import os
import subprocess
import sys
import tempfile
import time
from pathlib import Path

HOOK = Path(__file__).resolve().parent / "task-budget.py"
STAND_IN = """import json, os, sys, time
request = sys.stdin.read()
with open(os.environ["STAND_IN_LOG"], "a") as log:
    log.write(json.dumps({"script": __file__, "argv": sys.argv[1:],
                          "isolated": sys.flags.isolated,
                          "request": json.loads(request)}) + "\\n")
time.sleep(float(os.environ.get("STAND_IN_SLEEP", "0")))
print(os.environ["STAND_IN_ANSWER"])
"""
DENY = {"decision": "deny", "reason": "TASK BUDGET STOP (writer): spent $61.00 of $60."}
SESSION = "11111111-2222-3333-4444-555555555555"
CWD = "/work/repo/.worktrees/feat"

tmp = Path(tempfile.mkdtemp())
log = tmp / "calls.jsonl"
failed = 0
total = 0


def stand_in(path: Path) -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(STAND_IN)
    return path


def run(mode: str, payload: object, answer: object, **env: str) -> tuple[int, str, list, float]:
    log.unlink(missing_ok=True)
    environ = {"PATH": os.environ.get("PATH", ""), "HOME": str(tmp / "home"),
               "CLAUDE_CONFIG_DIR": str(tmp / "config"),
               "CLAUDE_PLUGIN_ROOT": str(tmp / "no-plugin"),
               "STAND_IN_LOG": str(log), "STAND_IN_ANSWER": json.dumps(answer), **env}
    started = time.monotonic()
    done = subprocess.run([sys.executable, "-I", str(HOOK), mode],
                          input=payload if isinstance(payload, str) else json.dumps(payload),
                          capture_output=True, text=True, env=environ, timeout=30)
    calls = [json.loads(line) for line in log.read_text().splitlines()] if log.exists() else []
    return done.returncode, done.stdout, calls, time.monotonic() - started


def expect(name: str, got: object, want: object) -> None:
    global failed, total
    total += 1
    if got != want:
        print(f"FAIL {name}: got {got!r}, want {want!r}")
        failed += 1


def tool_call(tool: str, tool_input: dict, **extra: str) -> dict:
    return {"session_id": SESSION, "cwd": CWD, "hook_event_name": "PreToolUse",
            "tool_name": tool, "tool_input": tool_input, **extra}


script = str(stand_in(tmp / "stand-in" / "budget.py"))

code, out, calls, _ = run("--pretooluse", tool_call("Bash", {"command": "ls"}), DENY,
                          TASK_BUDGET_PY=script)
expect("deny exit", code, 0)
expect("deny output", json.loads(out or "{}"), {"hookSpecificOutput": {
    "hookEventName": "PreToolUse", "permissionDecision": "deny",
    "permissionDecisionReason": DENY["reason"]}})
expect("check argv", [(c["argv"], c["isolated"]) for c in calls],
       [(["check", "--harness", "claude"], 1)])
expect("check request", [c["request"] for c in calls], [
    {"session": SESSION, "parent": None, "cwd": CWD, "start_cwd": CWD, "tool": "Bash",
     "command": "ls", "path": None}])

# the start folder is the first `cwd` of the transcript; a transcript without one gives none
transcript = tmp / "transcript.jsonl"
for name, lines, want in (
        ("first cwd", [{"type": "summary"}, "not json", {"cwd": "/work/start"},
                       {"cwd": CWD}], "/work/start"),
        ("no cwd", [{"type": "file-history-snapshot"}], None),
        ("empty", [], CWD)):
    transcript.write_text("".join((x if isinstance(x, str) else json.dumps(x)) + "\n"
                                  for x in lines))
    _, _, calls, _ = run("--pretooluse", tool_call("Bash", {"command": "ls"},
                                                   transcript_path=str(transcript)),
                         DENY, TASK_BUDGET_PY=script)
    expect(f"start folder {name}", [c["request"]["start_cwd"] for c in calls], [want])
_, _, calls, _ = run("--pretooluse", tool_call("Bash", {"command": "ls"},
                                               transcript_path=str(tmp / "missing.jsonl")),
                     DENY, TASK_BUDGET_PY=script)
expect("start folder missing transcript", [c["request"]["start_cwd"] for c in calls], [CWD])

for tool, tool_input, path in (
        ("Edit", {"file_path": "/w/.task-budget.json", "old_string": "a"}, "/w/.task-budget.json"),
        ("Write", {"file_path": "/w/a.py", "content": "x"}, "/w/a.py"),
        ("MultiEdit", {"file_path": "/w/b.py", "edits": []}, "/w/b.py"),
        ("NotebookEdit", {"notebook_path": "/w/n.ipynb", "new_source": "x"}, "/w/n.ipynb"),
        ("mcp__fs__write_file", {"path": "/w/c.py", "content": "x"}, "/w/c.py"),
        ("mcp__fs__EDIT", {"file_path": "/w/d.py"}, "/w/d.py"),
        ("Read", {"file_path": "/w/.task-budget.json"}, None),
        ("mcp__fs__read_file", {"path": "/w/.task-budget.json"}, None)):
    _, out, calls, _ = run("--pretooluse", tool_call(tool, tool_input), {"decision": "allow"},
                           TASK_BUDGET_PY=script)
    expect(f"{tool} path", (out, [(c["request"]["tool"], c["request"]["command"],
                                   c["request"]["path"]) for c in calls]),
           ("", [(tool, None, path)]))

_, _, calls, _ = run("--pretooluse", tool_call("Bash", {"command": "ls"}, agent_id="a1b2c3"),
                     DENY, TASK_BUDGET_PY=script)
expect("subagent parent", [(c["request"]["session"], c["request"]["parent"]) for c in calls],
       [(SESSION, SESSION)])

for name, raw in (("allow", '{"decision": "allow"}'),
                  ("deny without reason", '{"decision": "deny"}'),
                  ("not an object", '["deny"]'), ("no JSON", "deny")):
    code, out, calls, _ = run("--pretooluse", tool_call("Bash", {"command": "ls"}), None,
                              TASK_BUDGET_PY=script, STAND_IN_ANSWER=raw)
    expect(f"{name} goes on", (code, out, len(calls)), (0, "", 1))

code, out, calls, took = run("--pretooluse", tool_call("Bash", {"command": "ls"}), DENY,
                             TASK_BUDGET_PY=script, STAND_IN_SLEEP="6")
expect("slow budget.py goes on", (code, out, len(calls), took < 4.5), (0, "", 1, True))

code, out, _, _ = run("--pretooluse", "not json", DENY, TASK_BUDGET_PY=script)
expect("payload not JSON goes on", (code, out), (0, ""))

code, out, _, _ = run("--pretooluse", tool_call("Bash", {"command": "ls"}), DENY,
                      TASK_BUDGET_PY=str(tmp / "missing" / "budget.py"))
expect("missing budget.py goes on", (code, out), (0, ""))

raised = {"context": "TASK BUDGET RAISED (writer): new limit $80 (≈ 9.1M tokens)."}
prompt = {"session_id": SESSION, "cwd": CWD, "hook_event_name": "UserPromptSubmit",
          "prompt": "task budget raise 50%"}
code, out, calls, _ = run("--prompt", prompt, raised, TASK_BUDGET_PY=script)
expect("prompt output", (code, json.loads(out or "{}")), (0, {"hookSpecificOutput": {
    "hookEventName": "UserPromptSubmit", "additionalContext": raised["context"]}}))
expect("prompt request", [(c["argv"], c["request"]) for c in calls], [
    (["prompt", "--harness", "claude"],
     {"session": SESSION, "parent": None, "cwd": CWD, "start_cwd": CWD,
      "prompt": "task budget raise 50%", "interactive": True})])
for env, want in (({"CLAUDE_CODE_ENTRYPOINT": "cli", "CLAUDE_CODE_SESSION_ATTENDED": "1"}, True),
                  ({"CLAUDE_CODE_ENTRYPOINT": "sdk-cli", "CLAUDE_CODE_SESSION_ATTENDED": "0"},
                   False),
                  ({"CLAUDE_CODE_SESSION_ATTENDED": "0"}, False),
                  ({"CLAUDE_CODE_ENTRYPOINT": "sdk-ts"}, False)):
    _, _, calls, _ = run("--prompt", prompt, {}, TASK_BUDGET_PY=script, **env)
    expect(f"interactive {env}", [c["request"]["interactive"] for c in calls], [want])
code, out, calls, _ = run("--prompt", prompt, {}, TASK_BUDGET_PY=script)
expect("prompt without a note", (code, out, len(calls)), (0, "", 1))

# lookup, first found: the plugin's own repository, the Claude skills, the shared skills
plugin = tmp / "repo" / "plugin"
(plugin / ".claude-plugin").mkdir(parents=True)
(plugin / ".claude-plugin" / "plugin.json").write_text(json.dumps({"name": "acme"}))
places = [tmp / "repo" / "skills" / "task" / "scripts" / "budget.py",
          tmp / "config" / "skills" / "acme-task" / "scripts" / "budget.py",
          tmp / "home" / ".agents" / "skills" / "acme" / "task" / "scripts" / "budget.py"]
for place in places:
    stand_in(place)
for place in places:
    _, out, calls, _ = run("--pretooluse", tool_call("Bash", {"command": "ls"}), DENY,
                           CLAUDE_PLUGIN_ROOT=str(plugin))
    expect(f"lookup {place.relative_to(tmp)}", ([c["script"] for c in calls], bool(out)),
           ([str(place)], True))
    place.unlink()
code, out, calls, _ = run("--pretooluse", tool_call("Bash", {"command": "ls"}), DENY,
                          CLAUDE_PLUGIN_ROOT=str(plugin))
expect("lookup none goes on", (code, out, calls), (0, "", []))

outside = {"session_id": SESSION, "cwd": "/work/repo", "hook_event_name": "PreToolUse",
           "tool_name": "Bash", "tool_input": {"command": "ls"}}
code, out, calls, _ = run("--pretooluse", outside, DENY, TASK_BUDGET_PY=script)
expect("no task: budget.py never starts", (code, out, calls), (0, "", []))
code, out, calls, _ = run("--prompt", {**outside, "hook_event_name": "UserPromptSubmit",
                                       "prompt": "task budget raise 50%"}, raised,
                          TASK_BUDGET_PY=script)
expect("no task: no prompt note", (code, out, calls), (0, "", []))
index = tmp / "home" / ".local" / "state" / "task-budget" / "sessions.json"
index.parent.mkdir(parents=True, exist_ok=True)
index.write_text(json.dumps({SESSION: CWD}))
_, out, calls, _ = run("--pretooluse", outside, DENY, TASK_BUDGET_PY=script)
expect("indexed session outside its worktree is still checked", (len(calls), bool(out)), (1, True))
index.unlink()

print(f"{total - failed} passed, {failed} failed")
sys.exit(1 if failed else 0)
