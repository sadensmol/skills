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
import os
import re
import shlex
import sys

WIDEN = re.compile(r"(?:^|[\s;&|('\"])gh\s+auth\s+(?:refresh|login)\b[^;&|\n]*?\s(?:-s\S*|--scopes?\b)")
REASON = ("⛔ guard: never widen a gh OAuth login (`gh auth refresh -s …`, `gh auth login --scopes …`): "
          "those scopes reach every repository of the account. Make a fine-grained personal access "
          "token for the named repository only, with the minimum permissions "
          "(sadensmol-github → Access tokens).")


SEPARATORS = {";", "&", "|", "&&", "||", ";;", "(", ")", "|&"}


def widens(tokens: list[str]) -> bool:
    """A `gh auth refresh|login` in these words, with a scope flag before the next separator."""
    for i, tok in enumerate(tokens):
        if os.path.basename(tok) != "gh" or tokens[i + 1:i + 2] != ["auth"] or \
                tokens[i + 2:i + 3] not in (["refresh"], ["login"]):
            continue
        for arg in tokens[i + 3:]:
            if arg in SEPARATORS:
                break
            if arg in ("--scope", "--scopes") or arg.startswith(("--scope=", "--scopes=")):
                return True
            if arg.startswith("-") and not arg.startswith("--") and "s" in arg[1:].split("=")[0]:
                return True
    return False


def tokenized(command: str, depth: int = 0) -> bool:
    """The shell's view of the command: line continuations removed, quotes undone, any absolute path to gh,
    and a quoted inner command (`ssh host '…'`, `sh -c '…'`) checked the same way."""
    text = command.replace("\\\n", "")
    # the whole text first; when its quotes do not balance (a heredoc with an apostrophe), each line alone
    for part in [text.replace("\n", " ; ")] + text.split("\n"):
        tokens = words(part)
        if tokens is None:
            continue
        if widens(tokens):
            return True
        if depth < 3 and any(" " in t and "gh" in t and tokenized(t, depth + 1) for t in tokens):
            return True
    return False


def words(text: str) -> list[str] | None:
    """The shell words of text, quotes undone; `#` never drops text, so no comment hides a command.
    None when the quotes do not balance."""
    try:
        lexer = shlex.shlex(text, posix=True, punctuation_chars=True)
        lexer.whitespace_split = True
        lexer.commenters = ""
        return list(lexer)
    except ValueError:
        return None


def finding(command: str) -> str | None:
    return REASON if WIDEN.search(command) or tokenized(command) else None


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
