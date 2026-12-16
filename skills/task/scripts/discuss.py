#!/usr/bin/env python3
"""`/task discuss`: a clean side chat in a popup over the task session.

The popup is a fresh, clean Claude Code chat: no hooks, plugins, MCP servers or skills,
and none of the main conversation. It talks to the main agent only through this script:

  context  read the main agent's conversation (user and assistant text only), read-only
  ask      put one question to the main agent and wait for its reply
  reply    (main agent) answer a popup question
  done     send the action points to the main agent and close the popup

Usage:
  python3 discuss.py open [--base DIR] [--topic TEXT] [--session ID] [--dry-run]
  python3 discuss.py context --state FILE [--last N] [--grep REGEX]
  python3 discuss.py ask --state FILE [--timeout SECONDS] QUESTION
  python3 discuss.py reply --state FILE --q K (--stdin | TEXT)
  python3 discuss.py done --state FILE [--none]

State lives in <worktree-base>/.task-discuss/: <n>.json (addresses), <n>.md (the action
points), <n>/q<k>.md and <n>/a<k>.md (questions and replies). See references/discuss.md.
"""
from __future__ import annotations

import argparse
import contextlib
import fcntl
import json
import os
import re
import shlex
import subprocess
import sys
import time
import uuid
from pathlib import Path

DIR = ".task-discuss"
SIZE_PERCENT = "85"
HERE = Path(__file__).resolve()
REFERENCE = HERE.parent.parent / "references" / "discuss.md"
POPUP_PROMPT = HERE.parent.parent / "references" / "discuss-popup.md"
MAX_QUESTION = 800      # one typed line; longer text goes to the question file only
MAX_MESSAGE = 2000      # per message printed by `context`


class DiscussError(Exception):
    pass


def find_base(start: Path) -> Path:
    """The worktree base `<root>/.worktrees/<branch>` above `start`, else `start`."""
    parts = start.resolve().parts
    if ".worktrees" in parts:
        i = parts.index(".worktrees")
        if i + 1 < len(parts):
            return Path(*parts[: i + 2])
    return start.resolve()


def ctl(socket: str | None, *args: str) -> str:
    command = [os.environ.get("AGTERMCTL", "agtermctl"), *args]
    if socket:
        command += ["--socket", socket]
    result = subprocess.run(command, capture_output=True, text=True, timeout=30, check=False)
    if result.returncode != 0:
        detail = result.stderr.strip() or result.stdout.strip()
        raise DiscussError(f"agtermctl {' '.join(args)}: {detail}")
    return result.stdout.strip()


def exclude_from_git(base: Path) -> None:
    """Keep .task-discuss/ out of `git status` when the worktree base is itself a repo."""
    result = subprocess.run(["git", "-C", str(base), "rev-parse", "--show-toplevel",
                             "--git-path", "info/exclude"],
                            capture_output=True, text=True, check=False)
    if result.returncode != 0:
        return
    top, exclude = result.stdout.splitlines()[:2]
    if Path(top).resolve() != base.resolve():
        return
    path = Path(exclude) if Path(exclude).is_absolute() else base / exclude
    path.parent.mkdir(parents=True, exist_ok=True)
    lines = path.read_text().splitlines() if path.exists() else []
    if f"/{DIR}/" not in lines:
        path.write_text("\n".join([*lines, f"/{DIR}/"]) + "\n")


def next_number(folder: Path) -> int:
    used = [int(p.stem) for p in folder.glob("*.json") if p.stem.isdigit()]
    return max(used, default=0) + 1


def claude_transcript(session_id: str) -> str | None:
    root = Path(os.environ.get("CLAUDE_CONFIG_DIR") or Path.home() / ".claude") / "projects"
    found = sorted(root.glob(f"*/{session_id}.jsonl"))
    return str(found[0]) if found else None


def latest_opencode_session(base: Path) -> str | None:
    try:
        # v2 lists the sessions of the project of the cwd
        out = subprocess.run(["opencode", "session", "list", "--format", "json", "-n", "50"],
                             cwd=base, capture_output=True, text=True, timeout=30,
                             check=False).stdout
        sessions = json.loads(out or "[]")
    except (OSError, subprocess.TimeoutExpired, json.JSONDecodeError):
        return None
    mine = [x for x in sessions if isinstance(x, dict)
            and Path(x.get("directory", "")).resolve() == base.resolve()]
    return max(mine, key=lambda x: x.get("updated", 0))["id"] if mine else None


