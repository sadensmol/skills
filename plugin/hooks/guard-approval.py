#!/usr/bin/env python3
"""PreToolUse guard: two guard skips need the user's ask-user answer first.

1. `gh pr merge` while a check of that PR fails.
2. A bypass of the secret scan: writing `.secret-scan-allow`, or `SECRET_SCAN_DISABLE`.

A skip passes when the current turn (since the last message the user typed) holds an
answered ask-user question. For the merge, a typed order that names it also passes
("merge with red", "merge it as is"), and "skip e2e" when every failing check is an e2e
check: the user's choice, retro 2026-12-19. An order under a negation ("don't merge it as
is") or in a question ("merge anyway?") does not count. A peer message (`[pair#…`) or a
compaction ends the turn: an answer or an order from before it is stale. Another chat reply
never counts. On any error the hook allows
the call: it must never break normal work.

The rule is shared by every harness; only the reader of the current turn differs
(`--harness`): Claude Code's transcript (default), Antigravity's transcript steps
(`ask_question`), OpenCode's session messages (`question`, read through `opencode api`
only when a call needs the answer). pretool-guards.py and the Antigravity hook import
`pretooluse_reason`; the OpenCode plugin runs this file with `--harness opencode`.
"""
from __future__ import annotations

import json
import re
import shlex
import subprocess
import sys
from pathlib import Path

ASK_USER_TOOLS = ("AskUserQuestion",)
AGY_ASK_USER = "ask_question"
OC_ASK_USER = "question"
OC_SHELL_TOOLS = ("shell", "bash", "background_shell")
OC_FILE_TOOLS = ("write", "edit", "multiedit")
# tools that only read: naming the allow file there is no guard skip
READ_ONLY_TOOLS = ("Read", "Glob", "Grep", "LS", "NotebookRead", "WebFetch", "read", "glob", "grep", "list", "webfetch")
OC_PATCH_TOOLS = ("patch", "apply_patch")
OC_MESSAGES = 200
MERGE_RE = re.compile(r"\bgh\s+pr\s+merge\b")
ALLOW_FILE = ".secret-scan-allow"  # compared without case: macOS file names ignore case
MERGE_ORDER_RE = re.compile(
    r"\bmerge\b[^.\n]{0,40}\b(as\s+is|anyway|with\s+red|even\s+(if|with)\s+red|red\s+(checks|tests))", re.I)
SKIP_E2E_RE = re.compile(r"\bskip\s+(the\s+)?e2e\b|\bno\s+more\s+e2e\b", re.I)
NEGATION_RE = re.compile(r"\b(not|no|never|don'?t|doesn'?t|shouldn'?t|won'?t|can'?t|cannot|without)\b"
                         r"|n't\b", re.I)
READ_ONLY_RE = re.compile(r"^\s*(cat|less|head|tail|grep|rg|ls|wc|git\s+(diff|log|show|status))\b")


def ordered(pattern: re.Pattern, text: str) -> bool:
    """True when `pattern` matches a sentence of `text` that is an order: not a question and
    with no negation before the match."""
    for sentence in re.findall(r"[^.!?\n]+[.!?]?", text):
        m = pattern.search(sentence)
        if m and not sentence.rstrip().endswith("?") and not NEGATION_RE.search(sentence[:m.start()]):
            return True
    return False


def merge_ordered(text: str, failed: list[str]) -> bool:
    """True when the user's typed text orders this merge with these failing checks."""
    if ordered(MERGE_ORDER_RE, text):
        return True
    return bool(failed) and all("e2e" in name.lower() for name in failed) and ordered(SKIP_E2E_RE, text)


def last_typed(transcript: str) -> str:
    """The text of the message the user typed last; "" when none."""
    return claude_turn(transcript)[1]


def asked_this_turn(transcript: str) -> bool:
    """True when an ask-user question was answered after the user's last typed message."""
    return claude_turn(transcript)[0]


def typed_turn_end(typed: str) -> str | None:
    """The user's typed text when it ends the turn, "" for a peer message (it ends the turn
    and carries no order), None when it does not end the turn."""
    if typed.startswith("[pair#"):
        return ""
    return typed if typed and not typed.startswith("<task-notification>") else None


