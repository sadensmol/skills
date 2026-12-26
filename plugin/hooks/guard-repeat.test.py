#!/usr/bin/env python3
"""Checks for guard-repeat.py. Run: python3 -I guard-repeat.test.py"""
import importlib.util
import json
import os
import subprocess
import sys
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
os.environ["XDG_STATE_HOME"] = tempfile.mkdtemp()
spec = importlib.util.spec_from_file_location("guard_repeat", HERE / "guard-repeat.py")
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)
failed = 0


def check(label, got, want):
    global failed
    ok = got == want
    failed += not ok
    print(("ok   " if ok else "FAIL ") + label + ("" if ok else f": got {got!r}, want {want!r}"))


check("a first refusal goes out unchanged", mod.note("git push", "no", now=1000), "no")
second = mod.note("git push", "no", now=1060)
check("a repeat gets the repeat line first", second.startswith("⛔ repeat: the guards refused this exact command 2 times"), True)
check("the repeat keeps the reason", second.endswith("\n\nno"), True)
check("another command is a first refusal", mod.note("git push -f", "no", now=1100), "no")
check("a refusal past the window starts again", mod.note("git push", "no", now=1060 + 3700), "no")
state = mod.state_file()
check("the state file holds no command", "git push" in state.read_text(), False)
check("the state file is private", oct(state.stat().st_mode & 0o777), "0o600")
out = subprocess.run([sys.executable, "-I", str(HERE / "guard-repeat.py"), "--note"], text=True, capture_output=True,
                     input=json.dumps({"command": "ls x", "reason": "r"}), env=os.environ).stdout.strip()
check("the CLI prints the reason", out, "r")
out = subprocess.run([sys.executable, "-I", str(HERE / "guard-repeat.py"), "--note"], text=True, capture_output=True,
                     input="not json", env=os.environ).stdout.strip()
check("bad input prints nothing and never fails", out, "")
sys.exit(1 if failed else 0)