def detect_main(base: Path, session: str | None) -> tuple[str, str]:
    """The main agent's harness and conversation id."""
    claude_id = os.environ.get("CLAUDE_CODE_SESSION_ID")
    if claude_id and not os.environ.get("OPENCODE"):
        return "claude", session or claude_id
    if os.environ.get("OPENCODE"):
        sid = session or latest_opencode_session(base)
        if not sid:
            raise DiscussError("no OpenCode session found for this worktree: pass --session")
        return "opencode", sid
    raise DiscussError("not inside Claude Code or OpenCode: run /task discuss from the "
                       "task agent")


# ---- the main conversation, as plain chat -------------------------------------------

NOISE = ("<system-reminder>", "SKILL_ACTIVATION", "<command-", "<local-command",
         "<task-notification>", "Base directory for this skill")


def text_of(content: object) -> str:
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return "\n".join(x.get("text", "") for x in content
                         if isinstance(x, dict) and x.get("type") == "text")
    return ""


def claude_messages(path: str) -> list[tuple[str, str]]:
    out = []
    with open(path, errors="ignore") as fh:
        for line in fh:
            try:
                d = json.loads(line)
            except json.JSONDecodeError:
                continue
            role = d.get("type")
            if role not in ("user", "assistant") or d.get("isMeta") or d.get("isSidechain"):
                continue
            text = text_of((d.get("message") or {}).get("content")).strip()
            if text and not text.startswith(NOISE):
                out.append((role, text))
    return out


def opencode_messages(session: str) -> list[tuple[str, str]]:
    """The user and assistant texts of an OpenCode 2 session export, oldest first."""
    command = ["opencode", "session", "export", session]
    try:
        result = subprocess.run(command, capture_output=True, text=True, timeout=60,
                                check=False)
    except (OSError, subprocess.TimeoutExpired) as exc:
        raise DiscussError(f"{' '.join(command)}: {exc}") from exc
    if result.returncode != 0:
        raise DiscussError(f"{' '.join(command)}: {(result.stderr or result.stdout).strip()}")
    try:
        data = json.loads(result.stdout)
    except json.JSONDecodeError as exc:
        raise DiscussError(f"{' '.join(command)}: {exc}") from exc
    return export_messages(data)


def export_messages(data: dict) -> list[tuple[str, str]]:
    """A user message holds `text`; an assistant message holds `content[]` items, of
    which the `text` ones are its answer (tool calls, reasoning and notices are not)."""
    out = []
    for m in data.get("messages", []):
        role = m.get("type")
        if role == "user":
            text = str(m.get("text") or "").strip()
        elif role == "assistant":
            text = text_of(m.get("content")).strip()
        else:
            continue
        if text and not text.startswith(NOISE):
            out.append((role, text))
    return out


def main_messages(state: dict) -> list[tuple[str, str]]:
    if state["harness"] == "claude":
        path = state.get("main_transcript") or claude_transcript(state["main_conversation"])
        if not path:
            raise DiscussError("the main conversation's transcript was not found")
        return claude_messages(path)
    return opencode_messages(state["main_conversation"])


# ---- commands -------------------------------------------------------------------------

def popup_command(state_file: Path, folder: Path, topic: str, popup_id: str) -> str:
    """The overlay's shell line: a clean Claude chat. `watch` does the wrap-up."""
    allowed = ["Read", "Grep", "Glob", "AskUserQuestion",
               f"Edit(/{folder}/**)",            # `//` makes the path absolute
               f"Bash(python3 {HERE}:*)"]
    first = (f"State: {state_file}. Topic: "
             f"{topic or '(none: ask me what to discuss)'}")
    argv = ["claude", "--session-id", popup_id,
            # clean: no user/project settings (hooks, plugins), no MCP, no skills
            "--setting-sources", "", "--strict-mcp-config", "--mcp-config",
            '{"mcpServers":{}}', "--disable-slash-commands",
            "--tools", "Read,Grep,Glob,Bash,Edit,Write,AskUserQuestion",
            "--permission-mode", "default", "--allowedTools", *allowed,
            "--append-system-prompt-file", str(POPUP_PROMPT),
            "--", first]
    return "exec zsh -lc " + shlex.quote(shlex.join(argv))


