#!/usr/bin/env python3
"""Checks for opencode-sessions.py on a small OpenCode 2 database. Run: python3 -I opencode-sessions.test.py"""
import json
import sqlite3
import subprocess
import sys
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
failed = 0


def check(label, got, want):
    global failed
    ok = got == want
    failed += not ok
    print(("ok   " if ok else "FAIL ") + label + ("" if ok else f": got {got!r}, want {want!r}"))


root = Path(tempfile.mkdtemp())
base = root / "ws"
db = root / "opencode.db"
con = sqlite3.connect(db)
con.executescript("""
create table session_v2 (id text, parent_id text, directory text, title text);
create table session_message (id text, session_id text, type text, seq int, time_created int, data text);
create table session_part (message_id text, session_id text, ordinal int, type text, data text);
""")
day = 1767600000000  # 2026-01-05T08:00:00Z
con.executemany("insert into session_v2 values (?,?,?,?)", [
    ("ses_root", None, str(base / ".runs/A-1"), "run A-1"),
    ("ses_child", "ses_root", str(base / ".runs/A-1"), "child"),
    ("ses_other", None, "/elsewhere", "other"),
    ("ses_old", None, str(base), "old"),
])
con.executemany("insert into session_message values (?,?,?,?,?,?)", [
    ("m1", "ses_root", "user", 1, day + 1000, json.dumps({"text": "run A-1"})),
    ("m2", "ses_root", "assistant", 2, day + 2000, json.dumps({"content": []})),
    ("m3", "ses_root", "idle", 3, day + 3000, json.dumps({"error": {"message": "Directory not found"}})),
    ("m4", "ses_child", "user", 1, day + 1000, json.dumps({"text": "x"})),
    ("m5", "ses_other", "user", 1, day + 1000, json.dumps({"text": "x"})),
    ("m6", "ses_old", "user", 1, day - 10 ** 9, json.dumps({"text": "old"})),
])
con.executemany("insert into session_part values (?,?,?,?,?)", [
    ("m2", "ses_root", 0, "text", json.dumps({"text": "working"})),
    ("m2", "ses_root", 1, "tool", json.dumps({"name": "shell", "state": {"status": "error", "input": {"command": "ls"},
                                                                         "error": "exit 2"}})),
])
con.commit()
con.close()

run = lambda *a: subprocess.run([sys.executable, "-I", str(HERE / "opencode-sessions.py"), "--db", str(db), *a],  # noqa: E731
                                capture_output=True, text=True)
out = run("--base", str(base), "--since", "2026-01-05T00:00:00+00:00")
check("list exit 0", out.returncode, 0)
check("only root sessions inside the base with a message in the window",
      [line.split("\t")[0] for line in out.stdout.splitlines()], ["ses_root"])
out = run("--dump", "ses_root", "--since", "2026-01-05T00:00:00+00:00")
kinds = [json.loads(line)["kind"] for line in out.stdout.splitlines()]
check("dump keeps message order and parts", kinds, ["user", "assistant", "tool", "tool_error", "idle_error"])
check("the database is not changed", db.stat().st_size > 0 and not (root / "opencode.db-wal").exists(), True)
sys.exit(1 if failed else 0)
