#!/usr/bin/env python3
"""Checks for autopilot-inbox-guard.py. Run: python3 -I plugin/hooks/autopilot-inbox-guard.test.py"""
import json
import os
import subprocess
import sys
import tempfile
import time
from pathlib import Path

HOOK = Path(__file__).resolve().parent / "autopilot-inbox-guard.py"
SESSION = "S1"

tmp = Path(tempfile.mkdtemp()).resolve()
bin_dir = tmp / "bin"
bin_dir.mkdir()
calls = tmp / "calls"
for tool, body in (("agtermctl", 'printf \'{"result":{"tree":{"workspaces":[{"sessions":'
                                  '[{"id":"%s","name":"%s"}]}]}}}\' "$FAKE_SESSION" "$FAKE_NAME"'),
                   ("ps", 'printf "%b" "$FAKE_PS"')):
    script = bin_dir / tool
    script.write_text(f'#!/bin/sh\necho {tool} >> "{calls}"\n{body}\n')
    script.chmod(0o755)
failed = 0
total = 0


def expect(name: str, got: object, want: object) -> None:
    global failed, total
    total += 1
    if got != want:
        print(f"FAIL {name}: got {got!r}, want {want!r}")
        failed += 1


def run(name: str, processes: str, event: str = "PostToolUse") -> tuple[str, list[str]]:
    calls.unlink(missing_ok=True)
    env = {"PATH": f"{bin_dir}:/usr/bin:/bin", "TMPDIR": str(tmp / "cache"), "XDG_CACHE_HOME": str(tmp / "cache"),
           "AGTERM_SESSION_ID": SESSION, "FAKE_SESSION": SESSION, "FAKE_NAME": name,
           "FAKE_PS": processes}
    (tmp / "cache").mkdir(exist_ok=True)
    done = subprocess.run([sys.executable, "-I", str(HOOK)],
                          input=json.dumps({"hook_event_name": event, "cwd": "/w"}),
                          capture_output=True, text=True, env=env, timeout=30)
    used = calls.read_text().split() if calls.exists() else []
    return done.stdout, used


me = os.getpid()
supervised = f"{me} 1 claude\\n900 1 autopilot supervise\\n"
waiting = f"{supervised}901 {me} autopilot inbox wait\\n"

out, used = run("other", supervised)
expect("another session: silent", out, "")
expect("another session: one name lookup, no process scan", used, ["agtermctl"])
out, used = run("other", supervised)
expect("kept name: no lookup at all", (out, used), ("", []))
kept = tmp / "cache" / "autopilot-inbox-guard" / SESSION
old = time.time() - 120
os.utime(kept, (old, old))
out, used = run("auto main", supervised)
expect("an old kept name is looked up again", used, ["agtermctl", "ps"])
expect("control room without a waiter is told", json.loads(out or "{}").get(
    "hookSpecificOutput", {}).get("additionalContext", "")[:26], "AUTOPILOT CONTROL ROOM: th")
out, used = run("auto main", waiting)
expect("control room with a waiter: silent", (out, used), ("", ["ps"]))
out, _ = run("auto main", f"{me} 1 claude\\n")
expect("no supervisor: silent", out, "")
out, _ = run("auto main", supervised, event="Stop")
expect("a Stop blocks once", json.loads(out or "{}").get("decision"), "block")

print(f"{total - failed} passed, {failed} failed")
sys.exit(1 if failed else 0)