def load_state(path: str) -> tuple[Path, dict]:
    state_file = Path(path)
    return state_file, json.loads(state_file.read_text())


def type_line(state: dict, line: str) -> None:
    """Type one line into the main agent's pane; it queues there like a user message."""
    ctl(state.get("agterm_socket"), "session", "type", line.replace("\n", " ") + "\n",
        "--target", state["agterm_session"], "--pane-id", state["agterm_pane_id"])


def cmd_open(args: argparse.Namespace) -> int:
    main_session = os.environ.get("AGTERM_SESSION_ID")
    pane_id = os.environ.get("AGTERM_PANE_ID")
    if not (main_session and pane_id) and not args.dry_run:
        raise DiscussError("You need to run Claude inside agterm first.")
    base = find_base(Path(args.base) if args.base else Path.cwd())
    harness, session = detect_main(base, args.session)
    folder = (base / DIR).resolve()
    folder.mkdir(parents=True, exist_ok=True)
    exclude_from_git(base)
    n = next_number(folder)
    state_file = folder / f"{n}.json"
    state = {
        "n": n,
        "base": str(base),
        "topic": args.topic or "",
        "harness": harness,
        "main_conversation": session,
        "main_transcript": claude_transcript(session) if harness == "claude" else None,
        "agterm_session": main_session,
        "agterm_pane_id": pane_id,
        "agterm_socket": os.environ.get("AGTERM_SOCKET"),
        "actions": str(folder / f"{n}.md"),
        "script": str(HERE),
        "popup_conversation": str(uuid.uuid4()),
    }
    state_file.write_text(json.dumps(state, indent=2) + "\n")
    command = popup_command(state_file, folder, args.topic or "", state["popup_conversation"])
    if args.dry_run:
        print(json.dumps({**state, "command": command}, indent=2))
        return 0
    try:
        # the caller's cwd: a trusted folder, so Claude shows no trust prompt
        ctl(state["agterm_socket"], "session", "overlay", "open", command,
            "--cwd", str(Path.cwd()), "--size-percent", SIZE_PERCENT,
            "--target", main_session)
    except DiscussError:
        state_file.unlink(missing_ok=True)
        raise
    # detached, so it outlives this command, the overlay and a closed popup
    log = open(folder / f"{n}.log", "a")
    subprocess.Popen([sys.executable, str(HERE), "watch", "--state", str(state_file)],
                     stdin=subprocess.DEVNULL, stdout=log, stderr=log,
                     start_new_session=True, cwd=str(Path.cwd()))
    print(f"discussion #{n} open in a popup over this session; state {state_file}")
    return 0


def cmd_context(args: argparse.Namespace) -> int:
    _, state = load_state(args.state)
    messages = main_messages(state)
    if args.grep:
        pattern = re.compile(args.grep, re.IGNORECASE)
        messages = [m for m in messages if pattern.search(m[1])]
    for role, text in messages[-args.last:]:
        if len(text) > MAX_MESSAGE:
            text = text[:MAX_MESSAGE] + " …[cut]"
        print(f"--- {role}\n{text}\n")
    if not messages:
        print("(no matching messages)")
    return 0


def cmd_ask(args: argparse.Namespace) -> int:
    state_file, state = load_state(args.state)
    question = " ".join(args.question).strip()
    if not question:
        raise DiscussError("empty question")
    qdir = state_file.parent / str(state["n"])
    qdir.mkdir(exist_ok=True)
    k = len(list(qdir.glob("q*.md"))) + 1
    (qdir / f"q{k}.md").write_text(question + "\n")
    answer = qdir / f"a{k}.md"
    short = question if len(question) <= MAX_QUESTION else question[:MAX_QUESTION] + " …"
    type_line(state, (f"task discuss #{state['n']} question q{k}: {short} | Full text: "
                      f"{qdir / f'q{k}.md'}. Answer briefly with: python3 {HERE} reply "
                      f"--state {state_file} --q {k} --stdin ({REFERENCE}, section "
                      f"Questions from the popup)"))
    deadline = time.time() + args.timeout
    while time.time() < deadline:
        if answer.is_file() and answer.read_text().strip():
            print(answer.read_text().strip())
            return 0
        time.sleep(3)
    print(f"no reply from the main agent in {args.timeout}s; it may be busy. Its reply "
          f"will land in {answer}: read it later.", file=sys.stderr)
    return 3


