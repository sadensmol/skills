#!/usr/bin/env python3
"""End of a turn: a reply to a typed user message must quote that message.

The user's choice (retro 2026-12-27): of 787 turns that answered a typed message, 217 (28%)
had no quote at all, and the prompt-hook reminder alone did not hold in a long turn
(instructions/AGENTS.md → Quote the question).

- Claude Code Stop and Antigravity stop: the newest user input is a typed message (not a
  task notification, a posted pair message or a launcher prompt), and no reply text of the
  turn starts with `>` → block the stop once and ask for the quote. Never twice in a row
  (`stop_hook_active`).
- OpenCode cannot continue a turn: `--opencode` reads the session's last reply and prints
  `missed` when it has no quote line; the quote-question plugin then puts a reminder on the
  next turn.

Input (stdin JSON), one of:
  Claude Code Stop:   {"transcript_path", "stop_hook_active"}
  Antigravity Stop:   the same keys, from harness/antigravity/hook.py (agy transcript)
  OpenCode idle:      {"opencode_session"} with --opencode

Output: `{"decision": "block", "reason": …}`, `missed`, or nothing. Any error allows the stop:
the hook must never break normal work.
"""
from __future__ import annotations

import importlib.util
import json
import re
import sys
from pathlib import Path

ASK = ("Your reply has no quote of the user's message (instructions/AGENTS.md → Quote the "
       "question). Send one line, `> <their words, verbatim; shorten a long one with \"…\">`, "
       "then the answer in at most 2 lines. Add nothing else.")
# inputs that no user typed: a task notification, a posted pair message, a launcher prompt
# (a `task fresh` restart, a pair start, an agy launch brief), a local command's output
NOT_TYPED = re.compile(r"^\s*(?:<task-notification>|\[pair#\d+ |<local-command-|PAIR MODE is on"
                       r"|[A-Za-z ]+: your context was cleared on purpose)")
AGY_BRIEF = "--- STANDING INSTRUCTIONS FROM THE LAUNCHER, NOT TYPED BY THE USER ---"
QUOTE_LINE = re.compile(r"^\s*>", re.M)


def text_of(content) -> str:
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return "\n".join(b.get("text", "") for b in content
                         if isinstance(b, dict) and b.get("type") == "text")
    return ""


def typed(text: str) -> bool:
    return bool(text.strip()) and not NOT_TYPED.match(text) and AGY_BRIEF not in text


def last_turn(path: str) -> tuple[str | None, list[str]]:
    """(the newest user input's text, the reply texts after it), from a Claude Code or an
    Antigravity transcript. A tool result is no user input."""
    user, replies = None, []
    for raw in Path(path).read_text(encoding="utf-8").splitlines():
        try:
            entry = json.loads(raw)
        except ValueError:
            continue
        # a sidechain is a subagent; a meta record (a loaded skill body, a caveat) is no input
        if not isinstance(entry, dict) or entry.get("isSidechain") or entry.get("isMeta"):
            continue
        kind = entry.get("type")
        if kind == "user":  # Claude Code
            content = (entry.get("message") or {}).get("content")
            if isinstance(content, list) and any(
                    isinstance(b, dict) and b.get("type") == "tool_result" for b in content):
                continue
            user, replies = text_of(content), []
        elif kind == "attachment":  # Claude Code: a message typed while the turn ran
            att = entry.get("attachment") or {}
            if att.get("type") == "queued_command":
                prompt = att.get("prompt")
                text = prompt if isinstance(prompt, str) else text_of(prompt)
                if att.get("commandMode") == "task-notification":
                    text = "<task-notification>" + text
                user, replies = text, []
        elif kind == "USER_INPUT":  # Antigravity
            user, replies = text_of(entry.get("content")), []
        elif kind == "assistant":
            replies.append(text_of((entry.get("message") or {}).get("content")))
        elif kind == "PLANNER_RESPONSE":
            replies.append(text_of(entry.get("content")))
    return user, [r for r in replies if r.strip()]


def missed(user: str | None, replies: list[str]) -> bool:
    """A typed message got reply text, and no reply text starts with a quote."""
    return (user is not None and typed(user) and bool(replies)
            and not any(r.lstrip().startswith(">") for r in replies))


def opencode_reply(session: str) -> str:
    """The session's last reply, read the way cleanup-notify.py reads it (one owner)."""
    spec = importlib.util.spec_from_file_location(
        "cleanup_notify", Path(__file__).with_name("cleanup-notify.py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module.last_reply_from_opencode(session)


def main() -> int:
    try:
        payload = json.load(sys.stdin)
    except (ValueError, OSError):
        return 0
    if not isinstance(payload, dict):
        return 0
    if "--opencode" in sys.argv:
        reply = opencode_reply(str(payload.get("opencode_session") or ""))
        if reply.strip() and not QUOTE_LINE.search(reply):
            print("missed")
        return 0
    if payload.get("stop_hook_active"):
        return 0
    user, replies = last_turn(str(payload.get("transcript_path") or ""))
    if missed(user, replies):
        print(json.dumps({"decision": "block", "reason": ASK}))
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Exception:  # never break the stop
        sys.exit(0)
