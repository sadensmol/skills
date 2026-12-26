#!/usr/bin/env python3
"""Checks for pair-scores.py. Run: python3 -I skills/retro/scripts/pair-scores.test.py"""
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
    print(("ok   " if got == want else "FAIL ") + label + ("" if got == want else f": got {got!r}, want {want!r}"))
    failed += got != want


def card(task, ended, **kw):
    base = {"task": task, "ended": ended, "stage": "impl", "landed_files": 6, "stops": 0,
            "ledger": {"entries": 2, "findings": {"P0": 0, "P1": 1, "P2": 1}},
            "unreviewed": [], "premortem": True, "reviewer_restarts": 0}
    return json.dumps({**base, **kw})


with tempfile.TemporaryDirectory() as tmp:
    root = Path(tmp)
    (root / ".workspace").mkdir()
    (root / ".workspace/pair-scorecards.jsonl").write_text("\n".join([
        card("abc-1-healthy", "2026-01-07T10:00:00"),
        card("abc-2-silent", "2026-01-07T11:00:00", ledger={"entries": 0, "findings": {}},
             unreviewed=["svc/a.go"], premortem=False),
        card("abc-3-noisy", "2026-01-07T12:00:00", landed_files=1,
             ledger={"entries": 1, "findings": {"P0": 0, "P1": 0, "P2": 5}}),
        card("abc-0-old", "2026-01-01T10:00:00"),
        "not json",
    ]) + "\n")
    log = root / "opencode.log"
    here = str(root / "proj").replace("/", "%2F")
    db = root / "opencode.db"
    con = sqlite3.connect(db)
    con.execute("create table session_v2 (id text, directory text)")
    con.execute("insert into session_v2 values ('ses_mine', ?), ('ses_other', '/elsewhere/repo')", (str(root / "proj"),))
    con.commit()
    con.close()
    warn = "level=WARN run={} message=\"Background service is unresponsive; x\""
    start = "level=INFO run={} message=\"cli starting\" args=\"[\\\"api\\\",\\\"GET\\\",\\\"{}\\\"]\""
    log.write_text("\n".join([
        "timestamp=2026-01-01T07:59:00.000Z " + start.format("r0", f"/api/session?directory={here}"),
        "timestamp=2026-01-01T08:00:00.000Z " + warn.format("r0"),
        "timestamp=2026-01-07T07:59:00.000Z " + start.format("r1", f"/api/session?directory={here}"),
        "timestamp=2026-01-07T08:00:00.000Z " + warn.format("r1"),
        "timestamp=2026-01-07T08:01:00.000Z " + start.format("r2", "/api/session/ses_mine/message"),
        "timestamp=2026-01-07T08:02:00.000Z " + warn.format("r2"),
        "timestamp=2026-01-07T08:03:00.000Z " + start.format("r3", "/api/session/ses_other/message"),
        "timestamp=2026-01-07T08:04:00.000Z " + warn.format("r3"),
        "timestamp=2026-01-07T08:05:00.000Z level=WARN message=\"Background service is unresponsive; x\"",
    ]) + "\n")
    out = subprocess.run([sys.executable, "-I", str(HERE / "pair-scores.py"), "--base", str(root),
                          "--since", "2026-01-05T00:00", "--opencode-log", str(log), "--opencode-db", str(db), "--json"],
                         capture_output=True, text=True, check=False)
    check("exit 0", out.returncode, 0)
    report = json.loads(out.stdout or "{}")
    by_task = {p["task"]: p["flags"] for p in report.get("pairs", [])}
    check("only pairs that ended in the window", sorted(by_task), ["abc-1-healthy", "abc-2-silent", "abc-3-noisy"])
    check("a healthy reviewer has no flag", by_task.get("abc-1-healthy"), [])
    check("a silent reviewer is flagged", by_task.get("abc-2-silent"),
          ["silent", "unreviewed", "no-premortem", "no-critique"])
    check("nits above 2 per landed file are noise", by_task.get("abc-3-noisy"), ["noisy"])
    check("forced server restarts of this workspace in the window", report.get("opencode_server_restarts"), 2)
    check("restarts by origin", report.get("opencode_server_restarts_by_origin"),
          {"here": 2, "elsewhere": 1, "unattributed": 1})

sys.exit(1 if failed else 0)