def cmd_reply(args: argparse.Namespace) -> int:
    state_file, state = load_state(args.state)
    text = sys.stdin.read() if args.stdin else " ".join(args.text)
    if not text.strip():
        raise DiscussError("empty reply")
    qdir = state_file.parent / str(state["n"])
    if not (qdir / f"q{args.q}.md").is_file():
        raise DiscussError(f"no question q{args.q} in discussion #{state['n']}")
    tmp = qdir / f"a{args.q}.md.tmp"
    tmp.write_text(text.strip() + "\n")
    tmp.replace(qdir / f"a{args.q}.md")
    return 0


def cmd_done(args: argparse.Namespace) -> int:
    state_file, state = load_state(args.state)
    with state_lock(state_file):
        state = json.loads(state_file.read_text())
        if state.get("closed"):
            raise DiscussError(f"discussion #{state['n']} is already closed")
        done_locked(args, state_file, state)
    # closing the overlay ends the popup's own agent: the last step
    ctl(state.get("agterm_socket"), "session", "overlay", "close",
        "--target", state["agterm_session"])
    return 0


def done_locked(args: argparse.Namespace, state_file: Path, state: dict) -> None:
    if not args.none:
        actions = Path(state["actions"])
        if not actions.is_file() or not actions.read_text().strip():
            raise DiscussError(f"write the action points to {actions} first")
        type_line(state, (f"task discuss #{state['n']} decided: apply the action points in "
                          f"{actions} ({REFERENCE}, section Back in the main session)"))
    state["closed"] = "none" if args.none else "sent"
    state_file.write_text(json.dumps(state, indent=2) + "\n")


SUMMARY_PROMPT = """Below is a side discussion between a user and an assistant about a task.
Write its record for the main task agent, in exactly this markdown shape, and nothing else:

# Discussion #{n} — <topic in a few words>

## Summary
<2-3 lines: what was discussed and concluded>

## User decisions (verbatim)
- "<the user's words>" — <what it decides>

## Questions and answers
- Q: "<the user's question, verbatim>" — A: <the answer, one line>

## Action points
1. <one concrete action the user asked for or agreed to: what to change, where, why>

Rules: only what the user said or agreed to; never invent actions. Leave out an empty
section, except Action points: write "None." when the user asked for nothing.

The discussion:
"""


def popup_chat(state: dict) -> list[tuple[str, str]]:
    path = claude_transcript(state.get("popup_conversation", ""))
    if not path:
        return []
    chat = claude_messages(path)
    # the first message is the generated `State: ... Topic: ...` line, not the user's
    return chat[1:] if chat and chat[0][1].startswith("State: ") else chat


def write_record(state: dict, chat: list[tuple[str, str]]) -> None:
    text = "\n\n".join(f"{role.upper()}: {body}" for role, body in chat)
    result = subprocess.run(
        ["claude", "-p", "--setting-sources", "", "--strict-mcp-config", "--mcp-config",
         '{"mcpServers":{}}', "--disable-slash-commands", "--tools", "",
         "--no-session-persistence", "--", SUMMARY_PROMPT.format(n=state["n"]) + text],
        capture_output=True, text=True, timeout=300, stdin=subprocess.DEVNULL, check=False)
    record = result.stdout.strip()
    if result.returncode != 0 or not record.startswith("#"):
        # never lose the discussion: hand over the raw chat instead
        record = (f"# Discussion #{state['n']}\n\nThe summary failed "
                  f"({result.stderr.strip()[:200]}). The raw chat follows; read it and "
                  f"apply only what the user decided.\n\n{text}")
    Path(state["actions"]).write_text(record + "\n")