def claude_turn(transcript: str) -> tuple[bool, str]:
    """(an ask-user question was answered this turn, the user's last typed text)."""
    try:
        lines = Path(transcript).read_text(encoding="utf-8").splitlines()
    except (OSError, ValueError):
        return False, ""
    asked_ids: set[str] = set()
    answered = False
    for raw in reversed(lines):
        try:
            entry = json.loads(raw)
        except ValueError:
            continue
        content = (entry.get("message") or {}).get("content")
        if entry.get("isCompactSummary"):
            return answered, ""
        if entry.get("type") == "user" and not entry.get("isMeta"):
            if isinstance(content, str):
                typed = content
            else:
                typed = " ".join(b.get("text", "") for b in content or []
                                 if isinstance(b, dict) and b.get("type") == "text")
                for b in content or []:
                    if (isinstance(b, dict) and b.get("type") == "tool_result"
                            and not b.get("is_error")):
                        asked_ids.add(b.get("tool_use_id", ""))
            end = typed_turn_end(typed)
            if end is not None:
                return answered, end
            continue
        if entry.get("type") == "assistant" and isinstance(content, list):
            for b in content:
                if (isinstance(b, dict) and b.get("type") == "tool_use"
                        and b.get("name") in ASK_USER_TOOLS and b.get("id") in asked_ids):
                    answered = True
    return answered, ""


def agy_turn(transcript: str) -> tuple[bool, str]:
    """The Antigravity reading of `claude_turn`: transcript steps, oldest first. A CHECKPOINT
    (compaction) ends the turn; an `ask_question` call counts when the step after it is done
    without an error."""
    try:
        steps = [json.loads(line) for line in
                 Path(transcript).read_text(encoding="utf-8").splitlines() if line.strip()]
    except (OSError, ValueError):
        return False, ""
    answered = False
    for i in range(len(steps) - 1, -1, -1):
        step = steps[i]
        kind = step.get("type")
        if kind == "CHECKPOINT":
            return answered, ""
        if kind == "USER_INPUT":
            end = typed_turn_end(str(step.get("content") or ""))
            if end is not None:
                return answered, end
            continue
        if kind == "PLANNER_RESPONSE" and any(
                isinstance(c, dict) and c.get("name") == AGY_ASK_USER for c in step.get("tool_calls") or []):
            result = steps[i + 1] if i + 1 < len(steps) else {}
            if result.get("status") == "DONE" and not result.get("error"):
                answered = True
    return answered, ""


def opencode_turn(session: str) -> tuple[bool, str]:
    """The OpenCode reading of `claude_turn`: the session's messages, newest first."""
    try:
        out = subprocess.run(["opencode", "api", "GET", f"/api/session/{session}/message?limit={OC_MESSAGES}"],
                             capture_output=True, text=True, timeout=20).stdout
        messages = json.loads(out or "null")
    except (OSError, ValueError, subprocess.TimeoutExpired):
        return False, ""
    if isinstance(messages, dict):
        messages = messages.get("data")
    answered = False
    for message in messages if isinstance(messages, list) else []:
        if not isinstance(message, dict):
            continue
        if message.get("type") == "user":
            end = typed_turn_end(str(message.get("text") or ""))
            if end is not None:
                return answered, end
        for part in message.get("content") or []:
            if (isinstance(part, dict) and part.get("type") == "tool" and part.get("name") == OC_ASK_USER
                    and (part.get("state") or {}).get("status") == "completed"):
                answered = True
    return answered, ""


