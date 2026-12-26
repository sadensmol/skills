#!/usr/bin/env python3
"""PreToolUse guard: never widen a GitHub OAuth login.

`gh auth refresh -s <scope>` and `gh auth login --scopes <scope>` add a scope that reaches
every repository of the account. The rule (sadensmol-github → *Access tokens*): every GitHub
token is a fine-grained personal access token for the named repositories only, with the
minimum permissions. Retro 2026-12-26: agents ran `gh auth refresh -s workflow` on a remote
box and on the host although that rule was written down.

A command is refused when it runs `gh auth refresh` or `gh auth login` with `-s`, `--scopes`
or `--scope`, also inside `ssh <host> '…'`.

Modes:
  --pretooluse        Claude Code hook: JSON payload on stdin, exit 2 with the reason.
  --check             Other harnesses: the command on stdin, exit 2 with the reason.
On any error the guard allows the call: it must never break normal work.
"""
from __future__ import annotations

import json
import re
import sys

WIDEN = re.compile(r"(?:^|[\s;&|('\"])gh\s+auth\s+(?:refresh|login)\b[^;&|\n]*?\s(?:-s\S*|--scopes?\b)")
REASON = ("⛔ guard: never widen a gh OAuth login (`gh auth refresh -s …`, `gh auth login --scopes …`): "
          "those scopes reach every repository of the account. Make a fine-grained personal access "
          "token for the named repository only, with the minimum permissions "
          "(sadensmol-github → Access tokens).")


def finding(command: str) -> str | None:
    return REASON if WIDEN.search(command) else None


def pretooluse_reason(payload: dict) -> str | None:
    """The refusal for a Claude Code PreToolUse payload, or None (pretool-guards.py calls it too)."""
    if payload.get("tool_name") not in ("Bash", None):
        return None
    return finding(str((payload.get("tool_input") or {}).get("command", "")))


def main() -> int:
    try:
        if "--pretooluse" in sys.argv:
            reason = pretooluse_reason(json.load(sys.stdin))
        else:
            reason = finding(sys.stdin.read())
    except Exception:  # never break normal work
        return 0
    if reason:
        sys.stderr.write(reason + "\n")
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main())