@contextlib.contextmanager
def state_lock(state_file: Path):
    """One closer at a time: `done` in the popup and the watcher never both send."""
    with open(state_file.with_suffix(".lock"), "w") as fh:
        fcntl.flock(fh, fcntl.LOCK_EX)
        yield


def popup_pid(state: dict) -> str | None:
    out = subprocess.run(["pgrep", "-f", f"^claude --session-id {state['popup_conversation']}"],
                         capture_output=True, text=True, check=False).stdout.split()
    return out[0] if out else None


def cmd_watch(args: argparse.Namespace) -> int:
    """Wait until the popup's Claude ends, however it ends, then `finish`."""
    _, state = load_state(args.state)
    deadline = time.time() + 120
    while not popup_pid(state):
        if time.time() > deadline:
            print("the popup's Claude never started", file=sys.stderr)
            break
        time.sleep(1)
    while popup_pid(state):
        time.sleep(2)
    return cmd_finish(args)


def cmd_finish(args: argparse.Namespace) -> int:
    """After the popup's Claude ended without `done`: record the chat and send it."""
    state_file = Path(args.state)
    with state_lock(state_file):
        return finish_locked(state_file)


def finish_locked(state_file: Path) -> int:
    state = json.loads(state_file.read_text())
    if state.get("closed"):
        return 0
    chat = popup_chat(state)
    if not any(role == "user" for role, _ in chat):
        state["closed"] = "empty"
        state_file.write_text(json.dumps(state, indent=2) + "\n")
        return 0
    actions = Path(state["actions"])
    if not (actions.is_file() and actions.read_text().strip()):
        write_record(state, chat)
    type_line(state, (f"task discuss #{state['n']} decided: apply the action points in "
                      f"{actions} ({REFERENCE}, section Back in the main session)"))
    state["closed"] = "sent"
    state_file.write_text(json.dumps(state, indent=2) + "\n")
    return 0


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    sub = parser.add_subparsers(dest="command", required=True)
    op = sub.add_parser("open", help="open the discussion popup over the task session")
    op.add_argument("--base", help="the worktree base (default: from the cwd)")
    op.add_argument("--topic", default="", help="what to discuss, in the user's words")
    op.add_argument("--session", help="the main conversation id (default: the caller's)")
    op.add_argument("--dry-run", action="store_true", help="print the state and command only")
    op.set_defaults(func=cmd_open)
    cx = sub.add_parser("context", help="read the main agent's conversation (text only)")
    cx.add_argument("--state", required=True)
    cx.add_argument("--last", type=int, default=20, help="the last N messages (default 20)")
    cx.add_argument("--grep", help="only messages matching this regex (case-insensitive)")
    cx.set_defaults(func=cmd_context)
    ask = sub.add_parser("ask", help="ask the main agent one question and wait for the reply")
    ask.add_argument("--state", required=True)
    ask.add_argument("--timeout", type=int, default=600, help="seconds to wait (default 600)")
    ask.add_argument("question", nargs="+")
    ask.set_defaults(func=cmd_ask)
    rep = sub.add_parser("reply", help="(main agent) answer a popup question")
    rep.add_argument("--state", required=True)
    rep.add_argument("--q", type=int, required=True)
    rep.add_argument("--stdin", action="store_true")
    rep.add_argument("text", nargs="*")
    rep.set_defaults(func=cmd_reply)
    done = sub.add_parser("done", help="send the action points back and close the popup")
    done.add_argument("--state", required=True)
    done.add_argument("--none", action="store_true", help="close with no action points")
    done.set_defaults(func=cmd_done)
    wat = sub.add_parser("watch", help="(detached) wait for the popup to end, then finish")
    wat.add_argument("--state", required=True)
    wat.set_defaults(func=cmd_watch)
    fin = sub.add_parser("finish", help="record and send a chat that ended without done")
    fin.add_argument("--state", required=True)
    fin.set_defaults(func=cmd_finish)
    args = parser.parse_args(argv)
    try:
        return args.func(args)
    except DiscussError as exc:
        print(f"discuss.py: {exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