def failing_checks(command: str) -> list[str]:
    """Names of the failing checks of the PR that `gh pr merge` targets; [] when unknown."""
    try:
        argv = shlex.split(command[MERGE_RE.search(command).start():].split("&&")[0]
                           .split(";")[0].split("|")[0])
    except (ValueError, AttributeError):
        return []
    target, repo, i = [], [], 3
    while i < len(argv):
        arg = argv[i]
        if arg in ("-R", "--repo") and i + 1 < len(argv):
            repo = ["--repo", argv[i + 1]]
            i += 2
            continue
        if arg.startswith("--repo="):
            repo = ["--repo", arg.split("=", 1)[1]]
        elif not arg.startswith("-") and not target:
            target = [arg]
        i += 1
    try:
        out = subprocess.run(["gh", "pr", "checks", *target, *repo, "--json", "name,bucket"],
                             capture_output=True, text=True, timeout=20)
        checks = json.loads(out.stdout or "[]")
    except (OSError, ValueError, subprocess.TimeoutExpired):
        return []
    return [c.get("name", "?") for c in checks if c.get("bucket") == "fail"]


def touches_allow_file(tool: str, tool_input: dict) -> bool:
    if tool == "Patch":
        # any mention: a patch can also rename or move a file onto it (`*** Move to:`)
        return ALLOW_FILE in str(tool_input.get("patch", "")).casefold()
    if tool in ("Write", "Edit", "MultiEdit"):
        return Path(str(tool_input.get("file_path", ""))).name.casefold() == ALLOW_FILE
    if tool in READ_ONLY_TOOLS:
        return False
    if tool != "Bash":
        # an unknown tool that names the file in any field is treated as touching it
        return ALLOW_FILE in json.dumps(tool_input, default=str).casefold()
    command = str(tool_input.get("command", ""))
    if "SECRET_SCAN_DISABLE" in command:
        return True
    return ALLOW_FILE in command.casefold() and not READ_ONLY_RE.match(command)


def opencode_call(tool: str, tool_input: dict) -> tuple[str, dict]:
    """An OpenCode tool call in the Claude Code names this guard checks."""
    if tool in OC_SHELL_TOOLS:
        return "Bash", {"command": tool_input.get("command", "")}
    if tool in OC_FILE_TOOLS:
        return "Write", {"file_path": tool_input.get("path") or tool_input.get("filePath", "")}
    if tool in OC_PATCH_TOOLS:
        return "Patch", {"patch": tool_input.get("patchText", "")}
    return tool, tool_input


def pretooluse_reason(payload: dict, harness: str = "claude-code") -> str | None:
    """The refusal for a PreToolUse payload, or None. The turn is read only when a call
    needs it (pretool-guards.py and the Antigravity hook call this too)."""
    tool = payload.get("tool_name", "")
    tool_input = payload.get("tool_input") or {}
    if harness == "opencode":
        tool, tool_input = opencode_call(tool, tool_input)
        reader = lambda: opencode_turn(str(payload.get("session_id", "")))  # noqa: E731
    elif harness == "antigravity":
        reader = lambda: agy_turn(str(payload.get("transcript_path", "")))  # noqa: E731
    else:
        reader = lambda: claude_turn(str(payload.get("transcript_path", "")))  # noqa: E731
    command = str(tool_input.get("command", "")) if tool == "Bash" else ""

    if touches_allow_file(tool, tool_input) and not reader()[0]:
        return ("⛔ guard: bypassing the secret scan (.secret-scan-allow or "
                "SECRET_SCAN_DISABLE) is a guard skip. Ask the user through ask-user "
                "first, naming the flagged lines; run it only after a yes.")
    if command and MERGE_RE.search(command):
        failed = failing_checks(command)
        if failed:
            answered, typed = reader()
            if not answered and not merge_ordered(typed, failed):
                return ("⛔ guard: this PR has failing checks: " + ", ".join(failed[:8]) +
                        ". Merging with red checks is a guard skip. Ask the user through "
                        "ask-user first, naming the checks and the risk. Only a typed "
                        "order that names the merge ('merge with red', 'merge it as is') "
                        "counts; another chat reply is never permission.")
    return None


def main() -> int:
    harness = sys.argv[sys.argv.index("--harness") + 1] if "--harness" in sys.argv[:-1] else "claude-code"
    try:
        payload = json.load(sys.stdin)
    except (json.JSONDecodeError, ValueError):
        return 0
    reason = pretooluse_reason(payload, harness)
    if reason:
        sys.stderr.write(reason + "\n")
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main())
