#!/usr/bin/env python3
"""Cases for quote-check.py: run with `python3 -I quote-check.test.py`."""
import json
import subprocess
import sys
import tempfile
from pathlib import Path

HOOK = Path(__file__).with_name("quote-check.py")


def cc_user(text, **extra):
    return {"type": "user", "message": {"role": "user", "content": text}, **extra}


def cc_ai(text):
    return {"type": "assistant", "message": {"content": [{"type": "text", "text": text}]}}


TOOL_RESULT = {"type": "user", "message": {"content": [{"type": "tool_result", "content": "ok"}]}}
QUEUED = {"type": "attachment", "attachment": {"type": "queued_command", "prompt": "and the logs?",
                                                "commandMode": "prompt"}}
NOTIF = {"type": "attachment", "attachment": {"type": "queued_command", "commandMode": "task-notification",
                                               "prompt": "<task-id>x</task-id>"}}

CASES = [  # (name, transcript entries, payload extra, blocked)
    ("typed, no quote", [cc_user("is it green?"), cc_ai("Checking."), TOOL_RESULT, cc_ai("It is green.")], {}, True),
    ("typed, quote first", [cc_user("is it green?"), cc_ai("> is it green?\n\nYes.")], {}, False),
    ("typed, quote after progress", [cc_user("is it green?"), cc_ai("Checking."), cc_ai("> is it green?\n\nYes.")], {}, False),
    ("stop hook already active", [cc_user("is it green?"), cc_ai("Yes.")], {"stop_hook_active": True}, False),
    ("task notification", [cc_user("<task-notification>\n<task-id>x</task-id>"), cc_ai("Done.")], {}, False),
    ("queued notification", [cc_user("hi"), cc_ai("> hi\n\nHello."), NOTIF, cc_ai("Done.")], {}, False),
    ("queued typed message", [cc_user("hi"), cc_ai("> hi\n\nHello."), QUEUED, cc_ai("Logs are clean.")], {}, True),
    ("pair message", [cc_user("[pair#4 reviewer] VIEW: ok"), cc_ai("Noted.")], {}, False),
    ("fresh restart prompt", [cc_user("Implementation: your context was cleared on purpose after …"), cc_ai("Starting.")], {}, False),
    ("skill body is meta", [cc_user("go"), cc_ai("> go\n\nOn it."), cc_user("Base directory for this skill: x", isMeta=True), cc_ai("Loaded.")], {}, False),
    ("no reply text", [cc_user("run it"), TOOL_RESULT], {}, False),
    ("subagent turn", [cc_user("go"), cc_ai("> go\n\nOk."), {**cc_user("sub task"), "isSidechain": True}, {**cc_ai("sub reply"), "isSidechain": True}], {}, False),
    ("antigravity typed, no quote", [{"type": "USER_INPUT", "content": "deploy?"}, {"type": "PLANNER_RESPONSE", "content": "Deployed."}], {}, True),
    ("antigravity quoted", [{"type": "USER_INPUT", "content": "deploy?"}, {"type": "PLANNER_RESPONSE", "content": "> deploy?\n\nDone."}], {}, False),
    ("antigravity launch brief", [{"type": "USER_INPUT", "content": "x\n--- STANDING INSTRUCTIONS FROM THE LAUNCHER, NOT TYPED BY THE USER ---\ny"}, {"type": "PLANNER_RESPONSE", "content": "Ok."}], {}, False),
]

passed = failed = 0
with tempfile.TemporaryDirectory() as tmp:
    for name, entries, extra, blocked in CASES:
        path = Path(tmp) / "t.jsonl"
        path.write_text("\n".join(json.dumps(e) for e in entries) + "\n")
        out = subprocess.run([sys.executable, "-I", str(HOOK)], input=json.dumps({"transcript_path": str(path), **extra}),
                             capture_output=True, text=True).stdout.strip()
        got = bool(out) and json.loads(out).get("decision") == "block"
        ok = got == blocked
        passed += ok
        failed += not ok
        if not ok:
            print(f"FAIL {name}: blocked={got}, want {blocked}")
    out = subprocess.run([sys.executable, "-I", str(HOOK)], input="{\"transcript_path\": \"/nonexistent\"}",
                         capture_output=True, text=True)
    ok = out.returncode == 0 and not out.stdout.strip()
    passed += ok
    failed += not ok
    if not ok:
        print("FAIL a missing transcript must allow the stop")
import importlib.util  # noqa: E402
import io  # noqa: E402
spec = importlib.util.spec_from_file_location("quote_check", HOOK)
qc = importlib.util.module_from_spec(spec)
spec.loader.exec_module(qc)
for reply, want in (("All green.", "missed"), ("Checking.\n\n> is it green?\n\nYes.", ""), ("", "")):
    qc.opencode_reply = lambda session, reply=reply: reply
    sys.stdin, buf = io.StringIO('{"opencode_session": "ses_x"}'), io.StringIO()
    real, sys.stdout, sys.argv = sys.stdout, buf, ["quote-check.py", "--opencode"]
    try:
        qc.main()
    finally:
        sys.stdout = real
    ok = buf.getvalue().strip() == want
    passed += ok
    failed += not ok
    if not ok:
        print(f"FAIL --opencode {reply!r}: got {buf.getvalue()!r}, want {want!r}")
print(f"{passed} passed, {failed} failed")
raise SystemExit(1 if failed else 0)
