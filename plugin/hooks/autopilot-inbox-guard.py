#!/usr/bin/env python3
"""Autopilot control room guard: the session `auto main` must always have an inbox waiter.

The owner's Slack messages reach the control room only through `autopilot inbox wait`. The waiter ends after each
line, and a /clear or a long task makes the session forget to start it again. This hook sees that on every prompt,
after every tool call and at the end of a turn, and tells the session to start it. It does nothing in any other session.

A session's name is kept for NAME_SECONDS in the temp folder, so a session that is not the control room costs one
`agtermctl tree` a minute and never a process scan. A session renamed to `auto main` is seen within that time.
"""
import json
import os
import re
import subprocess
import sys
import stat
import time
from pathlib import Path

CONTROL_ROOM = "auto main"
NAME_SECONDS = 60

TEXT = (
    "AUTOPILOT CONTROL ROOM: this session is `auto main` and has NO inbox waiter, so the owner's Slack messages get "
    "no answer. Before anything else: 1) start `autopilot inbox wait` as a background shell with no timeout; 2) if the "
    "last waiter printed a line that you did not handle yet, handle it now, before any other work; 3) when its rules "
    "are not in your context, load the skill sadensmol-autopilot and read its references/control-room.md (Inbox, "
    "Requests, Test replies)."
)


def run(*cmd):
    return subprocess.run(cmd, capture_output=True, text=True, timeout=5, check=True).stdout


def processes():
    """pid -> (ppid, argv)"""
    table = {}
    for line in run("ps", "-eww", "-o", "pid=,ppid=,args=").splitlines():
        pid, ppid, *argv = line.split()
        table[int(pid)] = (int(ppid), argv)
    return table


def ancestors(table, pid):
    while pid in table and pid > 1:
        yield pid
        pid = table[pid][0]


def is_program(argv, *words):
    return len(argv) >= len(words) and os.path.basename(argv[0]) == words[0] and tuple(argv[1:len(words)]) == words[1:]


def has_waiter(table, agent):
    for pid, (_, argv) in table.items():
        if is_program(argv, "autopilot", "inbox", "wait") and "--run" not in argv and agent in ancestors(table, pid):
            return True
    return False


def session_name(session):
    tree = json.loads(run("agtermctl", "tree", "--json"))["result"]["tree"]
    for workspace in tree["workspaces"]:
        for s in workspace.get("sessions", []):
            if s.get("id") == session:
                return s.get("name")
    return None


def name_file(session):
    # a per-user cache folder, never the shared temp folder: no other user can plant a link there
    base = Path(os.environ.get("XDG_CACHE_HOME") or Path.home() / ".cache")
    return base / "autopilot-inbox-guard" / re.sub(r"[^\w.-]", "_", session)


def known_name(session):
    """The session's name, from the kept copy when it is fresh, else from agterm; None when agterm cannot tell."""
    kept = name_file(session)
    try:
        st = kept.lstat()
        if stat.S_ISREG(st.st_mode) and st.st_uid == os.getuid() and time.time() - st.st_mtime < NAME_SECONDS:
            fd = os.open(kept, os.O_RDONLY | os.O_NOFOLLOW)
            with os.fdopen(fd, encoding="utf-8") as fh:
                return fh.read()
    except OSError:
        pass
    try:
        name = session_name(session) or ""
    except (OSError, subprocess.SubprocessError, ValueError, KeyError, TypeError):
        return None
    try:
        kept.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        fd = os.open(kept, os.O_WRONLY | os.O_CREAT | os.O_TRUNC | os.O_NOFOLLOW, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            fh.write(name)
    except OSError:
        pass
    return name


def main():
    event = json.load(sys.stdin)
    session = os.environ.get("AGTERM_SESSION_ID")
    # a subagent's tool calls are not the control room's
    if not session or event.get("agent_id") or "/.autopilot-runs/" in (event.get("cwd") or "") + "/":
        return
    name = known_name(session)
    if name is not None and name != CONTROL_ROOM:
        return
    table = processes()
    if not any(is_program(argv, "autopilot", "supervise") for _, argv in table.values()):
        return
    # the agent process of this session: Claude Code, or Antigravity through harness/antigravity/hook.py
    agent = next((p for p in ancestors(table, os.getppid())
                  if is_program(table[p][1], "claude") or is_program(table[p][1], "agy")), None)
    if agent is None or has_waiter(table, agent) or (name or session_name(session)) != CONTROL_ROOM:
        return
    name = event.get("hook_event_name")
    if name == "Stop":
        # one block per turn: a session that cannot start the waiter must not loop
        if not event.get("stop_hook_active"):
            print(json.dumps({"decision": "block", "reason": TEXT}))
        return
    print(json.dumps({"hookSpecificOutput": {"hookEventName": name, "additionalContext": TEXT}}))


if __name__ == "__main__":
    try:
        main()
    except Exception as err:  # a broken guard must never block a session
        print(f"autopilot inbox guard: {err}", file=sys.stderr)
