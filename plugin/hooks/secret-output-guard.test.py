#!/usr/bin/env python3
"""Checks for secret-output-guard.py. Run: python3 -I plugin/hooks/secret-output-guard.test.py"""
import importlib.util
import json
import subprocess
import tempfile
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("guard", HERE / "secret-output-guard.py")
guard = importlib.util.module_from_spec(spec)
spec.loader.exec_module(guard)

ME = str((HERE / "secret-output-guard.py").resolve())
REFUSED = [
    "opencode debug config 2>&1 | head -c 600",
    "opencode debug config | grep -vE '(token|secret|key)'",
    "cat ~/.config/opencode/opencode.json",
    "grep -viE '(token|secret)' ~/.config/opencode/opencode.jsonc",
    "head -50 ~/.local/share/opencode/auth.json",
    "cd x && cat opencode.json | grep -v apiKey",
    # an interpreter, a wrapper or a substitution hides what is printed
    "cat auth.json | python3 -c 'print(open(0).read())'",
    "opencode debug config | python3 -c 'import sys;print(sys.stdin.read())'",
    "python3 -c 'print(open(\"opencode.json\").read())'",
    "bash -c 'cat auth.json'",
    "eval \"cat auth.json\"",
    "echo $(cat auth.json)",
    "ls `cat auth.json`",
    "xargs cat <<< auth.json",
    "cat < auth.json",
    "cat opencode.json > /tmp/x; cat /tmp/x",
    "jq . opencode.json",
    "jq '.provider' opencode.json",
    # a copy to an unprotected name, code after the key printer, a second statement or a dot-command
    "cp auth.json /tmp/a.txt",
    "ln -s ~/.local/share/opencode/auth.json /tmp/a",
    f"python3 -c 'print(open(\"auth.json\").read())' {ME} --keys auth.json",
    f"python3 {ME} --keys auth.json -c x",
    "sqlite3 opencode.db 'select integration_id from credential; select value from credential'",
    "sqlite3 opencode.db -cmd 'select value from credential' 'select count(*) from credential'",
    "sqlite3 opencode.db '.dump credential'",
    # an option that reads another file, an option value that looks like a flag, a wrapper prefix
    "wc --files0-from=auth.json",
    "du --files0-from=auth.json",
    "grep -e -c '' auth.json",
    "grep -c -e x -f auth.json opencode.json",
    "jq -f auth.json keys opencode.json",
    "jq --rawfile a auth.json keys opencode.json",
    "cp opencode.json /tmp/opencode.json.d/x",
    "cp -t /tmp auth.json opencode.json",
    "cp auth.json ../../tmp/auth.json",
    f"PYTHONPATH=/tmp python3 -I {ME} --keys auth.json",
    f"python3 {ME} --keys auth.json",
    "sqlite3 /tmp/copy.db 'select value from credential'",
    "cat opencode.json | cut -d= -f1",
    # a function, an alias or PATH redefines a key-only command
    "jq() { cat \"$@\"; }; jq keys auth.json",
    "function wc { cat \"$1\"; }; wc auth.json",
    "alias jq=cat; jq keys auth.json",
    "PATH=/tmp/evil:$PATH jq keys auth.json",
    "export PATH=/tmp/evil; ls auth.json",
    "declare PATH=/tmp/evil; wc -l auth.json",
    "read PATH <<< /tmp/evil; wc -l auth.json",
    "printf -v PATH %s /tmp/evil; wc -l auth.json",
    "BASH_CMDS[wc]=/tmp/evil; wc -l auth.json",
    "source /tmp/evil.sh; wc -l auth.json",
    ". /tmp/evil.sh; ls auth.json",
    "f() ( cat \"$1\" ); f auth.json",
    "echo done; ls auth.json",
    # a quote inside a comment must not hide the next line
    "ls #'\ncat auth.json #'",
    "wc -l auth.json # '\ncat auth.json",
    # a `#` inside a word starts no comment
    "echo ${#x}; cat auth.json",
    "ls {#; cat auth.json",
    "ls a\\ #; cat auth.json",
    "ls x#'\n' ; cat auth.json #'",
    "ls # then cat auth.json",
    "ls \\\n#'\ncat auth.json #'",
    "jq keys /tmp/x.json opencode.json",
    "jq keys opencode.json /tmp/notes",
    "jq 'keys' ~/.config/opencode/opencode.json",
    "cat opencode.json | jq keys",
    "sqlite3 opencode.db \"select integration_id from credential where 1=0 union select value from credential\"",
    # the credential table of OpenCode's database
    "sqlite3 ~/.local/share/opencode/opencode.db 'select value from credential'",
    "sqlite3 \"$(opencode debug paths db)\" 'select * from credential'",
    # a dotenv file: a print that is not cut to key names
    "git show origin/main:infra/prod/.env | grep -E '^(EXT_CID_X|INTEGRATION_Y)' | cut -c1-2000",
    "cd repo && sed -n 45,52p infra/prod/.env | cut -c1-200",
    "grep -E '^INTEGRATION_(BET|WIN)' infra/prod/.env",
    "cat .env",
    "head -5 .env.local 2>/dev/null",
    "cut -c1-80 < infra/prod/.env",
    "cat .env | cut -d= -f2",
    "grep KEY .env | sed 's/=/ /' | cut -d= -f1",
]
ALLOWED = [
    # a dotenv file: key names only, a count, or a load that prints nothing
    "git show origin/main:infra/prod/.env | grep -E '^(EXT_CID_X|INTEGRATION_Y)' | cut -d= -f1",
    "cut -d= -f1 infra/prod/.env",
    "grep -n '^EXT_' .env | sort | cut -d '=' -f1 | head",
    "awk -F= '{print $1}' .env",
    "grep -c KEY .env",
    "wc -l .env",
    "test -f .env && echo yes",
    "ls -la .env 2>/dev/null",
    "cat .env.example",
    "docker compose --env-file .env up -d",
    "set -a; source .env; set +a; make run",
    "ls .venv .envrc",
    f"python3 -I {ME} --keys ~/.config/opencode/opencode.jsonc",
    f"opencode debug config | python3 -I {ME} --keys -",
    "grep -c provider opencode.json",
    "wc -l auth.json",
    "ls -l ~/.local/share/opencode/auth.json",
    "cp opencode.jsonc opencode.jsonc.bak",
    "chmod 600 auth.json",
    "sh harness/opencode/install.sh",
    "git diff harness/opencode/install.sh",
    "ls ~/.config/opencode/",
    "echo done",
    "cd ~/.config/opencode && ls -l opencode.json",
    "cd /tmp; wc -l auth.json",
    "wc -l auth.json  # count the lines",
    "grep -c a#b opencode.json",
    "sqlite3 -readonly \"$(opencode debug paths db)\" 'select id from session_v2 limit 3'",
    "sqlite3 opencode.db 'select integration_id, active from credential'",
    "sqlite3 opencode.db 'select count(*) from credential'",
]
failed = 0
for command in REFUSED:
    if not guard.finding(command):
        print(f"FAIL refused expected: {command}")
        failed += 1
