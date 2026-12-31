#!/usr/bin/env python3
"""Checks for gh-scope-guard.py. Run: python3 -I plugin/hooks/gh-scope-guard.test.py"""
import json
import subprocess
import sys
from pathlib import Path

GUARD = Path(__file__).resolve().parent / "gh-scope-guard.py"
failed = total = 0


def run(argv, stdin):
    r = subprocess.run([sys.executable, "-I", str(GUARD), *argv], input=stdin, capture_output=True, text=True)
    return r.returncode, r.stderr


def check(label, ok, detail=""):
    global failed, total
    total += 1
    if not ok:
        failed += 1
        print(f"FAIL {label} {detail}")


REFUSED = [
    "gh auth refresh -s workflow",
    "gh auth refresh -h github.com -s workflow",
    "gh auth refresh --scopes workflow,repo",
    "gh auth refresh --scopes=workflow",
    "gh auth login --scopes workflow",
    "gh auth refresh -sworkflow",
    "cd x && gh auth refresh -s workflow",
    "ssh box 'gh auth refresh -h github.com -s workflow' 2>&1",
    "/usr/local/bin/gh auth refresh -s workflow",
    "gh auth \\\n  refresh -s workflow",
    "gh auth refresh --scope workflow",
    "gh auth refresh -h github.com -ts workflow",
    "sh -c 'gh auth login --scopes=repo,workflow'",
    "ssh box \"sh -c 'gh auth refresh -s workflow'\"",
    "# widen the login\ngh auth refresh -s workflow",
    "echo a#b && gh auth refresh -s workflow",
    "cat <<EOF\nit's done\nEOF\ngh auth refresh -s workflow",
]
ALLOWED = [
    "gh auth status",
    "gh auth login --with-token < /dev/null",
    "gh auth refresh",
    "gh pr create -s",
    "gh auth status; git push -s",
    "echo done",
    "sed -e 's#// never widen (`gh auth refresh -s`)#x#' a.js",
    "gh auth login --hostname github.com --git-protocol ssh --web",
    "gh auth refresh -h github.com; ls -s",
]

for command in REFUSED:
    rc, err = run(["--check"], command)
    check(f"refused: {command}", rc == 2 and "fine-grained" in err, f"rc={rc}")
for command in ALLOWED:
    rc, _ = run(["--check"], command)
    check(f"allowed: {command}", rc == 0, f"rc={rc}")

payload = {"tool_name": "Bash", "tool_input": {"command": "gh auth refresh -s workflow"}}
rc, err = run(["--pretooluse"], json.dumps(payload))
check("pretooluse refuses", rc == 2 and "sadensmol-github" in err, f"rc={rc}")
rc, _ = run(["--pretooluse"], json.dumps({"tool_name": "Read", "tool_input": {"file_path": "x"}}))
check("another tool passes", rc == 0, f"rc={rc}")
rc, _ = run(["--pretooluse"], "{ broken")
check("a broken payload allows the call", rc == 0, f"rc={rc}")

print(f"{total - failed}/{total} passed")
sys.exit(1 if failed else 0)
