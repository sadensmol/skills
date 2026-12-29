#!/usr/bin/env python3
"""Mark a command that the guards already refused.

    printf '%s' '{"command": "...", "reason": "..."}' | python3 -I guard-repeat.py --note

An agent that runs a refused command again unchanged only gets the same refusal: a wasted
turn (retro 2026-12-26: the same guard refusals came back up to 9 times). Every guard front
door (`pretool-guards.py` for Claude Code and Antigravity, each OpenCode guard plugin) passes
its refusal through `note()`. The first refusal of a command goes out as it is. A repeat in the
last hour gets a first line that says so and tells the agent to fix the cause first.

The state file keeps only a hash of each command, its count and times, never the command
(`$XDG_STATE_HOME/sadensmol/guard-refusals.json`, else `~/.local/state/…`, mode 600).
On any error the reason goes out unchanged.
"""
from __future__ import annotations

import hashlib
import json
import os
import sys
import time
from pathlib import Path

WINDOW = 3600


def state_file() -> Path:
    base = os.environ.get("XDG_STATE_HOME") or str(Path.home() / ".local" / "state")
    return Path(base) / "sadensmol" / "guard-refusals.json"


def note(command: str, reason: str, now: float | None = None) -> str:
    """Record this refusal; return the reason, with a repeat line first when the same command
    was refused before within the window."""
    if not command.strip() or not reason:
        return reason
    now = time.time() if now is None else now
    path = state_file()
    try:
        data = json.loads(path.read_text())
        if not isinstance(data, dict):
            data = {}
    except (OSError, ValueError):
        data = {}
    data = {k: v for k, v in data.items() if isinstance(v, dict) and now - v.get("last", 0) < WINDOW}
    key = hashlib.sha256(command.strip().encode()).hexdigest()
    entry = data.get(key) or {"count": 0, "first": now}
    entry["count"] = int(entry.get("count", 0)) + 1
    entry["last"] = now
    data[key] = entry
    try:
        path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
        tmp = path.with_suffix(".tmp")
        fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        with os.fdopen(fd, "w") as fh:
            json.dump(data, fh)
        os.replace(tmp, path)
    except OSError:
        pass
    if entry["count"] < 2:
        return reason
    minutes = max(1, round((now - entry["first"]) / 60))
    return (f"⛔ repeat: the guards refused this exact command {entry['count']} times in the last {minutes} min, "
            "and will refuse it again. Fix the cause the reason below names, or take another way; "
            "never run it unchanged.\n\n" + reason)


def main() -> int:
    raw = sys.stdin.read()
    try:
        payload = json.loads(raw)
        reason = str(payload.get("reason") or "")
        print(note(str(payload.get("command") or ""), reason))
    except Exception:  # noqa: BLE001 — never lose the refusal
        try:
            print(json.loads(raw).get("reason", ""))
        except Exception:  # noqa: BLE001
            pass
    return 0


if __name__ == "__main__":
    sys.exit(main())
