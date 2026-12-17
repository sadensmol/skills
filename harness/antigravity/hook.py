#!/usr/bin/env python3
"""Antigravity (`agy`) hook handlers for this repository, registered in
`~/.gemini/config/hooks.json` by `harness/antigravity/install.sh`.

    hook.py router        PreInvocation: at the start of each user turn
                          (invocationNum 0), inject the full router, this
                          harness's runtime file and the quote rule.
    hook.py secret-scan   PreToolUse on run_command: run the plugin's secret scan
                          on a `git commit` and deny it on a finding.

Same jobs as the Claude Code plugin's `skill-activation.sh` and `secret-scan.py
--pretooluse`. The contract differs: `agy` sends camelCase JSON on stdin, runs the
handler in the folder of `hooks.json` (the session folder is the payload's `cwd`),
and parses stdout strictly, so every path prints exactly one valid JSON object and
an unknown key is never written. A failure prints `{}`: a broken hook must not
block the session.

Nothing here is machine- or workspace-specific: the repository comes from this
file's own location and the namespace from the marketplace manifest.
"""

import json
import os
import re
import subprocess
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
REPO = HERE.parent.parent
RUNTIME = HERE / "antigravity.md"
FRESH = re.compile(r"^[A-Za-z ]+: your context was cleared on purpose")
QUOTE_RULE = (
    "QUOTE THE QUESTION (HARD RULE, instructions/AGENTS.md): start your chat reply with a quote "
    'of the user message it answers: > <their words, verbatim; shorten a long one with "…">.'
)


def namespace() -> str:
    try:
        return json.loads((REPO / ".claude-plugin" / "marketplace.json").read_text())["name"]
    except (OSError, ValueError, KeyError):
        return "sadensmol"


def router_file(ns: str) -> Path | None:
    for candidate in (
        REPO / "skills" / "router" / "SKILL.md",
        Path.home() / ".agents" / "skills" / ns / "router" / "SKILL.md",
    ):
        if candidate.is_file():
            return candidate
    return None


def runtime_block() -> str:
    if not RUNTIME.is_file():
        return ""
    return (
        "\n--- Runtime contract for this harness (how to background, spawn, ask, isolate) ---\n\n"
        + RUNTIME.read_text()
    )


def router_text(payload: dict) -> str:
    ns = namespace()
    if FRESH.match(payload.get("lastUserInput") or ""):
        return (
            "TASK FRESH START: no routing pass for this prompt (sadensmol-router → Rules → Task fresh "
            "start). Load only the skills this prompt names, and any other skill only when a step of "
            "its work needs it.\n" + runtime_block() + "\n" + QUOTE_RULE
        )
    router = router_file(ns)
    parts = [
        '<SKILL_ACTIVATION_REQUIRED priority="override-default-behavior">\n',
        f"EXTREMELY IMPORTANT: The {ns}-router rules are reproduced IN FULL below and are therefore "
        "ALWAYS in context. Evaluate them against the current cwd and prompt NOW, and load (read the "
        "SKILL.md from the skill list) EVERY downstream skill they name that is not already loaded — "
        "BEFORE reading files, editing, running tools, or answering. A different router having run is "
        "NOT this router having run; never assume routing is already handled or was cached.\n",
    ]
    if router:
        parts.append(f"(`references/…` paths below are relative to {router.resolve().parent})\n")
        parts.append(router.read_text())
    else:
        parts.append(
            f"router SKILL.md not found in any install location — load `{ns}-router` from the skill "
            "list now if it is not already loaded."
        )
    parts.append(runtime_block())
    parts.append("\n</SKILL_ACTIVATION_REQUIRED>\n")
    parts.append(QUOTE_RULE)
    return "\n".join(parts)


def cmd_router(payload: dict) -> dict:
    if payload.get("invocationNum", 0) != 0:
        return {}
    return {"injectSteps": [{"systemMessage": {"systemMessage": router_text(payload)}}]}


def cmd_secret_scan(payload: dict) -> dict:
    call = payload.get("toolCall") or {}
    if call.get("name") != "run_command":
        return {}
    command = (call.get("args") or {}).get("CommandLine", "")
    if not re.search(r"\bgit(\s+-[Cc]\s+\S+)*\s+commit\b", command):
        return {}
    scanner = REPO / "plugin" / "hooks" / "secret-scan.py"
    if not scanner.is_file():
        return {}
    claude_payload = json.dumps({"tool_name": "Bash", "tool_input": {"command": command}})
    cwd = payload.get("cwd") or os.getcwd()
    try:
        run = subprocess.run(
            [sys.executable, "-I", str(scanner), "--pretooluse"],
            input=claude_payload, capture_output=True, text=True, cwd=cwd, timeout=25,
        )
    except (OSError, subprocess.SubprocessError):
        return {}
    if run.returncode == 2:
        reason = (run.stderr or run.stdout).strip() or "secret scan found a possible secret"
        return {"decision": "deny", "reason": reason}
    return {}


def main() -> int:
    mode = sys.argv[1] if len(sys.argv) > 1 else ""
    try:
        payload = json.load(sys.stdin)
        if not isinstance(payload, dict):
            payload = {}
    except (ValueError, OSError):
        payload = {}
    try:
        out = {"router": cmd_router, "secret-scan": cmd_secret_scan}.get(mode, lambda _p: {})(payload)
    except Exception:  # a hook must never break the session
        out = {}
    sys.stdout.write(json.dumps(out))
    return 0


if __name__ == "__main__":
    sys.exit(main())
