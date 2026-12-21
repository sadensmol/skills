#!/usr/bin/env python3
"""Checks for pair-scores.py. Run: python3 -I skills/retro/scripts/pair-scores.test.py"""
import json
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
    log.write_text("\n".join([
        "timestamp=2026-01-01T08:00:00.000Z level=WARN message=\"Background service is unresponsive; x\"",
        "timestamp=2026-01-07T08:00:00.000Z level=WARN message=\"Background service is unresponsive; x\"",
        "timestamp=2026-01-07T08:00:01.000Z level=INFO message=\"cli starting\"",
    ]) + "\n")
    out = subprocess.run([sys.executable, "-I", str(HERE / "pair-scores.py"), "--base", str(root),
                          "--since", "2026-01-05T00:00", "--opencode-log", str(log), "--json"],
                         capture_output=True, text=True, check=False)
    check("exit 0", out.returncode, 0)
    report = json.loads(out.stdout or "{}")
    by_task = {p["task"]: p["flags"] for p in report.get("pairs", [])}
    check("only pairs that ended in the window", sorted(by_task), ["abc-1-healthy", "abc-2-silent", "abc-3-noisy"])
    check("a healthy reviewer has no flag", by_task.get("abc-1-healthy"), [])
    check("a silent reviewer is flagged", by_task.get("abc-2-silent"),
          ["silent", "unreviewed", "no-premortem", "no-critique"])
    check("nits above 2 per landed file are noise", by_task.get("abc-3-noisy"), ["noisy"])
    check("forced server restarts in the window", report.get("opencode_server_restarts"), 1)

sys.exit(1 if failed else 0)
