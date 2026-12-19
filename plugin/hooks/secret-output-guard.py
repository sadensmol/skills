#!/usr/bin/env python3
"""PreToolUse guard: a shell command that prints secret-bearing config is refused.

The OpenCode resolved config (`opencode debug config`) and the config files
`opencode.json`, `opencode.jsonc` and `auth.json` hold provider and MCP tokens.
A filter such as `grep -v token` still prints every value it does not match, so
the only allowed reader is one that prints no values: a pipe into `python3`
(a key-only parser), `jq` with `keys` / `paths` / `empty`, `cut -d= -f1`, `wc`,
or `grep -c` / `-q` / `-l`.

Modes:
  --pretooluse   Claude Code hook: JSON payload on stdin, exit 2 with the reason.
  --check        Other harnesses: the command on stdin, exit 2 with the reason.
On any error the guard allows the call: it must never break normal work.
"""
from __future__ import annotations

import json
import re
import sys

DEBUG_CONFIG = re.compile(r"\bopencode\s+debug\s+config\b")
CONFIG_FILE = re.compile(r"(?:^|[\s/'\"=])(?:opencode\.jsonc?|auth\.json)\b")
READER = re.compile(r"^\s*(?:sudo\s+)?(cat|head|tail|less|more|bat|grep|rg|sed|awk|jq|strings|xxd|od)\b")
SAFE_STAGE = re.compile(
    r"^\s*(?:python3?\b|jq\b.*\b(?:keys|paths|empty)\b|cut\s+-d\s*=?\s*['\"]?=['\"]?\s+-f\s*1\b|wc\b|grep\s+-[a-zA-Z]*[cql])")
REASON = ("⛔ guard: this command prints secret-bearing config ({what}). A filter such as "
          "`grep -v token` still prints every other value. Parse it and print key names only, "
          "e.g. pipe into `python3 -c '…print(sorted(keys))'` or `jq 'keys'`.")


def stages(command: str) -> list[list[str]]:
    """The pipeline stages of each `;`/`&&`/`||` segment, in order. Quoted text never splits."""
    out, pipeline, cur, quote, i = [], [], "", "", 0
    while i < len(command):
        ch = command[i]
        if quote:
            quote = "" if ch == quote else quote
        elif ch in "'\"":
            quote = ch
        elif command.startswith(("&&", "||"), i) or ch in ";\n":
            out.append(pipeline + [cur])
            pipeline, cur = [], ""
            i += 2 if ch in "&|" else 1
            continue
        elif ch == "|":
            pipeline.append(cur)
            cur = ""
            i += 1
            continue
        cur += ch
        i += 1
    out.append(pipeline + [cur])
    return out


def finding(command: str) -> str | None:
    """The reason to refuse `command`, or None when it prints no secret-bearing config."""
    for pipeline in stages(command):
        for i, stage in enumerate(pipeline):
            if DEBUG_CONFIG.search(stage):
                what = "`opencode debug config`"
            elif CONFIG_FILE.search(stage) and READER.match(stage):
                what = "an OpenCode config or auth file"
            else:
                continue
            if SAFE_STAGE.match(stage) or any(SAFE_STAGE.match(s) for s in pipeline[i + 1:]):
                continue
            return REASON.format(what=what)
    return None


def main() -> int:
    mode = sys.argv[1] if len(sys.argv) > 1 else "--pretooluse"
    try:
        raw = sys.stdin.read()
        if mode == "--check":
            command = raw
        else:
            payload = json.loads(raw)
            if payload.get("tool_name") != "Bash":
                return 0
            command = str((payload.get("tool_input") or {}).get("command", ""))
        reason = finding(command)
    except Exception:  # noqa: BLE001 — the guard never breaks normal work
        return 0
    if reason:
        sys.stderr.write(reason + "\n")
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main())