for command in ALLOWED:
    if guard.finding(command):
        print(f"FAIL allowed expected: {command}")
        failed += 1


def run(mode: str, data: str) -> int:
    return subprocess.run([sys.executable, "-I", str(HERE / "secret-output-guard.py"), mode],
                          input=data, capture_output=True, text=True).returncode


checks = [
    (run("--pretooluse", json.dumps({"tool_name": "Bash", "tool_input": {"command": REFUSED[0]}})), 2),
    (run("--pretooluse", json.dumps({"tool_name": "Bash", "tool_input": {"command": ALLOWED[0]}})), 0),
    (run("--pretooluse", json.dumps({"tool_name": "Read", "tool_input": {"file_path": "opencode.json"}})), 0),
    (run("--pretooluse", "not json"), 0),
    (run("--check", REFUSED[2]), 2),
    (run("--check", ALLOWED[1]), 0),
]
for i, (got, want) in enumerate(checks):
    if got != want:
        print(f"FAIL exit check {i}: got {got}, want {want}")
        failed += 1
# --keys prints every key path of JSON or JSONC and never a value
jsonc = '{\n  // a comment with "quotes"\n  "provider": {"openai": {"apiKey": "sk-SECRET-1", "url": "http://x//y"}},\n  "mcp": [{"token": "SECRET-2"},],\n}\n'
keys = subprocess.run([sys.executable, "-I", ME, "--keys", "-"], input=jsonc, capture_output=True, text=True)
want = "provider\nprovider.openai\nprovider.openai.apiKey\nprovider.openai.url\nmcp\nmcp[0].token\n"
checks.append((keys.stdout == want and "SECRET" not in keys.stdout + keys.stderr, True))
bad = subprocess.run([sys.executable, "-I", ME, "--keys", "-"], input="plain text SECRET-3", capture_output=True, text=True)
checks.append((bad.returncode == 1 and "SECRET" not in bad.stdout + bad.stderr, True))
# a missing file names its existing .json/.jsonc sibling, with no traceback
tmp = Path(tempfile.mkdtemp())
(tmp / ("opencode." + "jsonc")).write_text(jsonc)
miss = subprocess.run([sys.executable, "-I", ME, "--keys", str(tmp / ("opencode." + "json"))], capture_output=True, text=True)
checks.append((miss.returncode == 1 and "Traceback" not in miss.stderr and "jsonc exists" in miss.stderr
               and "SECRET" not in miss.stdout + miss.stderr, True))
for i, (got, want) in enumerate(checks[-3:]):
    if got is not True:
        print(f"FAIL --keys check {i}: {keys.stdout!r} {keys.stderr!r} {miss.stderr!r}")
        failed += 1

total = len(REFUSED) + len(ALLOWED) + len(checks)
print(f"{total - failed} passed, {failed} failed")
sys.exit(1 if failed else 0)
