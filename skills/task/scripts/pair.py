#!/usr/bin/env python3
"""Message bus between the writer and the reviewer of a task in pair mode.

The protocol both agents follow is in ../pair.md. Every message is one JSON line of
<worktree-base>/.pair/bus.jsonl; .pair/bus-state.json holds the read cursors and the
held FYIs. A Claude Code or Antigravity (`agy`) agent receives through a `wait` that wakes
on each append (kqueue); an OpenCode agent gets each batch as a prompt through the OpenCode
2 server, and the server's event stream tells the waiting side when the reviewer stops
without a reply.
"""

from __future__ import annotations

import argparse
import atexit
import concurrent.futures
import contextlib
import fcntl
import functools
import hashlib
import http.client
import io
import json
import os
import queue
import re
import secrets
import select
import shlex
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
from collections.abc import Iterable, Iterator
from pathlib import Path

ROLES = ("writer", "reviewer")
KINDS = ("claude", "opencode", "antigravity")
# the kinds that receive through `pair.py wait` (a background command) and the pair hooks;
# an Antigravity agent gets the Claude-shaped hook payloads from harness/antigravity/hook.py
WAITER_KINDS = ("claude", "antigravity")
# the process name of each kind, as agterm lists the foreground command of a pane
PROCESS_NAMES = {"claude": "claude", "opencode": "opencode", "antigravity": "agy"}
KIND_LABELS = {"claude": "Claude Code", "opencode": "OpenCode", "antigravity": "Antigravity"}
# how each waiter kind starts the wait as a background command (its harness runtime file)
BACKGROUND_HOW = {"claude": "with the Bash tool and run_in_background",
                  "antigravity": "with run_command and WaitMsBeforeAsync 500, so it goes on "
                                 "as a background task"}
PANES = {"writer": "left", "reviewer": "right"}
USER_SAID_LABEL = ("The user said to the {role} (context only, never send an ack: a STOP: "
                   "only when its answer or change is wrong):")
USER_SAID_THREAD_LABEL = ("The user said to the {role} (the {role} settles it in a pair "
                          "thread, do not answer it here and never send an ack):")
COMMAND_RULE = ("A message that only runs a command or skill (task finish) runs at once, "
                "with FYI: running <command> to the {peer}.")
PAIR_REMINDER = (
    "PAIR MODE: {forwarded} Clear (simple, settled by plan/skill/convention, done "
    "before, 100% sure): do it now, alone. Hard: do not edit yet; write your view file, "
    "settle it via a liaison (pair.md, Liaison). A hard question: answer the user now "
    "({peer} check pending), then only {peer} agreed. or Changed: <answer>. A hard "
    "request: say the pair discusses it. " + COMMAND_RULE)
PAIR_REMINDER_DIRECT = (
    "PAIR MODE: {forwarded} Clear (simple, settled by plan/skill/convention, done "
    "before, 100% sure): do it now, alone. Hard: do not edit yet; send the {peer} "
    "DECISION: <problem only> (a question: DECISION: user asked: <verbatim>), then VIEW, "
    "MERGE per pair.md. A hard question: answer the user now ({peer} check pending), then "
    "only {peer} agreed. or Changed: <answer>. " + COMMAND_RULE)
# the OpenCode agent names are what its prompt bar shows: Planning, Main, Review
REVIEWER_AGENT = "review"
# the title of the pair reviewer's OpenCode session
REVIEWER_TITLE = "pair reviewer"
# the rule that keeps an OpenCode reviewer read-only: every file edit tool asks for `edit`
REVIEWER_EDIT_DENY = {"action": "edit", "resource": "*", "effect": "deny"}
# the models of each task stage (references/stages.md, Stage models and harnesses). A running session cannot switch its
# model, so `stage` restarts the writer and the reviewer with these.
STAGES = ("plan", "impl")
MODELS = {
    "plan": {"claude": {"model": "claude-opus-5-6", "effort": "high"},
             "opencode": {"model": "openai/gpt-6.3-astra", "variant": "medium"},
             "antigravity": {"model": "gemini-4-carbon-high"},
             "writer_agent": "planning"},
    "impl": {"claude": {"model": "claude-opus-5-6", "effort": "medium"},
             "opencode": {"model": "openai/gpt-6.2-sol", "variant": "high"},
             "antigravity": {"model": "gemini-4-neon-high"},
             "writer_agent": "main"},
}
# a Claude Code reviewer runs this in every stage (the user's decision)
CLAUDE_REVIEWER_MODEL = {"model": "claude-opus-5-6", "effort": "high"}


def _load_model_eval():
    harness_dir = str(PAIR_PY.parents[3] / "harness")
    if harness_dir not in sys.path:
        sys.path.insert(0, harness_dir)
    import model_eval
    return model_eval


def eval_stage_model(harness: str, provider: str, stage: str, role: str,
                     baseline: dict, base: Path | None = None,
                     session_id: str | None = None) -> dict:
    """Resolve a stage launch model through harness/model_eval.py with baseline fallback."""
    try:
        mod = _load_model_eval()
        engine = os.environ.get("MODEL_EVAL_ENGINE") or "rules"
        base_str = str(base) if base is not None else ""
        is_temp_base = base_str.startswith(("/tmp/", "/private/tmp/", "/var/folders/"))
        write_ledger = bool(base_str) and (bool(os.environ.get("XDG_STATE_HOME")) or not is_temp_base)
        capability = "critique" if role == "reviewer" else ("plan" if stage == "plan" else "code")
        risk = "high" if role == "reviewer" else "medium"
        complexity = "high" if stage == "plan" else "medium"
        decision = mod.evaluate(
            {
                "workspace_base": base_str,
                "session_id": session_id or "",
                "caller": f"task.{role}",
                "scope": "main",
                "harness": harness,
                "provider": provider,
                "capability": capability,
                "complexity": complexity,
                "risk": risk,
                "baseline": baseline,
                "engine": engine,
            },
            write_ledger=write_ledger,
        )
        return decision["effective"]
    except Exception:
        return baseline
# the OpenCode provider of a task: chosen when the pair or the session is created, and kept
# by every later launch, stage change, reviewer and thread of the task
PROVIDERS = ("openai", "google")
DEFAULT_PROVIDER = "openai"
# the --provider values of the command line. `google` runs the OpenCode role of the pair on
# Antigravity instead (the user's decision: Google models run in `agy`); `google-opencode`
# is the explicit way to OpenCode on the google provider of the table. `claude` makes the
# reviewer Claude Code, also beside a Claude Code writer.
CLI_PROVIDERS = ("openai", "google", "claude", "google-opencode")
GOOGLE_ON_AGY = "google"
CLAUDE_REVIEWER = "claude"
GOOGLE_OPENCODE = "google-opencode"
# the per-role OpenCode models of each provider (harness/opencode/provider-models.json):
# a provider with "inherit" runs the user's own config and the stage models of MODELS
PROVIDER_MODELS_FILE = "harness/opencode/provider-models.json"
# the OpenCode provider id of the OpenAI models of MODELS: it inherits the user's config, so
# no sign-in or plugin check, and no read of the provider table, applies to it
OPENAI_PROVIDER_ID = MODELS["impl"]["opencode"]["model"].partition("/")[0]
# the OpenCode server plugin that keeps every subagent on its parent session's provider
# (harness/opencode/plugin/provider-follow). A session on a provider that does not inherit
# the user's config needs it: without it the user's agents run their own models, on another
# provider (AGENTS.md).
PROVIDER_FOLLOW_PLUGIN = "provider-follow"
# the locations and provider ids this run already found provider-follow loaded at
FOLLOW_CHECKED: set = set()
# the stage record of a single-agent session, at the worktree base; its `harness` is the kind
# its launcher started (claude-args, agy-command, opencode-args), read by budget.py show
STAGE_FILE = ".task-stage"
# the OpenCode config of a pair task, at the worktree base (OpenCode 2 reads a project's
# .opencode folder from the session's folder upward)
OVERLAY_FILE = ".opencode/opencode.json"
# the decisions log of a single session (SKILL.md, Model decisions log)
SINGLE_DECISIONS_FILE = ".task-decisions.md"
# the user decisions made after the plan approval, in both modes (SKILL.md, User decisions
# log)
USER_DECISIONS_FILE = ".task-user-decisions.md"
USER_DECISIONS_READ = (f"{USER_DECISIONS_FILE} when it exists (a later user decision wins "
                       "over PLAN.md)")
# the Q&A log of the task, in every stage and in both modes; the planner copies it into
# PLAN.md -> Appendix -> Q&A (SKILL.md, Q&A log)
QA_FILE = ".task-qa.md"
PLAN_LOG_IDS = {"qa": re.compile(r"^#{3,4} Q(\d+) ", re.MULTILINE),
                "decision": re.compile(r"^#{3,4} D(\d+) ", re.MULTILINE)}
# PLAN-stage log entries that an older pair.py held for PLAN.md; plan-log-flush and the
# stage change move them to the task logs
PLAN_LOG_PENDING = ".scratch/plan-log-pending.json"
# the section of a single session's decisions log that reviewd appends (sadensmol-review references/decisions.md)
REVIEWS_HEADING = "## Reviews"
# `fresh` (references/fresh.md): the first prompt of the restarted writer per purpose,
# passed to the launcher as TASK_CONTINUE. {decisions} is the decisions log of the mode,
# {stage} the recorded stage. No shell-special characters: it is nested in "..." inside
# '...' on the start line. Every one starts with `<label>: your context was cleared on
# purpose`: the router hooks skip their routing pass on it (FRESH_PROMPT_RE), so the
# new conversation loads only what its action needs.
FRESH_MARK = "your context was cleared on purpose"
FRESH_PROMPT_RE = re.compile(r"[A-Za-z ]+: " + FRESH_MARK)
TASK_SKILL_ONLY = ("Load only the task skill (the sadensmol-task dispatcher and the workspace "
                   "task skill), read its references/task-session.md")
FRESH_PROMPTS = {
    "impl": (f"Implementation: {FRESH_MARK} after the user approved PLAN.md. "
             f"{TASK_SKILL_ONLY}, read PLAN.md, {{decisions}}, {USER_DECISIONS_READ} and the "
             "git diff of each repo at the worktree base, then implement the approved plan "
             "now (references/plan.md, step 7). Load any other skill only when a step of the "
             "work needs it."),
    "finish": (f"Finish: {FRESH_MARK} for task finish. "
               f"{TASK_SKILL_ONLY}, read PLAN.md, {{decisions}}, {USER_DECISIONS_READ} and the "
               "git diff of each repo at the worktree base, then run the task finish of the "
               "workspace from its start, without its Start in a clean context step "
               "(references/finish.md). Its review gate still applies. Load any other skill "
               "only when a step of finish needs it."),
    "reviews": (f"Plan review: {FRESH_MARK} for task reviews, and the task is on PLAN again "
                "to rework the approved plan. "
                f"{TASK_SKILL_ONLY}, read PLAN.md, {{decisions}}, {USER_DECISIONS_READ} and the "
                "git diff of each repo at the worktree base, then walk the plan steps with "
                "the user (sadensmol-review references/plan-steps.md, step 3). Write no code until the user "
                "approves the reworked PLAN.md. Load any other skill only when a step of the "
                "review needs it."),
    "continue": (f"Fresh start: {FRESH_MARK} by task fresh, and the task stays in its "
                 "{stage} stage. Load no skill and read nothing about the task now: wait "
                 "for the user."),
}
# the stage of each `fresh --then`; without --then the recorded stage stays
FRESH_STAGES = {"impl": "impl", "finish": "impl", "reviews": "plan"}
# the `fresh --then` purposes that restart the writer only: in pair mode the reviewer
# resumes its recorded conversation (references/fresh.md, When it runs)
WRITER_ONLY_FRESH = {"finish"}
# `stage` returns before the handoff restarts the session it runs in
STAGE_SETTLE_SECONDS = float(os.environ.get("PAIR_STAGE_SETTLE_SECONDS", "3"))
# typed reviewer start lines retried when the split shell lost keystrokes
LAUNCH_ATTEMPTS = 3
MAX_BODY_BYTES = 4000
POLL_SECONDS = 1.0
HTTP_TIMEOUT = 10
# a prompt whose request failed may still be in the session's inbox: it is delivered as a
# user message before the next model call, so it is looked for this long before it fails
CONFIRM_SECONDS = float(os.environ.get("PAIR_CONFIRM_SECONDS", "5"))
CONFIRM_POLL_SECONDS = 0.2
# the user message is among the newest ones even while the session streams its answer
CONFIRM_MESSAGES = 20
# the decision loop runs in liaison threads when the reviewer is an OpenCode agent
THREAD_ONLY_KINDS = ("DECISION:", "VIEW:", "MERGE:")
# an FYI needs no reply: it waits in the bus state and goes out with the next other
# message to that role, or when this many pile up; each delivery costs the peer a turn
FYI_BATCH = int(os.environ.get("PAIR_FYI_BATCH", "5"))
MAIN = "main"
BUS_FILE = "bus.jsonl"
BUS_STATE = "bus-state.json"
KIND_RE = re.compile(r"([A-Z]+):")
# kinds that ask nothing of the peer; any other writer message waits for a reviewer reply
NO_REPLY_KINDS = ("FYI:", "LANDED:", "ANSWER:", "AGREE:", "BUDGET:")
LEGACY_LABEL_RE = re.compile(r"^Chat from (writer|reviewer)( \[t\d+\])?( \(user request\))?: ")
# a reviewer that ends its turn and stays idle this long has not replied
IDLE_GRACE_SECONDS = float(os.environ.get("PAIR_IDLE_GRACE_SECONDS", "3"))
# an OpenCode server that refuses its event stream this long is down
DOWN_GRACE_SECONDS = float(os.environ.get("PAIR_DOWN_GRACE_SECONDS", "15"))
# a Claude Code or Antigravity reviewer: how often the writer's wait checks it, and how many
# failed checks in a row make it DOWN (retro 2026-12-19: writers waited 5 h and 11 h)
PROCESS_CHECK_SECONDS = float(os.environ.get("PAIR_PROCESS_CHECK_SECONDS", "60"))
PROCESS_DOWN_CHECKS = int(os.environ.get("PAIR_PROCESS_DOWN_CHECKS", "3"))
SSE_RETRY_SECONDS = 2.0
# the waiter re-checks the reviewer's events this often while the journal is quiet
WATCH_SECONDS = 1.0
THREAD_IDLE_EXIT = 9
THREAD_ERROR_EXIT = 10
# edit tools the writer's PreToolUse hook checks against the open pair threads
EDIT_TOOLS = "Edit|Write|MultiEdit|NotebookEdit"
# the native file writes of an agy agent (harness/antigravity/antigravity.md, write-file)
AGY_EDIT_TOOLS = ("write_to_file", "replace_file_content", "multi_replace_file_content")
THREADS_LISTED = 12
PAIR_PY = Path(__file__).resolve()
SKILL_DIR = PAIR_PY.parent.parent
# every agy launch runs this first: it installs or updates agy, checks the sign-in (exit 3)
# and prints the binary path (sadensmol-antigravity)
AGY_ENSURE = PAIR_PY.parents[3] / "skills" / "antigravity" / "scripts" / "ensure-agy.sh"
# the conversation id of a single agy session, at the worktree base; a pair role keeps its
# own in .pair/agy-<role>.session. agy cannot take an id up front: harness/antigravity/hook.py
# writes the id it got to the file that AGY_SESSION_FILE names.
AGY_SINGLE_SESSION_FILE = ".task-agy.session"
# agy asks "Do you trust the contents of this project?" in a folder that is not in its
# trustedWorkspaces, and the -i prompt waits behind that question (agy 1.5.32). Every agy
# start line passes --settings with this file, next to the session file: it trusts the base
# by its logical and its physical path, since agy matches the exact path of its $PWD.
# --settings saves nothing to the user's own agy settings.
AGY_SINGLE_SETTINGS_FILE = ".task-agy.settings.json"
# the --base of this call as the caller gave it, absolute with its links kept: pair.py
# resolves every base, but agy trusts a folder by its logical path
CALL_BASES: list[str] = []
# agy has no system prompt flag: the standing instructions follow the first prompt in its
# -i text, after this line. The pair hooks forward only the part before it.
AGY_BRIEF_SEP = "--- STANDING INSTRUCTIONS FROM THE LAUNCHER, NOT TYPED BY THE USER ---"
# the first prompt of an agy session that has no task to start
AGY_IDLE_PROMPT = "Session start: read the standing instructions below, then wait for the user."
# a folder: OpenCode 2 loads a local plugin from its server/tui entry files
PAIR_PANE_PLUGIN = PAIR_PY.parent / "pair-opencode-plugin"


class PairError(RuntimeError):
    """A refusal the caller must see; `code` is the exit status."""

    def __init__(self, message: str, code: int = 1):
        super().__init__(message)
        self.code = code


# the task budget record budget.py keeps; a stopped role gets no prompt from pair.py
BUDGET_RECORD = ".task-budget.json"
BUDGET_STOPPED_CODE = 11


def budget_stop_line(base: Path, role: str) -> str | None:
    """The first line of the stop of a role its task budget stopped, or None. A pair's writer
    may still be recorded as `single`, as budget.py reads it."""
    try:
        data = json.loads((base / BUDGET_RECORD).read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return None
    roles = data.get("roles") if isinstance(data, dict) else None
    if not isinstance(roles, dict):
        return None
    rec = roles.get(role)
    if rec is None and role == "writer":
        rec = roles.get("single")
    stopped = rec.get("stopped") if isinstance(rec, dict) else None
    if not isinstance(stopped, dict):
        return None
    reason = stopped.get("reason")
    if isinstance(reason, str) and reason.strip():
        return reason.strip().splitlines()[0]
    return f"TASK BUDGET STOP ({role}): stopped until the user raises its budget."


def refuse_stopped(base: Path, role: str) -> None:
    """A prompt to a role its budget stopped would spend more of it: refuse it."""
    line = budget_stop_line(base, role)
    if line is not None:
        raise PairError(f"{line}\nThe {role} is stopped by its task budget, so it gets no "
                        "prompt until the user raises its budget. Go on without it.",
                        code=BUDGET_STOPPED_CODE)


def other(role: str) -> str:
    return "reviewer" if role == "writer" else "writer"


def pair_dir(base: Path) -> Path:
    return base / ".pair"


def find_base(start: Path) -> Path:
    start = start.resolve()
    for candidate in (start, *start.parents):
        if (candidate / ".pair" / "config.json").is_file():
            return candidate
    raise PairError(f"no .pair/config.json in {start} or any parent")


def resolve_base(value: str | None) -> Path:
    return find_base(Path(value) if value else Path.cwd())


def load_config(base: Path) -> dict:
    return json.loads((pair_dir(base) / "config.json").read_text())


def save_config(base: Path, cfg: dict) -> None:
    path = pair_dir(base) / "config.json"
    tmp = path.with_name("config.json.tmp")
    tmp.write_text(json.dumps(cfg, indent=2) + "\n")
    tmp.replace(path)


def waiter_pid_file(base: Path, role: str) -> Path:
    return pair_dir(base) / f"waiter-{role}.pid"


def bus_file(base: Path) -> Path:
    return pair_dir(base) / BUS_FILE


def load_bus_state(base: Path) -> dict:
    try:
        state = json.loads((pair_dir(base) / BUS_STATE).read_text())
    except FileNotFoundError:
        state = {}
    state.setdefault("seq", 0)
    state.setdefault("read", {})
    state.setdefault("held", {})
    return state


@contextlib.contextmanager
def bus_lock(base: Path) -> Iterator[dict]:
    """The journal state under an exclusive lock; a changed state is saved at the end."""
    root = pair_dir(base)
    root.mkdir(parents=True, exist_ok=True)
    state_path = root / BUS_STATE
    with open(root / ".bus.lock", "w") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        new = not state_path.exists()
        state = load_bus_state(base)
        if new:
            migrate_legacy_inboxes(base, state)
        before = json.dumps(state, sort_keys=True)
        yield state
        if new or json.dumps(state, sort_keys=True) != before:
            tmp = state_path.with_name(f"{BUS_STATE}.tmp")
            tmp.write_text(json.dumps(state) + "\n")
            tmp.replace(state_path)


def kind_of(body: str) -> str:
    match = KIND_RE.match(body)
    return match.group(1) if match else "message"


def track_pending(state: dict, rec: dict) -> None:
    """Remember the writer's last main-channel message that waits for a reviewer reply."""
    if rec["ch"] != MAIN:
        return
    if rec["from"] == "writer" and rec["to"] == "reviewer" \
            and not rec["b"].startswith(NO_REPLY_KINDS):
        # a nudge for the same missing reply keeps the count of idle turns
        idle = state.get("pending", {}).get("idle", 0)
        state["pending"] = {"id": rec["id"], "kind": kind_of(rec["b"]), "idle": idle}
    elif rec["from"] == "reviewer" and rec["to"] == "writer" \
            and not rec["b"].startswith(("FYI:", "LANDED:")):
        state.pop("pending", None)


def append_record(base: Path, state: dict, sender: str, to: str, body: str,
                  ch: str = MAIN, user_request: bool = False) -> dict:
    """Append one message to the journal; the caller holds bus_lock."""
    state["seq"] += 1
    rec = {"id": state["seq"], "ts": int(time.time() * 1000), "ch": ch, "from": sender,
           "to": to, "b": body}
    if user_request:
        rec["req"] = True
    with open(bus_file(base), "a", encoding="utf-8") as bus:
        bus.write(json.dumps(rec, ensure_ascii=False) + "\n")
    track_pending(state, rec)
    return rec


def bus_send(base: Path, sender: str, to: str, body: str, ch: str = MAIN,
             user_request: bool = False) -> dict:
    with bus_lock(base) as state:
        return append_record(base, state, sender, to, body, ch, user_request)


def bus_records(base: Path) -> list[dict]:
    try:
        lines = bus_file(base).read_text(encoding="utf-8").splitlines()
    except FileNotFoundError:
        return []
    records = []
    for line in lines:
        try:
            records.append(json.loads(line))
        except ValueError:
            continue  # a line another process is still writing
    return records


def box_key(role: str, ch: str) -> str:
    return f"{ch}:{role}"


def unread(base: Path, role: str, ch: str = MAIN) -> list[dict]:
    with bus_lock(base) as state:
        seen = state["read"].get(box_key(role, ch), 0)
        return [r for r in bus_records(base)
                if r["to"] == role and r["ch"] == ch and r["id"] > seen]


def mark_read(base: Path, role: str, upto: int, ch: str = MAIN) -> None:
    with bus_lock(base) as state:
        key = box_key(role, ch)
        state["read"][key] = max(state["read"].get(key, 0), upto)


def take_unread(base: Path, role: str, ch: str = MAIN) -> list[dict]:
    """The unread messages of a box, marked read in the same lock."""
    with bus_lock(base) as state:
        key = box_key(role, ch)
        seen = state["read"].get(key, 0)
        records = [r for r in bus_records(base)
                   if r["to"] == role and r["ch"] == ch and r["id"] > seen]
        if records:
            state["read"][key] = records[-1]["id"]
        return records


def bus_skip_all(base: Path) -> None:
    """Mark every message read and drop the held FYIs: a fresh conversation starts clean."""
    with bus_lock(base) as state:
        state["held"] = {}
        state.pop("pending", None)
        for rec in bus_records(base):
            key = box_key(rec["to"], rec["ch"])
            state["read"][key] = max(state["read"].get(key, 0), rec["id"])


def render(rec: dict) -> str:
    tag = rec["from"] if rec["ch"] == MAIN else f"{rec['from']} {rec['ch']}"
    if rec.get("req"):
        tag = f"{tag} user-request"
    return f"[pair#{rec['id']} {tag}] {rec['b']}"


def render_all(records: list[dict]) -> str:
    return "\n".join(render(r) for r in records)


def migrate_legacy_inboxes(base: Path, state: dict) -> None:
    """Move the unread messages of the old per-file inboxes into the journal, once."""
    root = pair_dir(base)
    boxes = [(MAIN, role, root / "inbox" / role) for role in ROLES]
    if threads_dir(base).is_dir():
        boxes += [(t.name, role, t / "inbox" / role)
                  for t in sorted(threads_dir(base).glob("t*")) for role in ROLES]
    for ch, role, box in boxes:
        if not box.is_dir():
            continue
        for msg in sorted(box.glob("*.md")):
            text = LEGACY_LABEL_RE.sub("", msg.read_text(encoding="utf-8").rstrip("\n"))
            append_record(base, state, msg.stem.split("-", 1)[1], role, text, ch)
            (box / "read").mkdir(exist_ok=True)
            msg.replace(box / "read" / msg.name)
    for role in ROLES:
        box = root / "held" / role
        if not box.is_dir():
            continue
        for msg in sorted(box.glob("*.md")):
            text = LEGACY_LABEL_RE.sub("", msg.read_text(encoding="utf-8").rstrip("\n"))
            state["held"].setdefault(role, []).append(
                {"from": msg.stem.split("-", 1)[1], "b": text})
            msg.unlink()


class BusWatch:
    """Wakes on every append to the journal: kqueue where the OS has it, a poll elsewhere."""

    def __init__(self, base: Path):
        path = bus_file(base)
        path.parent.mkdir(parents=True, exist_ok=True)
        path.touch(exist_ok=True)
        self.kq = None
        if hasattr(select, "kqueue"):
            self.fd = os.open(path, getattr(os, "O_EVTONLY", os.O_RDONLY))
            self.kq = select.kqueue()
            event = select.kevent(self.fd, filter=select.KQ_FILTER_VNODE,
                                  flags=select.KQ_EV_ADD | select.KQ_EV_CLEAR,
                                  fflags=select.KQ_NOTE_WRITE | select.KQ_NOTE_EXTEND)
            self.kq.control([event], 0, 0)

    def __enter__(self) -> BusWatch:
        return self

    def __exit__(self, *_exc: object) -> None:
        if self.kq is not None:
            self.kq.close()
            os.close(self.fd)

    def wait(self, seconds: float) -> None:
        if self.kq is None:
            time.sleep(min(seconds, POLL_SECONDS))
            return
        self.kq.control(None, 1, max(seconds, 0.0))


def pid_alive(pid: int) -> bool:
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        return True
    return True


HANDLING = "handling"


def waiter_state(base: Path, role: str) -> str:
    """listening (a live wait), handling (a batch was just delivered), or absent."""
    try:
        content = waiter_pid_file(base, role).read_text().strip()
    except FileNotFoundError:
        return "absent"
    if content.startswith(HANDLING):
        return "handling"
    try:
        return "listening" if pid_alive(int(content)) else "absent"
    except ValueError:
        return "absent"


def waiter_alive(base: Path, role: str) -> bool:
    return waiter_state(base, role) != "absent"


# the agent starts the next wait before it handles a batch; a minute is ample for that
HANDLING_GRACE_SECONDS = float(os.environ.get("PAIR_HANDLING_GRACE_SECONDS", "60"))


def restart_overdue(base: Path, role: str) -> bool:
    """True when a wait delivered its batch over the grace ago and no new wait started."""
    try:
        since = int(waiter_pid_file(base, role).read_text().split()[1])
    except (FileNotFoundError, IndexError, ValueError):
        return True
    return time.time() - since >= HANDLING_GRACE_SECONDS


def ctl(*args: str, input_text: str | None = None) -> str:
    command = os.environ.get("AGTERMCTL", "agtermctl")
    result = subprocess.run([command, *args], capture_output=True, text=True,
                            input=input_text, timeout=30, check=False)
    if result.returncode != 0:
        detail = result.stderr.strip() or result.stdout.strip()
        raise PairError(f"agtermctl {' '.join(args)}: {detail}")
    return result.stdout


def mark_blocked(cfg: dict, role: str) -> None:
    """Show the user, on the peer's pane, that a message is waiting there."""
    session = cfg.get("agterm_session")
    if not session:
        return
    try:
        ctl("session", "status", "blocked", "--target", session, "--pane", PANES[role])
    except (PairError, OSError, subprocess.TimeoutExpired):
        pass


def stored_prompt(api: OpenCodeApi, session: str, text: str) -> bool:
    """The prompt is in the session: delivered (a user message), or still in its inbox,
    where a long tool call keeps it until the next model call."""
    messages = api.request("GET", f"/api/session/{session}/message?limit={CONFIRM_MESSAGES}"
                                  "&type=user") or []
    inbox = api.request("GET", f"/api/session/{session}/inbox") or []
    texts = [m.get("text") for m in (messages if isinstance(messages, list) else [])
             if isinstance(m, dict)]
    texts += [(i.get("payload") or {}).get("text") for i in (inbox if isinstance(inbox, list)
                                                             else []) if isinstance(i, dict)]
    return any(str(t or "").strip() == text.strip() for t in texts)


def prompt_session(session: str, text: str) -> None:
    """Send a prompt; the inbox item the server returns proves it is queued.

    A request that failed may still have queued it: then it counts once the session
    stored it, and a prompt that never arrives fails here, so its sender never waits for
    a reply that cannot come.
    """
    api = OpenCodeApi()
    try:
        item = api.request("POST", f"/api/session/{session}/prompt", {"text": text})
    except OpenCodeNotFound:
        raise
    except PairError as exc:
        failure = str(exc)
    else:
        if isinstance(item, dict) and item.get("id") and item.get("type") == "user":
            return
        failure = f"it returned no inbox item: {item!r}"
    deadline = time.monotonic() + CONFIRM_SECONDS
    while not stored_prompt(api, session, text):
        if time.monotonic() >= deadline:
            raise PairError(f"opencode session {session} did not take the prompt ({failure}; "
                            f"it stored nothing in {CONFIRM_SECONDS:g}s)")
        time.sleep(CONFIRM_POLL_SECONDS)


def opencode_prompt(cfg: dict, text: str) -> None:
    session = cfg["opencode"].get("session")
    if not session:
        raise PairError("the opencode session is not bound yet (pair.py launch binds it)")
    prompt_session(session, text)


def focus_opencode(cfg: dict) -> None:
    """Show the pair session in the OpenCode pane: a no-op on OpenCode 2.

    OpenCode 2 has no server route that moves a terminal to a session; the pair pane
    plugin keeps the pane on the pair session instead.
    """


def flush_opencode(base: Path, cfg: dict, role: str) -> None:
    """Deliver the whole unread backlog as ONE prompt: each prompt costs the agent a turn."""
    records = unread(base, role)
    if not records:
        return
    opencode_prompt(cfg, render_all(records))
    mark_read(base, role, records[-1]["id"])


def opencode_busy(session: str) -> bool | None:
    """True while the session runs a turn; None when the server does not answer."""
    try:
        active = OpenCodeApi().request("GET", "/api/session/active")
    except PairError:
        return None
    return isinstance(active, dict) and session in active


def error_text(error: object) -> str:
    if not isinstance(error, dict):
        return str(error)
    return ": ".join(str(x) for x in (error.get("type"), error.get("message")) if x)


# the `opencode api GET /api/event` children of this process; they outlive a killed parent
# until their next heartbeat write fails, so every exit path stops them
EVENT_STREAMS: set[subprocess.Popen] = set()


def stop_event_streams() -> None:
    for child in list(EVENT_STREAMS):
        with contextlib.suppress(OSError):
            child.kill()
        EVENT_STREAMS.discard(child)


atexit.register(stop_event_streams)


class SessionEvents(threading.Thread):
    """The event stream of the OpenCode server, as (kind, session, detail) tuples.

    kind is busy, idle or error for a watched session, and up or down for the stream. A
    turn ends with session.execution.succeeded, failed or interrupted.
    """

    def __init__(self, sessions: set[str]):
        super().__init__(daemon=True)
        self.api = OpenCodeApi()
        self.sessions = sessions
        self.events: queue.Queue[tuple[str, str | None, str]] = queue.Queue()
        self.closed = threading.Event()
        self.child: subprocess.Popen | None = None

    def close(self) -> None:
        """Stop reading: the stream is not opened again, and its child is killed."""
        self.closed.set()
        if self.child is not None:
            with contextlib.suppress(OSError):
                self.child.kill()

    def run(self) -> None:
        while not self.closed.is_set():
            try:
                with self.stream() as lines:
                    up = False
                    for raw in lines:
                        if not up:
                            self.events.put(("up", None, ""))
                            up = True
                        self.handle(raw.decode("utf-8", "replace").strip())
                self.events.put(("down", None, "the event stream ended"))
            except (OSError, ValueError, http.client.HTTPException, PairError) as exc:
                self.events.put(("down", None, str(exc)))
            self.closed.wait(SSE_RETRY_SECONDS)

    @contextlib.contextmanager
    def stream(self) -> Iterator[Iterable[bytes]]:
        """The raw lines of GET /api/event: straight from PAIR_OPENCODE_URL, else from an
        `opencode api` child, which finds the shared server and its password."""
        if self.api.url:
            with urllib.request.urlopen(self.api.url + "/api/event") as response:
                yield response
            return
        self.api.require_v2()
        child = subprocess.Popen(["opencode", "api", "GET", "/api/event"],
                                 stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
        EVENT_STREAMS.add(child)
        self.child = child
        try:
            yield child.stdout
        finally:
            with contextlib.suppress(OSError):
                child.kill()
            child.wait()
            child.stdout.close()
            EVENT_STREAMS.discard(child)

    def handle(self, line: str) -> None:
        if not line.startswith("data:"):
            return
        try:
            event = json.loads(line[5:])
        except ValueError:
            return
        data = event.get("data") if isinstance(event.get("data"), dict) else {}
        session = data.get("sessionID")
        if session not in self.sessions:
            return
        kind = event.get("type")
        if kind == "session.execution.started":
            self.events.put(("busy", session, ""))
        elif kind in ("session.execution.succeeded", "session.execution.interrupted"):
            self.events.put(("idle", session, ""))
        elif kind == "session.execution.failed":
            self.events.put(("error", session, error_text(data.get("error"))))

    def drain(self) -> list[tuple[str, str | None, str]]:
        found = []
        with contextlib.suppress(queue.Empty):
            while True:
                found.append(self.events.get_nowait())
        return found


class ReviewerHealth:
    """Turns the main OpenCode reviewer's events into IDLE, ERROR and DOWN notes.

    It runs in the writer's waiter, and writes a note only while a writer message waits
    for a reviewer reply: the note replaces the 2-minute timer and the pings.
    """

    def __init__(self, base: Path, cfg: dict):
        self.base = base
        self.start(cfg)

    def start(self, cfg: dict) -> None:
        self.cfg = cfg
        self.session = cfg["opencode"].get("session")
        self.watch = SessionEvents({self.session})
        self.watch.start()
        self.idle_at: float | None = None
        self.down_at: float | None = None
        self.checked_cfg = time.monotonic()

    def check(self) -> None:
        now = time.monotonic()
        if now - self.checked_cfg > 5:
            self.checked_cfg = now
            cfg = load_config(self.base)
            if cfg["opencode"] != self.cfg["opencode"]:
                self.watch.close()
                self.start(cfg)  # restart-reviewer moved it to a new session
                return
        for kind, _session, detail in self.watch.drain():
            if kind == "busy":
                self.idle_at = None
            elif kind == "idle":
                self.idle_at = self.idle_at or now
            elif kind == "up":
                self.down_at = None
            elif kind == "down":
                self.down_at = self.down_at or now
            elif kind == "error":
                self.note("error", f"ERROR: the reviewer session failed ({detail}). Run "
                                   f"python3 {PAIR_PY} restart-reviewer --base {self.base}.")
        if self.idle_at is not None and now - self.idle_at >= IDLE_GRACE_SECONDS:
            self.idle_at = None
            if opencode_busy(self.session) is False:
                self.note("idle", "")
        if self.down_at is not None and now - self.down_at >= DOWN_GRACE_SECONDS:
            self.down_at = None
            self.note("down", f"DOWN: the reviewer's OpenCode server does not answer. Run "
                              f"python3 {PAIR_PY} restart-reviewer --base {self.base}.")

    def note(self, why: str, text: str) -> None:
        with bus_lock(self.base) as state:
            pending = state.get("pending")
            if not pending:
                return
            if why == "idle":
                pending["idle"] = pending.get("idle", 0) + 1
                text = idle_text(self.base, pending)
            elif pending.get(why):
                return
            else:
                pending[why] = True
            append_record(self.base, state, "pair", "writer", text)


class ProcessHealth(ReviewerHealth):
    """A Claude Code or Antigravity reviewer: DOWN when its process or its listener is gone.

    It runs in the writer's waiter. While a writer message waits for a reply, it checks the
    reviewer every PROCESS_CHECK_SECONDS; PROCESS_DOWN_CHECKS failed checks in a row write
    one DOWN note, which wakes the writer.
    """

    def start(self, cfg: dict) -> None:
        self.cfg = cfg
        self.failed = 0
        self.checked_at = time.monotonic()

    def check(self) -> None:
        now = time.monotonic()
        if now - self.checked_at < PROCESS_CHECK_SECONDS:
            return
        self.checked_at = now
        with bus_lock(self.base) as state:
            waiting = bool(state.get("pending"))
        if not waiting:
            self.failed = 0
            return
        cfg = load_config(self.base)
        if reviewer_alive(self.base, cfg) and waiter_alive(self.base, "reviewer"):
            self.failed = 0
            return
        self.failed += 1
        if self.failed >= PROCESS_DOWN_CHECKS:
            self.failed = 0
            self.note("down", f"DOWN: the reviewer is not running or not listening. Run "
                              f"python3 {PAIR_PY} restart-reviewer --base {self.base}, send "
                              "the open message again, and tell the user in one line.")


def idle_text(base: Path, pending: dict) -> str:
    waiting = f"pair#{pending['id']} ({pending['kind']})"
    if pending["idle"] == 1:
        return (f"IDLE: the reviewer ended its turn without replying to {waiting}. Nudge it "
                "once: send QUESTION: with what you wait for.")
    return (f"IDLE: the reviewer ended {pending['idle']} turns without replying to {waiting}. "
            f"Run python3 {PAIR_PY} restart-reviewer --base {base} (pair.md, Reviewer health).")


def read_body(args: argparse.Namespace, spill_base: Path | None = None) -> str:
    raw = sys.stdin.read() if args.stdin else Path(args.file).read_text(encoding="utf-8")
    body = raw.strip()
    if not body:
        raise PairError("empty message")
    if spill_base is not None and len(body.encode("utf-8")) > MAX_BODY_BYTES:
        return spill_body(spill_base, body)
    if len(body.encode("utf-8")) > MAX_BODY_BYTES:
        raise PairError(f"message over {MAX_BODY_BYTES} bytes: write the long part to "
                        ".pair/files/ and send its path")
    return body


def spill_body(base: Path, body: str) -> str:
    """Write an oversize `send` body to .pair/files/ and return a short message with its path.

    The first line keeps the message kind (QUESTION:, DECISION:, ...), cut to fit."""
    long_file = pair_dir(base) / "files" / f"send-{time.time_ns()}.md"
    long_file.parent.mkdir(parents=True, exist_ok=True)
    long_file.write_text(body + "\n", encoding="utf-8")
    tail = f" (long message, read it in {long_file})"
    head = body.splitlines()[0]
    room = MAX_BODY_BYTES - len(tail.encode("utf-8"))
    head = head.encode("utf-8")[:room].decode("utf-8", "ignore").rstrip()
    return head + tail


def cmd_send(args: argparse.Namespace) -> int:
    base = resolve_base(args.base)
    cfg = load_config(base)
    to = args.to
    sender = other(to)
    refuse_stopped(base, to)
    if args.user_request and sender != "reviewer":
        raise PairError("--user-request is only for a message from the reviewer to the writer")
    body = read_body(args, spill_base=base)
    if sender == "writer" and uses_threads(cfg, sender) and body.startswith(THREAD_ONLY_KINDS):
        # one main channel serialises every decision behind the main reviewer's turn
        raise PairError("with an OpenCode reviewer a decision runs in a liaison thread, never "
                        "on the main channel (pair.md, Liaison). A liaison that returned "
                        "blocked or unresponsive: follow Peer not reachable.", code=7)
    if body.startswith("FYI: answered") and not body.startswith("FYI: answered alone:"):
        # the user saw only a status line while the answer went to the peer
        raise PairError("answer the user in chat first. A clear question gets its answer in "
                        "chat and sends the peer nothing (pair.md, User requests). Only "
                        "'FYI: answered alone:' after the 2-minute merge timeout goes to the peer.")
    if body.startswith(("FYI:", "LANDED:")) and not args.user_request:
        if hold(base, sender, to, body) < FYI_BATCH:
            print(json.dumps({"sent": None, "delivered": False, "held": True}))
            return 0
        rec = release_held(base, to)
    else:
        release_held(base, to)
        rec = bus_send(base, sender, to, body, user_request=args.user_request)
    return deliver(base, cfg, to, rec)


# how long an automatic reviewer restart waits for each step (the restart-reviewer default)
HEAL_WAIT_SECONDS = 30


def heal_reviewer(base: Path, rec: dict) -> dict:
    """Restart a dead or unbound OpenCode reviewer; it then gets the queued backlog."""
    try:
        result = restart_reviewer(base, HEAL_WAIT_SECONDS)
    except PairError as exc:
        cfg = load_config(base)
        mark_blocked(cfg, "reviewer")
        try:
            ctl("notify", f"Pair reviewer is down and its restart failed: {exc}",
                "--title", "Pair reviewer down")
        except (PairError, OSError, subprocess.TimeoutExpired) as notify_exc:
            print(f"pair.py: agterm notify failed: {notify_exc}", file=sys.stderr)
        raise PairError(f"REVIEWER DOWN: the reviewer was dead or unbound and its automatic "
                        f"restart failed: {exc}. Message pair#{rec['id']} stays queued. Tell "
                        "the user now, in its own chat line, with this error (pair.md, "
                        "Reviewer health, step 4).") from exc
    if not result["restarted"]:
        # another caller's restart may have flushed before this message was written
        flush_opencode(base, load_config(base), "reviewer")
    with bus_lock(base) as state:
        # the restart dropped the pending request; the backlog it delivered holds this one
        track_pending(state, rec)
    return {"restarted_reviewer": True, **result}


def held_weight(held: list[dict]) -> int:
    """How many items the held FYIs make: each landed file counts once."""
    landed = {f for h in held if h["b"].startswith("LANDED:") for f in landed_files(h["b"])}
    return len(landed) + sum(1 for h in held if not h["b"].startswith("LANDED:"))


def landed_files(body: str) -> list[str]:
    return [f.strip() for f in body[len("LANDED:"):].split(",") if f.strip()]


def hold(base: Path, sender: str, to: str, body: str) -> int:
    """Hold an FYI for `to`; returns the weight of everything now held for it."""
    with bus_lock(base) as state:
        held = state["held"].setdefault(to, [])
        held.append({"from": sender, "b": body})
        return held_weight(held)


def merge_held(held: list[dict]) -> str:
    lines = [h["b"] for h in held if not h["b"].startswith("LANDED:")]
    landed = dict.fromkeys(f for h in held if h["b"].startswith("LANDED:")
                           for f in landed_files(h["b"]))
    if landed:
        lines.append(f"LANDED: {', '.join(landed)}")
    return "\n".join(lines)


def release_held(base: Path, role: str) -> dict | None:
    """Turn the FYIs held for `role` into ONE journal message, so they cost one turn."""
    with bus_lock(base) as state:
        held = state["held"].pop(role, [])
        if not held:
            return None
        return append_record(base, state, held[0]["from"], role, merge_held(held))


def deliver(base: Path, cfg: dict, to: str, rec: dict, heal: bool = True) -> int:
    """Wake the recipient of a message already in the journal."""
    if cfg["roles"][to]["kind"] == "opencode":
        if heal and to == "reviewer" and not (cfg["opencode"].get("session") and opencode_up()):
            # never prompt a dead or unbound reviewer: restart it, and the restart delivers
            print(json.dumps({"sent": rec["id"], "delivered": True,
                              **heal_reviewer(base, rec)}))
            return 0
        try:
            flush_opencode(base, cfg, to)
        except PairError:
            mark_blocked(cfg, to)
            raise
        print(json.dumps({"sent": rec["id"], "delivered": True}))
        return 0
    state = waiter_state(base, to)
    if state == "handling":
        # the peer is busy with the previous batch and re-arms its wait afterwards
        print(json.dumps({"sent": rec["id"], "delivered": False, "queued": True}))
        return 0
    if state == "absent":
        mark_blocked(cfg, to)
        print(f"WARNING: the {to} is not listening (no live `pair.py wait`). Message "
              f"pair#{rec['id']} is queued in the journal and arrives with its next wait.",
              file=sys.stderr)
        print(json.dumps({"sent": rec["id"], "delivered": False}))
        return 3
    print(json.dumps({"sent": rec["id"], "delivered": True}))
    return 0


LANDED_SNAPSHOT = "landed-snapshot.json"
NOT_LANDED_DIRS = (".pair", ".scratch")


def lands(rel: str) -> bool:
    """A worktree file whose change the reviewer reviews: not the pair's or the task's own files."""
    parts = Path(rel).parts
    return bool(parts) and parts[0] not in NOT_LANDED_DIRS and not parts[0].startswith(".task-")


def worktree_repos(base: Path) -> list[Path]:
    """The git checkouts of a worktree base: the base itself, or each repo directly under it."""
    if (base / ".git").exists():
        return [base]
    with contextlib.suppress(OSError):
        return [p for p in sorted(base.iterdir()) if (p / ".git").exists()]
    return []


def repo_changes(base: Path, repo: Path) -> dict[str, str]:
    """Each changed or untracked file of repo, relative to base, with a stamp of its content."""
    try:
        out = subprocess.run(["git", "-C", str(repo), "status", "--porcelain=v1", "-z",
                              "--untracked-files=all"], capture_output=True, text=True,
                             timeout=10, check=False)
    except (OSError, subprocess.TimeoutExpired):
        return {}
    if out.returncode != 0:
        return {}
    entries, changes = out.stdout.split("\0"), {}
    i = 0
    while i < len(entries):
        entry = entries[i]
        i += 1
        if len(entry) < 4:
            continue
        if entry[0] in "RC":
            i += 1  # the source path of a rename or copy follows
        path = repo / entry[3:]
        rel = os.path.relpath(path, base)
        try:
            st = path.stat()
            changes[rel] = f"{st.st_size}:{st.st_mtime_ns}"
        except OSError:
            changes[rel] = "deleted"
    return changes


@contextlib.contextmanager
def landed_lock(base: Path) -> Iterator[None]:
    with open(pair_dir(base) / ".landed.lock", "w") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        yield


def scan_landed(base: Path) -> list[str]:
    """The worktree files that changed since the last scan, by any tool: a shell edit, a
    generator or a `git rm` lands like an Edit. The first scan only records the baseline."""
    repos = worktree_repos(base)
    with concurrent.futures.ThreadPoolExecutor(max_workers=8) as pool:
        now: dict[str, str] = {}
        for changes in pool.map(lambda r: repo_changes(base, r), repos):
            now.update(changes)
    now = {f: stamp for f, stamp in now.items() if lands(f)}
    path = pair_dir(base) / LANDED_SNAPSHOT
    with landed_lock(base):
        try:
            before = json.loads(path.read_text())
        except (FileNotFoundError, ValueError):
            before = None
        tmp = path.with_name(f"{LANDED_SNAPSHOT}.tmp")
        tmp.write_text(json.dumps(now, sort_keys=True))
        tmp.replace(path)
    if not isinstance(before, dict):
        return []
    # a change undone lands too: the reviewer saw the file changed before
    return sorted({f for f, stamp in now.items() if before.get(f) != stamp} | (before.keys() - now.keys()))


def edited_file(base: Path, payload: dict) -> str | None:
    """The worktree file an Edit or Write call of payload changed, or None."""
    if payload.get("tool_name") not in (*EDIT_TOOLS.split("|"), *AGY_EDIT_TOOLS):
        return None
    tool_input = payload.get("tool_input") or {}
    raw = tool_input.get("file_path") or tool_input.get("notebook_path")
    if not raw:
        return None
    try:
        rel = str(Path(str(raw)).resolve().relative_to(base.resolve()))
    except ValueError:
        return None  # outside the worktree: a scratch file, not the change
    return rel if lands(rel) else None


def note_landed(base: Path, cfg: dict, payload: dict) -> None:
    """Hold `LANDED: <files>` for the reviewer after each tool call of the writer or its
    subagents that changed a worktree file.

    The reviewer reviews each change as it lands; the writer no longer types an FYI for it.
    Any tool counts: a file changed from the shell lands like one changed by Edit.
    """
    files = scan_landed(base)
    edited = edited_file(base, payload)
    if edited and edited not in files:
        files.append(edited)  # a file outside every repo (PLAN.md in a multi-repo base)
    if not files:
        return
    if hold(base, "writer", "reviewer", f"LANDED: {', '.join(files)}") < FYI_BATCH:
        return
    rec = release_held(base, "reviewer")
    if rec is None:
        return
    with contextlib.redirect_stdout(io.StringIO()):
        # hook stdout is read by Claude Code; a failed wake leaves it queued, and the
        # writer's next send restarts a dead reviewer where the writer sees the result
        with contextlib.suppress(PairError):
            deliver(base, cfg, "reviewer", rec, heal=False)


def uses_threads(cfg: dict, role: str) -> bool:
    """A Claude or Antigravity writer with an OpenCode reviewer settles decisions in liaison
    threads."""
    return (role == "writer" and cfg["roles"]["writer"]["kind"] in WAITER_KINDS
            and cfg["roles"]["reviewer"]["kind"] == "opencode")


UUID_RE = r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}"
SECRET_PATTERNS = (
    re.compile(r"-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----", re.S),
    # KEY=value / token: value, where the key names a secret  # pragma: allowlist secret
    re.compile(r"(?i)(?<=\b)((?:api[-_ ]?key|token|secret|password|passwd|authorization|cookie|bearer)"
               r"[\"']?\s*[:=]?\s*[\"']?)[^\s\"',;]{6,}"),
    # long opaque tokens: mixed case and digits, 24+ chars, not part of a path
    re.compile(r"(?<![\w\-/.])(?=[\w\-]*[A-Z])(?=[\w\-]*[a-z])(?=[\w\-]*\d)[\w\-]{24,}(?![\w\-/.])"),
    # UUID keys after a key label; a bare UUID (a cid, a session id) stays readable
    re.compile(rf"(?i)(\bkeys?\b[\"']?\s*[:=]?\s*){UUID_RE}(?:\s+{UUID_RE})*"),
)


def redact_secrets(text: str) -> str:
    """Mask anything that looks like a credential before it leaves this agent."""
    text = SECRET_PATTERNS[0].sub("[REDACTED]", text)
    text = SECRET_PATTERNS[3].sub(r"\1[REDACTED]", text)
    text = SECRET_PATTERNS[1].sub(r"\1[REDACTED]", text)
    return SECRET_PATTERNS[2].sub("[REDACTED]", text)


def user_said(base: Path, cfg: dict, role: str, prompt: str) -> str:
    """The message that tells the peer what the user typed into `role`'s pane."""
    # the peer may run on another provider: a token the user pasted stays with this agent
    prompt = redact_secrets(prompt)
    label = (USER_SAID_THREAD_LABEL if uses_threads(cfg, role) else USER_SAID_LABEL)
    label = label.format(role=role)
    body = f"{label} {prompt}"
    if len(body.encode("utf-8")) <= MAX_BODY_BYTES:
        return body
    long_file = pair_dir(base) / "files" / f"user-to-{role}-{time.time_ns()}.md"
    long_file.parent.mkdir(parents=True, exist_ok=True)
    long_file.write_text(prompt + "\n", encoding="utf-8")
    return f"{label} (long message, read it in {long_file})"


ROUTE_RULE = (
    "ROUTE this message: when it names one of these threads or goes on with its topic, it "
    "belongs to that thread. Open: SendMessage the follow-up to the session liaison, as user "
    "added: <the message verbatim>. Agreed, disputed or closed: send the liaison thread: "
    "resume <id>. About none of them: thread: new. A question that changes no file: answer "
    "it alone, no thread.")


def thread_routes(base: Path, cfg: dict) -> str:
    """The threads a user message may continue, for the writer's routing; '' when none."""
    session = cfg["opencode"].get("session")
    # a thread of an earlier reviewer process cannot be resumed: its subagent is gone
    rows = [(path, meta) for path, meta in all_threads(base)
            if meta.get("pair_session") == session]
    if not rows:
        return ""
    lines = ["PAIR THREADS, newest first:"]
    for path, meta in reversed(rows[-THREADS_LISTED:]):
        line = (f"{meta['id']} {meta['status']} {age(meta['created_ms'])}: {meta['topic']} "
                f"[{', '.join(meta['files'])}]")
        decision = path / "decision.md"
        if meta["status"] != "open" and decision.is_file():
            first = decision.read_text(encoding="utf-8").strip().splitlines()[:1]
            if first:
                line += f" decided: {first[0][:160]}"
        lines.append(line)
    lines.append(ROUTE_RULE)
    return "\n".join(lines)


STAGE_LINE = "TASK STAGE: {stage} (SKILL.md, Stages)."
PLAN_CLOSED_LINE = "Plan gate closed: all feedback is implementation work; user plan edits: in PLAN.md."
PLAN_CLOSED = (
    "The plan gate is closed: the user approved PLAN.md, and PLAN to IMPL is one-way. Only the "
    "user's task reviews reopens it, through pair.py fresh --then reviews (sadensmol-review references/plan-steps.md). "
    "All feedback is implementation work: decision loop, builder or "
    "fixer, pre-PR diff gate with the code delta. When the user asks for a plan change, edit "
    "PLAN.md along the way and implement it, with no discussion. No planner, no plan diff, no "
    "plan gate, no stage change, no restart for it. Ask the user only for critical decisions "
    "(SKILL.md, Autonomy). Resolve other choices, log them, and implement. User decisions go to "
    f"{USER_DECISIONS_FILE} through pair.py user-decided (SKILL.md, Stages).")
UNKNOWN_STAGE_NOTE = (
    "TASK STAGE: this pair started before the stage was recorded, so it is PLAN now. Only "
    "when the user explicitly approved PLAN.md, run python3 {py} fresh --base {base} --then impl "
    "(SKILL.md, Stages); never infer the approval from PLAN.md.")


def stage_note(base: Path, cfg: dict, role: str, session_id: object) -> str:
    """The stage line for a hook; records an unknown stage as plan and the session id.

    The session id changes after /clear, and `stage` resumes the recorded one. A Claude
    session id goes to the config; an agy conversation id goes to the role's session file,
    which harness/antigravity/hook.py also writes (agy cannot take an id up front).
    """
    changed = False
    if cfg.get("stage") != "impl" and impl_reached(base):
        cfg["stage"] = "impl"
        changed = True
    note = STAGE_LINE.format(stage=str(cfg.get("stage", "")).upper())
    if cfg.get("stage") == "impl":
        note = f"{note} {PLAN_CLOSED_LINE}"
    if cfg.get("stage") not in STAGES:
        cfg["stage"] = "plan"
        note = UNKNOWN_STAGE_NOTE.format(py=PAIR_PY, base=base)
        changed = True
    sessions = cfg.setdefault("claude_session", {})
    if (isinstance(session_id, str) and UUID_RE.fullmatch(session_id)
            and cfg["roles"][role]["kind"] == "claude" and sessions.get(role) != session_id):
        sessions[role] = session_id
        changed = True
    if (isinstance(session_id, str) and SESSION_ID_RE.fullmatch(session_id)
            and cfg["roles"][role]["kind"] == "antigravity"):
        path = agy_session_file(base, role, True)
        if read_agy_session(path) != session_id:
            with contextlib.suppress(OSError, PairError):
                write_agy_session(path, session_id)
    if changed:
        try:
            save_config(base, cfg)
        except OSError:
            pass  # the next hook run records it
    return note


def cmd_user_prompt(args: argparse.Namespace) -> int:
    """UserPromptSubmit hook of a Claude Code or Antigravity agent in pair mode.

    Forwards what the user typed to the peer and reminds this agent, in its
    context, that a clear message is handled alone and a hard one by the pair. It
    never blocks the prompt: on any failure it only says so in the context.
    """
    peer = other(args.role)
    try:
        payload = json.load(sys.stdin)
        prompt = str(payload.get("prompt", "")).strip()
    except (json.JSONDecodeError, AttributeError):
        payload, prompt = {}, ""
    # the first prompt of an agy launch carries the standing instructions after the first
    # prompt itself: they are what claude gets as its system prompt, never a user message
    prompt = prompt.split(AGY_BRIEF_SEP, 1)[0].strip()
    # claude code also fires the hook for background-task notifications, which no user typed
    if not prompt or prompt.startswith("<task-notification>"):
        return 0
    errors = (PairError, OSError, KeyError, ValueError, subprocess.TimeoutExpired)
    reminder = PAIR_REMINDER_DIRECT
    try:
        base = resolve_base(args.base)
        cfg = load_config(base)
        if uses_threads(cfg, args.role):
            reminder = PAIR_REMINDER
        stage_line = stage_note(base, cfg, args.role, payload.get("session_id"))
        if FRESH_PROMPT_RE.match(prompt):
            # the first prompt of a `fresh` restart comes from the launcher, not the user
            print(stage_line)
            return 0
        if peer == "reviewer":
            # a relay of every user message cost the reviewer a turn each and drew no
            # action; a hard message reaches it as a DECISION: or a liaison thread
            print(reminder.format(forwarded=NOT_FORWARDED, peer=peer))
            print(stage_line)
            print_threads_and_waiter(base, cfg, args.role, errors)
            return 0
        release_held(base, peer)
        rec = bus_send(base, "user", peer, user_said(base, cfg, args.role, prompt))
    except errors as exc:
        print(reminder.format(
            forwarded=(f"pair.py could NOT forward this user message to the {peer} ({exc}). "
                       f"Send it to the {peer} yourself, in the user own words."),
            peer=peer))
        return 0
    try:
        with open(os.devnull, "w") as quiet:
            stdout, sys.stdout = sys.stdout, quiet
            try:
                code = deliver(base, cfg, peer, rec)
            finally:
                sys.stdout = stdout
        forwarded = f"pair.py forwarded this user message verbatim to the {peer}."
        if code:
            forwarded = (f"pair.py queued this user message for the {peer}, which is not "
                         "listening now; it arrives with its next wait. Do not send it again.")
    except errors as exc:
        # the message stays unread in the journal; the next flush or wait delivers it
        forwarded = (f"pair.py queued this user message for the {peer}, but could not "
                     f"wake it ({exc}). Do not send it again; tell the user in one line that "
                     f"the {peer} is not reachable.")
    print(reminder.format(forwarded=forwarded, peer=peer))
    print(stage_line)
    print_threads_and_waiter(base, cfg, args.role, errors)
    return 0


NOT_FORWARDED = ("pair.py does not forward user messages to the reviewer: a hard one "
                 "reaches it only through the pair.")


def print_threads_and_waiter(base: Path, cfg: dict, role: str, errors: tuple) -> None:
    """The thread routes and, when the waiter is down, its backlog and re-arm note."""
    if uses_threads(cfg, role):
        try:
            routes = thread_routes(base, cfg)
        except errors:
            routes = ""
        if routes:
            print(routes)
    try:
        idle_marker(base, role).unlink(missing_ok=True)  # a user message is new work
        kind = cfg["roles"][role]["kind"]
        note = waiter_down_note(base, role, kind=kind) if kind in WAITER_KINDS else ""
    except errors:
        note = ""
    if note:
        print(note)


def claude_settings(base: Path, role: str) -> dict:
    args = f"--base {shlex.quote(str(base))} --role {role}"
    prompt = f"python3 {shlex.quote(str(PAIR_PY))} user-prompt {args}"
    start = f"python3 {shlex.quote(str(PAIR_PY))} session-start {args}"
    guard = f"python3 {shlex.quote(str(PAIR_PY))} guard {args}"
    edit_guard = f"python3 {shlex.quote(str(PAIR_PY))} edit-guard {args}"
    hooks = {"hooks": {
        "UserPromptSubmit": [
            {"hooks": [{"type": "command", "command": prompt, "timeout": 20}]}],
        # a wait exits after each batch; these catch one nobody started again
        "PostToolUse": [{"hooks": [{"type": "command", "command": guard, "timeout": 20}]}],
        "Stop": [{"hooks": [{"type": "command", "command": guard, "timeout": 20}]}],
        # /clear (typed as /clear, /new or /reset) keeps the process and its old waiter
        "SessionStart": [
            {"matcher": "clear", "hooks": [{"type": "command", "command": start, "timeout": 20}]}],
    }}
    if role == "writer":
        # a file of a decision still under discussion in a pair thread is not typed yet
        hooks["hooks"]["PreToolUse"] = [{"matcher": EDIT_TOOLS, "hooks": [
            {"type": "command", "command": edit_guard, "timeout": 20}]}]
    return hooks


WAITER_DOWN = (
    "PAIR WAITER DOWN: your pair.py wait is not running (it delivered a batch and you did not "
    "start it again, or it stopped), so the {peer}'s messages do not reach you. Before any "
    "other step, start python3 {py} wait --base {base} --role {role} {how} "
    "(it has no timeout), then handle the messages above, if any, per pair.md. "
    "If the task is finished and nothing is pending, run python3 {py} idle --base {base} "
    "--role {role} instead and end the turn.")


def idle_marker(base: Path, role: str) -> Path:
    return pair_dir(base) / f"idle-{role}"


IDLE_NOTE = (
    "PAIR IDLE: the {role} has no work. Its waiter is stopped and the pair hooks stay quiet "
    "until new work arrives. Do NOT start the wait again; end your turn. A user message "
    "ends idle mode.")


def waiter_down_note(base: Path, role: str, stop: bool = False, kind: str = "claude") -> str:
    """Hand over the backlog of a dead waiter and say how to re-arm it; '' when listening.

    A wait that delivered a batch counts as down once the grace passes, or at once when the
    agent stops: it was not started again. An idle agent with nothing queued is left
    alone: there is nothing to wait for.
    """
    state = waiter_state(base, role)
    if state == "listening" or (state == "handling" and not stop
                                and not restart_overdue(base, role)):
        return ""
    messages = unread(base, role)
    marker = idle_marker(base, role)
    if marker.exists():
        if not messages:
            return ""
        marker.unlink(missing_ok=True)  # a queued message is new work
    parts = []
    # a waiter that just started may have taken them
    messages = take_unread(base, role) if messages else []
    if messages:
        parts.append(f"PAIR MESSAGES for the {role} ({len(messages)}), queued while no waiter ran:")
        parts.append(render_all(messages))
    parts.append(WAITER_DOWN.format(peer=other(role), py=PAIR_PY, base=base, role=role,
                                    how=BACKGROUND_HOW[kind]))
    return "\n".join(parts)


STOP_ASKS = (
    "PAIR STOP CHECK: your reply asks for permission or says it waits for the user, and this "
    "turn made no ask-user call. Decide a non-critical point yourself, log it and go on "
    "(SKILL.md, Autonomy). Ask a critical decision through ask-user. At the plan or pre-PR "
    "diff gate, end the turn again.")
ASKS_RE = re.compile(r"\b(shall i|should i|do you want me to|want me to|tell me if|"
                     r"let me know if|waiting for (you|your))\b", re.IGNORECASE)
ASK_USER_TOOLS = ("AskUserQuestion", "ask_question")
# the step types of an agy transcript (harness/antigravity/antigravity.md, session-transcript)
AGY_USER_STEP = "USER_INPUT"
AGY_MODEL_STEP = "PLANNER_RESPONSE"


def asks_instead_of_deciding(payload: dict) -> bool:
    """True when the turn's last reply asks the user in chat with no ask-user call."""
    text, asked = payload.get("last_assistant_message"), False
    try:
        lines = Path(str(payload.get("transcript_path", ""))).read_text(
            encoding="utf-8").splitlines()
    except (OSError, ValueError):
        lines = []
    for raw in reversed(lines):
        try:
            entry = json.loads(raw)
        except ValueError:
            continue
        if not isinstance(entry, dict):
            continue
        if entry.get("type") == AGY_USER_STEP:
            break  # an agy transcript: the turn starts at the user's input
        if entry.get("type") == AGY_MODEL_STEP:
            for call in entry.get("tool_calls") or []:
                if isinstance(call, dict) and call.get("name") in ASK_USER_TOOLS:
                    asked = True
            if text is None and isinstance(entry.get("content"), str):
                text = entry["content"]
            continue
        content = (entry.get("message") or {}).get("content")
        if entry.get("type") == "user":
            typed = content if isinstance(content, str) else " ".join(
                b.get("text", "") for b in content or [] if b.get("type") == "text")
            if typed and not typed.startswith("<task-notification>"):
                break  # the turn starts at the user's message
            continue
        if entry.get("type") != "assistant" or not isinstance(content, list):
            continue
        for block in content:
            if block.get("type") == "tool_use" and block.get("name") in ASK_USER_TOOLS:
                asked = True
            elif block.get("type") == "text" and text is None:
                text = block.get("text", "")
    return bool(text) and not asked and bool(ASKS_RE.search(str(text)[-600:]))


WAIT_START_RE = re.compile(r"pair\.py['\"]?\s+wait\b")


def starts_wait(payload: dict) -> bool:
    """True for the tool call that starts `pair.py wait` (a background shell, or a Monitor)."""
    tool = payload.get("tool_name")
    if tool == "Monitor":
        return True
    tool_input = payload.get("tool_input") or {}
    # agy's run_command names its command CommandLine
    command = tool_input.get("command") or tool_input.get("CommandLine") or ""
    return tool in ("Bash", "run_command") and bool(WAIT_START_RE.search(str(command)))


def cmd_guard(args: argparse.Namespace) -> int:
    """PostToolUse and Stop hook of a Claude Code or Antigravity agent in pair mode.

    A `wait` exits after each batch, and an agent busy with long work forgets to start
    it again: the peer's messages then pile up unseen. This hands the backlog over and
    tells the agent to re-arm. It never fails the tool call or the stop.
    """
    try:
        payload = json.load(sys.stdin)
    except (json.JSONDecodeError, ValueError):
        payload = {}
    if not isinstance(payload, dict):
        return 0
    event = payload.get("hook_event_name", "")
    if event == "PostToolUse" and args.role == "writer":
        # a builder subagent's edit lands too
        with contextlib.suppress(PairError, OSError, KeyError, ValueError):
            base = resolve_base(args.base)
            note_landed(base, load_config(base), payload)
    if payload.get("agent_id"):
        return 0  # a subagent must never take the main agent's messages
    if event == "PostToolUse" and starts_wait(payload):
        return 0  # the call that starts the waiter, before its pid file exists
    if event == "Stop":
        # the turn ends: the FYIs and LANDED notes held for the peer must not wait for a
        # next message that may never come
        with contextlib.suppress(PairError, OSError, KeyError, ValueError):
            release_to_peer(resolve_base(args.base), args.role)
    if event == "Stop" and payload.get("stop_hook_active"):
        return 0  # already blocked once: never loop
    errors = (PairError, OSError, KeyError, ValueError)
    try:
        base = resolve_base(args.base)
        cfg = load_config(base)
        kind = cfg["roles"][args.role]["kind"]
        if kind not in WAITER_KINDS:
            return 0
        note = waiter_down_note(base, args.role, stop=event == "Stop", kind=kind)
    except errors:
        return 0
    if not note and event == "Stop" and asks_instead_of_deciding(payload):
        note = STOP_ASKS
    if not note:
        return 0
    if event == "Stop":
        print(json.dumps({"decision": "block", "reason": note}))
    else:
        print(json.dumps({"hookSpecificOutput": {"hookEventName": event or "PostToolUse",
                                                 "additionalContext": note}}))
    return 0


EDIT_DENIED = ("PAIR: {file} belongs to pair thread {id} ({topic}), which is still open: "
               "its decision is not agreed yet. Do other work, or end the turn; the liaison "
               "returns the decision (pair.md, Liaison). Mechanical work inside an agreed "
               "decision is never blocked: only an open thread blocks its files.")


def cmd_edit_guard(args: argparse.Namespace) -> int:
    """PreToolUse hook of a Claude or Antigravity writer: refuse an edit to a file of an
    open thread.

    It covers the writer and its subagents (builders, fixers, a planner). It never fails the
    tool call on its own error: a broken guard must not stop the work.
    """
    try:
        payload = json.load(sys.stdin)
        tool_input = payload.get("tool_input") or {}
        target = tool_input.get("file_path") or tool_input.get("notebook_path")
        if not target:
            return 0
        base = resolve_base(args.base)
        path = Path(target)
        if not path.is_absolute():
            path = Path(payload.get("cwd") or base) / path
        rel = os.path.relpath(path.resolve(), base.resolve())
        if rel.startswith("..") or rel.startswith(".pair" + os.sep):
            return 0
        for _dir, meta in all_threads(base):
            if meta["status"] != "open":
                continue
            for theirs in meta["files"]:
                if overlaps(rel, theirs):
                    print(json.dumps({"hookSpecificOutput": {
                        "hookEventName": "PreToolUse", "permissionDecision": "deny",
                        "permissionDecisionReason": EDIT_DENIED.format(
                            file=rel, id=meta["id"], topic=meta["topic"])}}))
                    return 0
    except (PairError, OSError, KeyError, ValueError, AttributeError, TypeError):
        return 0
    return 0


SESSION_START_NOTE = (
    "PAIR MODE resumed after /clear: you are still the {role_upper} of the pair, the "
    "{peer} runs in the {pane} pane. pair.py stopped your old waiter{focused}. Re-read "
    "{pair_md}, then PLAN.md, {base}/.pair/decisions.md (every pair decision so far) and "
    "{base}/" + USER_DECISIONS_READ + " to catch up, and the latest files in "
    "{base}/.pair/bus.jsonl (newest last) for what they do not cover.{rearm}")

SESSION_START_REARM = " Start python3 {py} wait --base {base} --role {role} now {how}."
SESSION_START_IDLE = " You are idle (no work): do not start the wait until new work arrives."


def cmd_session_start(args: argparse.Namespace) -> int:
    """SessionStart hook (matcher clear) of a Claude Code or Antigravity agent in pair mode."""
    errors = (PairError, OSError, KeyError, ValueError, subprocess.TimeoutExpired)
    try:
        base = resolve_base(args.base)
        cfg = load_config(base)
    except errors:
        return 0
    role, peer = args.role, other(args.role)
    try:
        payload = json.load(sys.stdin)
    except (json.JSONDecodeError, ValueError):
        payload = {}
    # /clear starts a new conversation id: `stage` must resume this one
    stage = stage_note(base, cfg, role, payload.get("session_id") if isinstance(payload, dict)
                       else None)
    retire_waiter(base, role)
    focused = ""
    if cfg["roles"][peer]["kind"] == "opencode":
        try:
            focus_opencode(cfg)
            focused = f" and put the {peer} pane back on the pair session"
        except errors:
            pass
    how = BACKGROUND_HOW.get(cfg["roles"][role]["kind"], BACKGROUND_HOW["claude"])
    rearm = (SESSION_START_IDLE if idle_marker(base, role).exists()
             else SESSION_START_REARM.format(py=PAIR_PY, base=base, role=role, how=how))
    print(SESSION_START_NOTE.format(role_upper=role.upper(), role=role, peer=peer,
                                    pane=PANES[peer], focused=focused, base=base,
                                    pair_md=SKILL_DIR / "pair.md", rearm=rearm))
    print(stage)
    return 0


def claude_settings_file(base: Path, role: str) -> Path:
    return pair_dir(base) / f"claude-{role}-settings.json"


SUPERSEDED = ("SUPERSEDED: a newer pair.py wait of the {role} took over this one. "
              "Do NOT start another wait for it.")


def recorded_waiter(base: Path, role: str) -> int | None:
    try:
        return int(waiter_pid_file(base, role).read_text().strip())
    except (FileNotFoundError, ValueError):
        return None


def retire_waiter(base: Path, role: str, pid: int | None = None) -> None:
    """Stop the recorded waiter of `role`, e.g. one a /clear left running.

    Two waiters race for one box, and the old one hands the batch to a
    conversation that no longer exists.
    """
    pid = recorded_waiter(base, role) if pid is None else pid
    if pid is None:
        return
    if pid == os.getpid() or not pid_alive(pid):
        return
    command = subprocess.run(["ps", "-o", "command=", "-p", str(pid)], capture_output=True,
                             text=True, check=False).stdout
    # a recycled pid is someone else's process
    if "pair.py" in command and " wait " in command and f"--role {role}" in command:
        try:
            os.kill(pid, signal.SIGTERM)
        except ProcessLookupError:
            pass


def release_to_peer(base: Path, role: str) -> None:
    """Send the FYIs `role` held for its peer as one message. A Claude peer reads it with its
    next wait; an OpenCode peer gets it now (a send would mark a Claude peer blocked)."""
    peer = other(role)
    if release_held(base, peer) is None:
        return
    try:
        cfg = load_config(base)
        if cfg["roles"][peer]["kind"] == "opencode":
            with contextlib.redirect_stdout(io.StringIO()):
                flush_opencode(base, cfg, peer)
    except (PairError, OSError, KeyError):
        pass  # the message stays unread in the journal for its next flush


def cmd_idle(args: argparse.Namespace) -> int:
    """Enter idle mode: no work left, so stop the waiter and silence the re-arm nags."""
    base = resolve_base(args.base)
    # the marker goes first: the guard after this call must not see a bare dead waiter
    idle_marker(base, args.role).write_text("idle\n")
    retire_waiter(base, args.role)
    # the FYIs this agent held for the peer must not wait for work that may never come
    # (a Claude peer reads them with its next wait; a send now would mark it blocked)
    release_to_peer(base, args.role)
    print(IDLE_NOTE.format(role=args.role))
    return 0


def cmd_wait(args: argparse.Namespace) -> int:
    base = resolve_base(args.base)
    role = args.role
    pid_file = waiter_pid_file(base, role)
    old = recorded_waiter(base, role)
    # claim the pid file first: the old waiter then knows a newer one superseded it
    pid_file.write_text(f"{os.getpid()}\n")
    retire_waiter(base, role, old)
    idle_marker(base, role).unlink(missing_ok=True)

    def stopped(_signum, _frame):
        try:
            mine = pid_file.read_text().strip() == str(os.getpid())
        except FileNotFoundError:
            mine = False
        if mine:
            # killed by its owner (a stopped background shell or Monitor, a /clear)
            pid_file.unlink(missing_ok=True)
        else:
            print(SUPERSEDED.format(role=role))
            sys.stdout.flush()
        stop_event_streams()  # os._exit skips atexit
        # skip the finally below: the pid file is gone or belongs to the newer waiter
        os._exit(0)

    signal.signal(signal.SIGTERM, stopped)
    deadline = time.monotonic() + args.timeout if args.timeout else None
    delivered = False
    cfg = load_config(base)
    health = None
    if role == "writer" and cfg["roles"]["reviewer"]["kind"] == "opencode" \
            and cfg["opencode"].get("session"):
        health = ReviewerHealth(base, cfg)
    elif role == "writer" and cfg["roles"]["reviewer"]["kind"] in WAITER_KINDS:
        health = ProcessHealth(base, cfg)
    try:
        with BusWatch(base) as watch:
            while True:
                messages = take_unread(base, role)
                if messages:
                    print(f"PAIR MESSAGES for the {role} ({len(messages)}):")
                    print(render_all(messages))
                    if args.follow:
                        # under the Monitor tool each batch is one event; keep listening
                        sys.stdout.flush()
                        continue
                    print(f"Start the wait again in the background first, then handle them: "
                          f"python3 {PAIR_PY} wait --base {base} --role {role}")
                    sys.stdout.flush()
                    delivered = True
                    return 0
                if health is not None:
                    health.check()  # a note it writes wakes the watch below at once
                left = WATCH_SECONDS
                if deadline is not None:
                    left = deadline - time.monotonic()
                    if left <= 0:
                        return 4
                watch.wait(min(left, WATCH_SECONDS))
    finally:
        try:
            if pid_file.read_text().strip() == str(os.getpid()):
                if delivered:
                    pid_file.write_text(f"{HANDLING} {int(time.time())}\n")
                else:
                    pid_file.unlink()
        except FileNotFoundError:
            pass


def agent_kind(argv: list | None) -> str:
    # agy first: an agy started with a claude-* model names claude on its command line
    for kind in ("antigravity", "opencode", "claude"):
        if runs(argv, kind):
            return kind
    return "none"


def is_paired(base_arg: str | None, node: dict) -> bool:
    try:
        base = resolve_base(base_arg)
    except PairError:
        return False
    if base_arg and base.resolve() != Path(base_arg).resolve():
        return False
    reviewer = load_config(base)["roles"]["reviewer"]["kind"]
    return bool(node.get("hasSplit")) and runs(node.get("splitForeground"), reviewer)


def cmd_inspect(args: argparse.Namespace) -> int:
    node = find_session(args.session)
    if args.get == "writer":
        print(agent_kind(node.get("foreground")))
    elif args.get == "status":
        print(node.get("status") or "idle")
    else:
        print("1" if is_paired(args.base, node) else "0")
    return 0


UUID_RE = re.compile(r"[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}")


def respawn(old: str, name: str, cwd: str, command: str) -> str:
    """Replace a session with a new one right after it, then close the old one."""
    try:
        tint = find_session(old).get("tint")
    except PairError:
        tint = None
    out = ctl("session", "new", "--cwd", cwd, "--name", name,
              "--after", old, "--no-select", "--command", command)
    match = UUID_RE.search(out)
    if not match:
        raise PairError(f"agtermctl session new printed no session id: {out.strip()}")
    if tint:
        try:
            ctl("session", "tint", tint, "--target", match.group(0))
        except (PairError, OSError, subprocess.TimeoutExpired):
            pass
    if os.environ.get("AGTERM_SESSION_ID", "").lower() == old.lower():
        # this process runs inside the old session: close it once we have returned
        ctl_bin = os.environ.get("AGTERMCTL", "agtermctl")
        subprocess.Popen(["/bin/sh", "-c", f"sleep 2; {shlex.quote(ctl_bin)} session close "
                          f"--target {shlex.quote(old)}"],
                         stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                         start_new_session=True)
    else:
        ctl("session", "close", "--target", old)
    return match.group(0)


def cmd_respawn(args: argparse.Namespace) -> int:
    refuse_live_companions(args.old)
    print(respawn(args.old, args.name, args.cwd, args.command))
    return 0


def cmd_flush(args: argparse.Namespace) -> int:
    base = resolve_base(args.base)
    cfg = load_config(base)
    kind = cfg["roles"][args.to]["kind"]
    if kind != "opencode":
        raise PairError(f"the {args.to} runs in {KIND_LABELS[kind]}; its next wait delivers "
                        "the backlog")
    release_held(base, args.to)
    flush_opencode(base, cfg, args.to)
    print(json.dumps({"flushed": True}))
    return 0


def opencode_up() -> bool:
    try:
        OpenCodeApi().request("GET", "/api/info")
    except PairError:
        return False
    return True


def cmd_log(args: argparse.Namespace) -> int:
    records = bus_records(resolve_base(args.base))
    if args.ch:
        records = [r for r in records if r["ch"] == args.ch]
    if args.last:
        records = records[-args.last:]
    if records:
        print(render_all(records))
    return 0


def cmd_status(args: argparse.Namespace) -> int:
    base = resolve_base(args.base)
    cfg = load_config(base)
    unknown = cfg.get("stage") not in STAGES
    note = stage_note(base, cfg, "writer", None)
    out: dict = {"base": str(base), "stage": cfg["stage"], "roles": {}}
    if unknown:
        out["stage_note"] = note
    for role in ROLES:
        kind = cfg["roles"][role]["kind"]
        reachable = waiter_alive(base, role) if kind in WAITER_KINDS else opencode_up()
        out["roles"][role] = {"kind": kind, "pane": PANES[role], "reachable": reachable,
                              "unread": len(unread(base, role))}
    with bus_lock(base) as state:
        if state.get("pending"):
            out["pending"] = state["pending"]
    print(json.dumps(out, indent=2))
    return 0


def exclude_from_git(base: Path, entry: str = "/.pair/") -> None:
    """Keep .pair/ out of `git status` when the worktree base is itself a repo."""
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
    if entry not in lines:
        path.write_text("\n".join([*lines, entry]) + "\n")


def single_record(base: Path) -> dict:
    try:
        rec = json.loads((base / STAGE_FILE).read_text())
    except FileNotFoundError:
        return {}
    except json.JSONDecodeError as exc:
        raise PairError(f"{base / STAGE_FILE} is not JSON: {exc}") from exc
    return rec if isinstance(rec, dict) else {}


def is_pair(base: Path, single: bool) -> bool:
    """Pair mode keeps the stage in .pair/config.json, a single session in .task-stage.

    --single: a single session opened beside a pair (task switch --single).
    """
    return not single and (pair_dir(base) / "config.json").is_file()


def impl_reached(base: Path) -> bool:
    """One impl record is enough: a stale record of the other mode never reopens the plan."""
    pair_cfg = pair_dir(base) / "config.json"
    return ((pair_cfg.is_file() and load_config(base).get("stage") == "impl")
            or single_record(base).get("stage") == "impl")


def refuse_plan_reopen(base: Path) -> None:
    if impl_reached(base):
        raise PairError(PLAN_CLOSED)


def reopen_plan(base: Path) -> None:
    """task reviews: clear the impl stage in both records, so no stale one keeps it."""
    pair_cfg = pair_dir(base) / "config.json"
    if pair_cfg.is_file():
        cfg = load_config(base)
        if cfg.get("stage") == "impl":
            cfg["stage"] = "plan"
            save_config(base, cfg)
    single = single_record(base)
    if single.get("stage") == "impl":
        single["stage"] = "plan"
        save_record(base, True, single)


def load_record(base: Path, single: bool) -> dict:
    rec = load_config(base) if is_pair(base, single) else single_record(base)
    if impl_reached(base):
        rec["stage"] = "impl"
    return rec


def save_record(base: Path, single: bool, rec: dict) -> None:
    if is_pair(base, single):
        save_config(base, rec)
        return
    path = base / STAGE_FILE
    tmp = path.with_name(STAGE_FILE + ".tmp")
    tmp.write_text(json.dumps(rec, indent=2) + "\n")
    tmp.replace(path)
    exclude_from_git(base, f"/{STAGE_FILE}*")


def record_stage(rec: dict) -> str:
    """The recorded stage; an unknown one (a session older than stages) is plan."""
    if rec.get("stage") not in STAGES:
        rec["stage"] = "plan"
    return rec["stage"]


def claude_transcript_exists(session_id: str) -> bool:
    root = Path(os.environ.get("CLAUDE_CONFIG_DIR") or Path.home() / ".claude") / "projects"
    return any(root.glob(f"*/{session_id}.jsonl"))


def stage_flags(base: Path, rec: dict, role: str, pair: bool) -> str:
    """The claude flags of the stage: resume the recorded conversation, or start a new one
    under a recorded id. Updates `rec`; the caller saves it."""
    stage = record_stage(rec)
    if pair:
        sessions = rec.setdefault("claude_session", {})
        # a single session turned into the writer of a pair goes on with its conversation
        sid = sessions.get(role) or (single_record(base).get("claude_session")
                                     if role == "writer" and not rec.get("fresh") else None)
    else:
        sid = rec.get("claude_session")
    if sid and claude_transcript_exists(sid):
        flag = f"--resume {sid}"
    else:
        # a recorded id whose session never started is still free
        sid = sid or str(uuid.uuid4())
        flag = f"--session-id {sid}"
    if pair:
        rec["claude_session"][role] = sid
    else:
        rec["claude_session"] = sid
    baseline = CLAUDE_REVIEWER_MODEL if pair and role == "reviewer" else MODELS[stage]["claude"]
    eff = eval_stage_model("claude-code", "anthropic", stage, role if pair else "writer",
                           baseline, base=base, session_id=sid)
    flags = f"{flag} --model {eff['model']} --effort {eff['effort']}"
    if rec.get("fresh"):
        flags = " ".join(filter(None, (flags, fresh_claude_flags(base, role, pair))))
    return flags


# a test or another machine points this at its own agy data folder
AGY_DIR_ENV = "AGY_DATA_DIR"


def agy_data_dir() -> Path:
    return Path(os.environ.get(AGY_DIR_ENV) or Path.home() / ".gemini" / "antigravity-cli")


def agy_conversation_exists(conversation: str) -> bool:
    root = agy_data_dir()
    return ((root / "conversations" / f"{conversation}.db").is_file()
            or (root / "brain" / conversation).is_dir())


def agy_session_file(base: Path, role: str, pair: bool) -> Path:
    """The file the agy of a role writes its conversation id to (AGY_SESSION_FILE)."""
    return pair_dir(base) / f"agy-{role}.session" if pair else base / AGY_SINGLE_SESSION_FILE


def agy_settings_file(base: Path, role: str, pair: bool) -> Path:
    """The agy --settings file of a role: it trusts the base (AGY_SINGLE_SETTINGS_FILE)."""
    return (pair_dir(base) / f"agy-{role}.settings.json" if pair
            else base / AGY_SINGLE_SETTINGS_FILE)


def same_folder(path: str, base: Path) -> bool:
    return os.path.isabs(path) and os.path.realpath(path) == os.path.realpath(base)


def agy_trusted_paths(base: Path, settings_file: Path) -> list[str]:
    """Every path of the base that agy may see as its $PWD: the physical path, the --base
    of this call and the caller's $PWD when they name the base, and the logical paths an
    earlier call wrote (a restart may run from a shell that has only the physical one)."""
    try:
        earlier = json.loads(settings_file.read_text(encoding="utf-8")).get("trustedWorkspaces")
    except (OSError, ValueError, AttributeError):
        earlier = None
    candidates = [os.path.realpath(base), str(base), *CALL_BASES, os.environ.get("PWD", ""),
                  *(p for p in earlier or () if isinstance(p, str))]
    paths: list[str] = []
    for path in candidates:
        path = os.path.normpath(path) if path else path
        if path and same_folder(path, base) and path not in paths:
            paths.append(path)
    return paths


def write_agy_settings(base: Path, role: str, pair: bool) -> Path:
    path = agy_settings_file(base, role, pair)
    path.parent.mkdir(parents=True, exist_ok=True)
    settings = {"trustedWorkspaces": agy_trusted_paths(base, path)}
    tmp = path.with_name(path.name + ".tmp")
    tmp.write_text(json.dumps(settings, indent=2) + "\n", encoding="utf-8")
    tmp.replace(path)
    return path


def read_agy_session(path: Path) -> str | None:
    try:
        text = path.read_text(encoding="utf-8").strip()
    except OSError:
        return None
    return text if SESSION_ID_RE.fullmatch(text) else None


def write_agy_session(path: Path, conversation: str) -> None:
    if not SESSION_ID_RE.fullmatch(conversation):
        raise PairError(f"{conversation} is not an agy conversation id")
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_name(path.name + ".tmp")
    tmp.write_text(conversation + "\n", encoding="utf-8")
    tmp.replace(path)


def agy_flags(base: Path, rec: dict, role: str, pair: bool) -> tuple[str, Path]:
    """The agy flags of the stage and the role's session file.

    agy cannot take a conversation id up front, so the id is never assigned here: it is
    read from the session file that the session's hook wrote. A recorded conversation
    resumes; a missing file, or a conversation agy no longer has, starts a new one. A
    `fresh` restart drops the file first, except for the reviewer that keeps its
    conversation (WRITER_ONLY_FRESH)."""
    stage = record_stage(rec)
    path = agy_session_file(base, role, pair)
    fresh = rec.get("fresh")
    if fresh and not (pair and role == "reviewer" and fresh in WRITER_ONLY_FRESH):
        path.unlink(missing_ok=True)
        conversation = None
    else:
        conversation = read_agy_session(path)
        if conversation is None and pair and role == "writer":
            # a single session turned into the writer of a pair goes on with its conversation
            conversation = read_agy_session(agy_session_file(base, role, False))
    baseline_slug = MODELS[stage]["antigravity"]["model"]
    base_model, _, base_eff = baseline_slug.rpartition("-")
    eff = eval_stage_model(
        "antigravity",
        "google",
        stage,
        role if pair else "writer",
        {"model": f"google-ai-plan/{base_model}", "effort": base_eff, "agy_model": baseline_slug},
        base=base,
        session_id=conversation,
    )
    agy_model = eff.get("agy_model") or baseline_slug
    flags = [f"--model {agy_model}", "--dangerously-skip-permissions"]
    if conversation and agy_conversation_exists(conversation):
        flags.append(f"--conversation {conversation}")
    return " ".join(flags), path


def refuse_shell_special(*texts: object) -> None:
    """The launchers nest the agy line in '...' on a shell line, with "..." inside."""
    bad = sorted(SHELL_SPECIAL.intersection("".join(str(t) for t in texts)))
    if bad:
        raise PairError(f"the agy start line would contain shell-special characters {bad} "
                        "(from a path or a prompt); the launcher cannot quote them")


def agy_start_line(base: Path, rec: dict, role: str, pair: bool, text: str,
                   log_file: Path | None = None, exec_: bool = False) -> str:
    """The shell line that starts agy for a role: ensure-agy first, then agy with the pair
    environment, the stage flags and `text` as its first prompt (-i).

    `text` goes in "..." as it is: the caller checks it, and may use $(cat <file>)."""
    flags, session_file = agy_flags(base, rec, role, pair)
    settings_file = agy_settings_file(base, role, pair)
    env = [f"AGY_SESSION_FILE=\"{session_file}\""]
    if pair:
        # harness/antigravity/hook.py runs the pair hooks of this role when both are set
        env = [f"PAIR_BASE=\"{base}\"", f"PAIR_ROLE={role}", *env]
    log = f" --log-file \"{log_file}\"" if log_file else ""
    refuse_shell_special(AGY_ENSURE, session_file, settings_file, base, log_file or "")
    write_agy_settings(base, role, pair)
    return (f"AGY=$(sh \"{AGY_ENSURE}\" --require-login) && {'exec ' if exec_ else ''}env "
            f"{' '.join(env)} \"$AGY\" --settings \"{settings_file}\" {flags}{log} "
            f"-i \"{text}\"")


def agy_text(prompt: str, system: str) -> str:
    """The -i text of an agy launch: the first prompt, then the standing instructions."""
    return f"{prompt} {AGY_BRIEF_SEP} {system}" if system else prompt


def cmd_agy_command(args: argparse.Namespace) -> int:
    """Print the start line of an agy writer (or single session) on the task stage."""
    base = Path(args.base).resolve()
    pair = is_pair(base, args.single)
    if args.role == "reviewer" and not pair:
        raise PairError("--role reviewer needs a pair (.pair/config.json)")
    rec = load_record(base, args.single)
    record_launcher(rec, args)
    if not pair:
        rec["harness"] = "antigravity"
    if args.resume_id:
        # the agy that runs the launcher: its conversation is the one to resume
        write_agy_session(agy_session_file(base, args.role, pair), args.resume_id)
    text = agy_text(args.prompt or AGY_IDLE_PROMPT, args.system or "")
    refuse_shell_special(text)
    line = agy_start_line(base, rec, args.role, pair, text)
    save_record(base, args.single, rec)
    if not pair:
        exclude_from_git(base, f"/{AGY_SINGLE_SESSION_FILE}*")
        exclude_from_git(base, f"/{AGY_SINGLE_SETTINGS_FILE}*")
    print(line)
    return 0


# plugins whose SessionStart hook loads a skill into every new conversation. A `fresh`
# conversation runs them without their hooks: their skills load on request only.
AUTO_CONTEXT_PLUGINS = ("superpowers@claude-plugins-official",)
FRESH_DIR = ".task-fresh"


def enabled_plugin_root(plugin_id: str) -> Path | None:
    """The install directory of a plugin the user enabled; None when it is not."""
    root = Path(os.environ.get("CLAUDE_CONFIG_DIR") or Path.home() / ".claude")
    try:
        enabled = json.loads((root / "settings.json").read_text()).get("enabledPlugins") or {}
        installed = json.loads((root / "plugins" / "installed_plugins.json").read_text())
    except (OSError, json.JSONDecodeError):
        return None
    if enabled.get(plugin_id) is not True:
        return None
    for entry in installed.get("plugins", {}).get(plugin_id) or []:
        path = Path(entry.get("installPath", ""))
        if path.is_dir():
            return path
    return None


def fresh_claude_flags(base: Path, role: str, pair: bool) -> str:
    """The --settings and --plugin-dir flags of a `fresh` Claude conversation; '' when no
    AUTO_CONTEXT_PLUGINS plugin is enabled.

    Each such plugin is switched off and loaded again from a copy without its hooks, under
    the same name, so `superpowers:<skill>` still resolves. Claude Code applies only the last
    --settings, so in pair mode the file carries the pair hooks too.
    """
    folder = base / FRESH_DIR
    disabled, dirs = {}, []
    for plugin_id in AUTO_CONTEXT_PLUGINS:
        source = enabled_plugin_root(plugin_id)
        if not source:
            continue
        name = plugin_id.split("@")[0]
        copy = folder / "plugins" / name
        (copy / ".claude-plugin").mkdir(parents=True, exist_ok=True)
        (copy / ".claude-plugin" / "plugin.json").write_text(json.dumps(
            {"name": name, "description": f"the {name} skills without its hooks",
             "version": "0.0.0"}, indent=2) + "\n")
        for part in ("skills", "agents", "commands"):
            link = copy / part
            if link.is_symlink():
                link.unlink()
            if (source / part).is_dir():
                link.symlink_to(source / part)
        disabled[plugin_id] = False
        dirs.append(copy)
    if not disabled:
        return ""
    settings = claude_settings(base, role) if pair else {}
    settings["enabledPlugins"] = disabled
    path = folder / f"claude-{role}-settings.json"
    path.write_text(json.dumps(settings, indent=2) + "\n")
    exclude_from_git(base, f"/{FRESH_DIR}/")
    # double quotes: the launchers nest these flags in '...' on a shell line
    return " ".join([f"--settings \"{path}\"", *(f"--plugin-dir \"{d}\"" for d in dirs)])


OPENCODE_V2_ONLY = ("this repository needs OpenCode 2; the last OpenCode 1 state is the tag "
                    "opencode-v1")
OPENCODE_CLI_TIMEOUT = 30
# the location of a request: the folder whose config, agents and plugins it uses
LOCATION_HEADER = "x-opencode-directory"


def check_provider(provider: str) -> None:
    if provider not in PROVIDERS:
        raise PairError(f"unknown provider {provider}: use {' or '.join(PROVIDERS)}")


GOOGLE_RUNS_ON_AGY = ("the google provider runs on Antigravity (agy), not in OpenCode: {fix}, "
                      f"or pass --provider {GOOGLE_OPENCODE} for OpenCode on Google")


CLAUDE_RUNS_NO_OPENCODE = ("the claude provider makes the reviewer Claude Code and sets no "
                           "OpenCode provider: {fix}")


def cli_provider(value: str | None) -> tuple[str | None, str | None]:
    """A --provider value as (the OpenCode provider it sets, the reviewer kind it asks for).

    `google` runs the OpenCode role of the task on Antigravity instead, and `claude` makes
    the reviewer Claude Code; neither sets an OpenCode provider. `google-opencode` is the
    OpenCode google provider of the table."""
    if value is None:
        return None, None
    if value not in CLI_PROVIDERS:
        raise PairError(f"unknown provider {value}: use {', '.join(CLI_PROVIDERS[:-1])} or "
                        f"{CLI_PROVIDERS[-1]}")
    if value == GOOGLE_ON_AGY:
        return None, "antigravity"
    if value == CLAUDE_REVIEWER:
        return None, "claude"
    if value == GOOGLE_OPENCODE:
        return "google", None
    return value, None


def pair_reviewer(writer: str, reviewer: str | None, moved: str | None) -> str:
    """The reviewer kind of a new pair. Left out, it is the other of Claude Code and
    OpenCode, and Claude Code for an Antigravity writer. On agy (`--provider google`) the
    OpenCode role of the pair runs in agy instead; `--provider claude` makes the reviewer
    Claude Code. Only Claude Code may run twice: each role keeps its own settings and
    conversation."""
    chosen = reviewer or {"claude": "opencode", "opencode": "claude",
                          "antigravity": "claude"}[writer]
    if moved == "antigravity":
        if writer == "opencode":
            raise PairError(GOOGLE_RUNS_ON_AGY.format(
                fix="start the writer with agy (--writer antigravity)"))
        if chosen == "opencode":
            if reviewer:
                raise PairError(GOOGLE_RUNS_ON_AGY.format(fix="leave out --reviewer opencode"))
            chosen = "antigravity"
    elif moved == "claude":
        if reviewer and reviewer != "claude":
            raise PairError(CLAUDE_RUNS_NO_OPENCODE.format(fix=f"leave out --reviewer {reviewer}"))
        chosen = "claude"
    if chosen == writer and writer != "claude":
        raise PairError(f"the reviewer must be another agent kind than the {writer} writer")
    return chosen


def record_provider(rec: dict, wanted: str | None) -> str:
    """The OpenCode provider of a record: `wanted` sets it, else the stored one stays, else
    openai."""
    if wanted is not None:
        check_provider(wanted)
    provider = wanted or rec.get("opencode_provider") or DEFAULT_PROVIDER
    if wanted or "opencode_provider" in rec:
        rec["opencode_provider"] = provider
    return provider


def profile(stage: str, role: str, provider: str = DEFAULT_PROVIDER) -> dict:
    """What an OpenCode session of a task role starts on (references/stages.md, Stage models and harnesses).

    `{agent, model: {providerID, id, variant}, overlay}`: `model` is the body of
    `session.create` and `session.switchModel`; `overlay` is the config the role needs
    beside the user's own (None for the writer, whose agents are the user's), written to
    the task's `.opencode/opencode.json`. Every OpenCode launch takes this value; nothing
    else reads MODELS for OpenCode.
    """
    if role not in ROLES:
        raise PairError(f"unknown role {role}: use writer or reviewer")
    check_provider(provider)
    stage_models = MODELS[stage]
    wanted = opencode_model(provider, stage, role)
    provider_id, _, model_id = wanted["model"].partition("/")
    model = {"providerID": provider_id, "id": model_id,
             **({"variant": wanted["variant"]} if wanted.get("variant") else {})}
    if role == "writer":
        return {"agent": stage_models["writer_agent"], "model": model, "overlay": None}
    # the v2 key `agents` drops a separate "variant": it rides on the model as "#variant"
    agent = {"description": f"Read-only reviewer in task pair mode, {stage} stage",
             # "all": a thread's session runs it as a subagent too
             "mode": "all",
             "model": f"{provider_id}/{model_id}"
                      + (f"#{model['variant']}" if model.get("variant") else ""),
             # v2 `agents` take a rule list after the config's own rules, and the last
             # match wins; the old `permission` map is ignored. Nothing is allowed here:
             # the user's own rules stay in force.
             "permissions": [REVIEWER_EDIT_DENY]}
    # the pair pane plugin keeps each OpenCode pane of the pair on its pair session
    overlay = {"agents": {REVIEWER_AGENT: agent}, "plugins": [PAIR_PANE_PLUGIN.as_uri()]}
    small = small_model(provider)
    if small:
        # session titles: OpenCode cannot move them to another provider by a plugin
        overlay["small_model"] = small
    return {"agent": REVIEWER_AGENT, "model": model, "overlay": overlay}


@functools.cache
def provider_table(provider: str) -> dict:
    """The entry of a provider in the shared per-role model table."""
    path = Path(os.environ.get("PAIR_PROVIDER_MODELS")
                or PAIR_PY.parents[3] / PROVIDER_MODELS_FILE)
    try:
        table = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError) as exc:
        raise PairError(f"cannot read the OpenCode provider models {path}: {exc}") from exc
    entry = table.get(provider) if isinstance(table, dict) else None
    if not isinstance(entry, dict):
        raise PairError(f"{path} has no entry for the provider {provider}")
    return entry


def split_model(spec: str) -> dict:
    """`provider/model#variant` as the profile's {"model", "variant"}."""
    model, _, variant = spec.partition("#")
    return {"model": model, "variant": variant or None}


def small_model(provider: str) -> str | None:
    """The title model of a provider that does not inherit the user's config."""
    if provider == DEFAULT_PROVIDER:
        return None
    entry = provider_table(provider)
    small = entry.get("small_model")
    return None if entry.get("inherit") or not isinstance(small, str) else small


def opencode_model(provider: str, stage: str, role: str) -> dict:
    """The model of a role: the stage model of MODELS for an inheriting provider, else the
    table's model of the agent the role runs (the writer agent of the stage, or review)."""
    if provider == DEFAULT_PROVIDER:
        baseline = MODELS[stage]["opencode"]
        provider_id = OPENAI_PROVIDER_ID
    else:
        entry = provider_table(provider)
        if entry.get("inherit"):
            baseline = MODELS[stage]["opencode"]
            provider_id = str(entry.get("providerID") or OPENAI_PROVIDER_ID)
        else:
            agent = MODELS[stage]["writer_agent"] if role == "writer" else REVIEWER_AGENT
            spec = (entry.get("agents") or {}).get(agent)
            if not isinstance(spec, str):
                raise PairError(f"the {provider} provider models name no model for the {agent} agent")
            baseline = split_model(spec)
            provider_id = str(entry.get("providerID") or provider)
    eff = eval_stage_model("opencode", provider_id, stage, role, baseline)
    variant = eff.get("effort") if eff.get("model") != baseline.get("model") or baseline.get("variant") else baseline.get("variant")
    return {"model": eff["model"], "variant": variant}


def role_model(base: Path, role: str, harness: str) -> str:
    """The model id a task role runs now; `single` is the session of a task with no pair."""
    if harness not in KINDS:
        raise PairError(f"unknown harness {harness}: use {', '.join(KINDS)}")
    pair = role in ROLES and (pair_dir(base) / "config.json").is_file()
    rec = load_record(base, not pair)
    stage = record_stage(rec)
    if harness == "claude":
        return (CLAUDE_REVIEWER_MODEL if pair and role == "reviewer"
                else MODELS[stage]["claude"])["model"]
    if harness == "antigravity":
        return MODELS[stage]["antigravity"]["model"]
    provider = rec.get("opencode_provider") or DEFAULT_PROVIDER
    return opencode_model(provider, stage, "reviewer" if role == "reviewer" else "writer")["model"]


@functools.cache
def require_opencode_v2() -> None:
    """Refuse an OpenCode 1 binary with the one message that names the fix."""
    try:
        out = subprocess.run(["opencode", "--version"], capture_output=True, text=True,
                             timeout=OPENCODE_CLI_TIMEOUT, check=False).stdout
    except (OSError, subprocess.TimeoutExpired) as exc:
        raise PairError(f"opencode --version: {exc}") from exc
    match = re.search(r"(\d+)\.\d+", out)
    if not match:
        raise PairError(f"cannot read the OpenCode version from: {out.strip()}")
    if int(match.group(1)) < 2:
        raise PairError(OPENCODE_V2_ONLY)


class OpenCodeNotFound(PairError):
    """The server has no such session (HTTP 404)."""


class OpenCodeApi:
    """Requests to the OpenCode 2 server.

    By default through `opencode api`, which finds the shared background server and its
    password. With PAIR_OPENCODE_URL (tests, a server the user runs with --server) the
    requests go straight to that address. A reply is unwrapped from its `{"data": …}`.
    `directory` is the location of a request that is not about one session (the agents
    and the config of a folder); without it the server uses its own working directory.
    """

    def __init__(self, url: str | None = None) -> None:
        if url is None:
            url = os.environ.get("PAIR_OPENCODE_URL", "")
        self.url = url.rstrip("/")

    def require_v2(self) -> None:
        """The version guard of the CLI path; the direct address needs no binary."""
        if not self.url:
            require_opencode_v2()

    def request(self, method: str, path: str, body: dict | None = None,
                directory: Path | None = None) -> object:
        raw = (self._direct(method, path, body, directory) if self.url
               else self._cli(method, path, body, directory))
        reply = json.loads(raw) if raw.strip() else None
        if isinstance(reply, dict) and "data" in reply:
            return reply["data"]
        return reply

    def _cli(self, method: str, path: str, body: dict | None, directory: Path | None) -> str:
        self.require_v2()
        argv = ["opencode", "api", method, path]
        if directory is not None:
            argv += ["-H", f"{LOCATION_HEADER}:{directory}"]
        if body is not None:
            argv += ["-d", json.dumps(body)]
        try:
            result = subprocess.run(argv, capture_output=True, text=True,
                                    timeout=OPENCODE_CLI_TIMEOUT, check=False)
        except (OSError, subprocess.TimeoutExpired) as exc:
            raise PairError(f"opencode api {method} {path}: {exc}") from exc
        if result.returncode != 0:
            # the reply body goes to stdout, the status line to stderr
            detail = (result.stderr or result.stdout).strip()
            error = OpenCodeNotFound if "HTTP 404" in result.stderr else PairError
            raise error(f"opencode api {method} {path}: {detail}")
        return result.stdout

    def _direct(self, method: str, path: str, body: dict | None,
                directory: Path | None) -> str:
        data = None if body is None else json.dumps(body).encode("utf-8")
        headers = {"content-type": "application/json"}
        if directory is not None:
            headers[LOCATION_HEADER] = str(directory)
        request = urllib.request.Request(self.url + path, data=data, method=method,
                                         headers=headers)
        try:
            with urllib.request.urlopen(request, timeout=HTTP_TIMEOUT) as response:
                return response.read().decode("utf-8")
        except urllib.error.HTTPError as exc:
            error = OpenCodeNotFound if exc.code == 404 else PairError
            raise error(f"{method} {self.url}{path}: HTTP {exc.code} "
                        f"{exc.read().decode('utf-8', 'replace').strip()}") from exc
        except (urllib.error.URLError, OSError) as exc:
            raise PairError(f"{method} {self.url}{path}: {exc}") from exc


@functools.cache
def require_signed_in(provider_id: str) -> None:
    """Refuse a session on a provider that OpenCode has no sign-in for."""
    try:
        out = subprocess.run(["opencode", "auth", "list", "--format", "json"],
                             capture_output=True, text=True, timeout=OPENCODE_CLI_TIMEOUT,
                             check=False).stdout
        entries = json.loads(out or "[]")
    except (OSError, subprocess.TimeoutExpired, json.JSONDecodeError) as exc:
        raise PairError(f"opencode auth list: {exc}") from exc
    if not any(isinstance(e, dict) and e.get("id") == provider_id and e.get("connections")
               for e in (entries if isinstance(entries, list) else [])):
        raise PairError(f"OpenCode is not signed in to {provider_id}: run opencode auth "
                        f"login {provider_id}, then start the task again")


def follows_parent(provider_id: str) -> bool:
    """Whether sessions on this OpenCode provider id need their sign-in and the
    provider-follow plugin checked: every provider of the table that does not inherit the
    user's config. A session without its sign-in fails its first turn, after the pair has
    started."""
    if provider_id == OPENAI_PROVIDER_ID:
        return False
    return provider_id in own_model_provider_ids()


@functools.cache
def own_model_provider_ids() -> frozenset:
    """The provider ids of the table entries that run their own models (no "inherit")."""
    return frozenset(provider_table(key).get("providerID") for key in PROVIDERS
                     if key != DEFAULT_PROVIDER and not provider_table(key).get("inherit"))


def check_sign_in(wanted: dict) -> None:
    if follows_parent(wanted["model"]["providerID"]):
        require_signed_in(wanted["model"]["providerID"])


def require_provider_follow(api: "OpenCodeApi", base: Path, provider_id: str) -> None:
    """Refuse a session on a provider that runs its own models when the location of `base`
    has not loaded the provider-follow plugin: its subagents would run on another provider.

    A cold location lists no plugin at first and all of them a moment later, so an empty
    list waits for the load; a loaded list without the plugin gets a short settle time."""
    if not follows_parent(provider_id):
        return
    location = Path(os.path.realpath(base))
    if (location, provider_id) in FOLLOW_CHECKED:
        return

    def state():
        plugins = api.request("GET", "/api/plugin", directory=location) or []
        if not isinstance(plugins, list) or not plugins:
            return None
        return any(isinstance(p, dict) and p.get("id") == PROVIDER_FOLLOW_PLUGIN
                   and (p.get("state") or {}).get("status") == "active" for p in plugins)

    load_by = time.monotonic() + OPENCODE_LOAD_SECONDS
    settle_by = None
    while True:
        loaded = answered(state)
        if loaded:
            FOLLOW_CHECKED.add((location, provider_id))
            return
        now = time.monotonic()
        if loaded is False:
            settle_by = settle_by or now + PROVIDER_FOLLOW_SETTLE_SECONDS
        if (settle_by and now >= settle_by) or now >= load_by:
            raise PairError(
                f"the OpenCode plugin {PROVIDER_FOLLOW_PLUGIN} is not loaded at {location}, so the "
                f"subagents of a {provider_id} session would run on another provider: run "
                "harness/opencode/install.sh, then start the task again")
        time.sleep(0.25)


def check_provider_sign_in(provider: str) -> None:
    """Every sign-in the provider's profiles need, before a pair on it starts."""
    for stage in STAGES:
        for role in ROLES:
            check_sign_in(profile(stage, role, provider))


def create_opencode_session(api: OpenCodeApi, base: Path, wanted: dict,
                            extra: dict | None = None) -> str:
    """A new session on the profile, at the physical path of `base`; `extra` adds
    session.create fields (title, metadata, permissions).

    A symlinked path makes the terminal load a cold location, which falls back to an
    agent the user may have disabled.
    """
    check_sign_in(wanted)
    require_provider_follow(api, base, wanted["model"]["providerID"])
    created = api.request("POST", "/api/session", {
        "agent": wanted["agent"], "model": wanted["model"], **(extra or {}),
        "location": {"directory": os.path.realpath(base)}})
    if not isinstance(created, dict) or not created.get("id"):
        raise PairError(f"opencode session.create returned no session: {created!r}")
    return created["id"]


def switch_opencode_session(api: OpenCodeApi, session: str, applied: dict | None,
                            wanted: dict) -> None:
    """Put a recorded session on the profile; `applied` is what it was set to before
    (None when unknown: a session found by --resume, or bound by pair launch)."""
    new_agent = not applied or applied.get("agent") != wanted["agent"]
    new_model = not applied or applied.get("model") != wanted["model"]
    if new_model:
        check_sign_in(wanted)
    if (new_agent or new_model) and opencode_busy(session):
        # a running turn takes a switch at its next step: it stops first
        stop_opencode_turns([session])
    if new_agent:
        api.request("POST", f"/api/session/{session}/agent", {"agent": wanted["agent"]})
    if new_model:
        api.request("POST", f"/api/session/{session}/model", {"model": wanted["model"]})


def opencode_session_exists(api: OpenCodeApi, session: str) -> bool:
    try:
        api.request("GET", f"/api/session/{session}")
    except OpenCodeNotFound:
        return False
    return True


def stop_opencode_turns(sessions: Iterable[str]) -> None:
    """Interrupt the running turns of these sessions; a gone session is skipped.

    A session on the shared server keeps running when its pane closes, where an
    OpenCode 1 turn died with its pane's private server.
    """
    api = OpenCodeApi()
    for session in sessions:
        try:
            api.request("POST", f"/api/session/{session}/interrupt")
        except OpenCodeNotFound:
            pass
        except PairError as exc:
            # a server that does not answer runs no turn either
            print(f"pair.py: could not stop the turn of {session}: {exc}", file=sys.stderr)


def latest_opencode_session(base: Path) -> str | None:
    """The newest OpenCode session of this directory, for a writer that recorded none.

    Only a top-level session that is not archived and that pair mode did not create: the
    pair reviewer and the thread sessions live at the same directory.
    """
    query = urllib.parse.urlencode({"directory": os.path.realpath(base), "parentID": "null",
                                    "archived": "false", "order": "desc", "limit": "50"})
    try:
        sessions = OpenCodeApi().request("GET", f"/api/session?{query}") or []
    except PairError:
        return None
    pair_sessions = {meta.get("reviewer_session") for _path, meta in all_threads(base)}
    if (pair_dir(base) / "config.json").is_file():
        cfg = load_config(base)
        if cfg["roles"]["reviewer"]["kind"] == "opencode":
            pair_sessions.add(cfg["opencode"].get("session"))
    mine = [x for x in (sessions if isinstance(sessions, list) else [])
            if isinstance(x, dict) and x.get("id") and x["id"] not in pair_sessions
            and not x.get("parentID") and not (x.get("time") or {}).get("archived")
            and "pair" not in (x.get("metadata") or {}) and x.get("title") != REVIEWER_TITLE]
    return max(mine, key=lambda x: (x.get("time") or {}).get("updated", 0))["id"] if mine else None


def record_launcher(rec: dict, args: argparse.Namespace) -> None:
    if args.launcher:
        if not args.branch:
            raise PairError("--launcher needs --branch")
        rec["launcher"] = {"script": str(Path(args.launcher).resolve()), "branch": args.branch}


def cmd_claude_args(args: argparse.Namespace) -> int:
    """Print the claude flags of the task stage for a role, for a launcher."""
    base = Path(args.base).resolve()
    pair = is_pair(base, args.single)
    if args.role == "reviewer" and not pair:
        raise PairError("--role reviewer needs a pair (.pair/config.json)")
    rec = load_record(base, args.single)
    record_launcher(rec, args)
    if not pair:
        rec["harness"] = "claude"
    if args.resume_id:
        if not UUID_RE.fullmatch(args.resume_id):
            raise PairError(f"--resume-id {args.resume_id} is not a claude session id")
        if pair:
            rec.setdefault("claude_session", {})[args.role] = args.resume_id
        else:
            rec["claude_session"] = args.resume_id
    flags = stage_flags(base, rec, args.role, pair)
    save_record(base, args.single, rec)
    print(flags)
    return 0


def apply_writer_profile(api: OpenCodeApi, rec: dict, session: str, wanted: dict) -> None:
    """Switch the recorded OpenCode writer session to `wanted` and record it."""
    applied = rec.get("opencode_profile") or {}
    switch_opencode_session(api, session,
                            applied if applied.get("session") == session else None, wanted)
    rec["opencode_profile"] = {"session": session, "agent": wanted["agent"],
                               "model": wanted["model"]}


def cmd_opencode_args(args: argparse.Namespace) -> int:
    """Print the opencode writer flags of the task stage: `--session <id>`.

    OpenCode 2 has no start flag for the agent or the model, so the session carries them:
    a new one is created on the stage profile, and a recorded one that ran another profile
    is switched to it. `opencode_profile` records what the session was last set to.
    """
    base = Path(args.base).resolve()
    rec = load_record(base, args.single)
    record_launcher(rec, args)
    if not is_pair(base, args.single):
        rec["harness"] = "opencode"
    provider, moved = cli_provider(args.provider)
    if moved == "antigravity":
        raise PairError(GOOGLE_RUNS_ON_AGY.format(
            fix="start the session with agy (new-task.sh --harness antigravity)"))
    if moved == "claude":
        raise PairError(CLAUDE_RUNS_NO_OPENCODE.format(
            fix=f"pass --provider openai or {GOOGLE_OPENCODE} for the OpenCode writer"))
    if (args.single and not provider and not rec.get("opencode_provider")
            and (pair_dir(base) / "config.json").is_file()):
        # beside a pair, the single session of the same task follows its provider
        provider = load_config(base).get("opencode_provider")
    wanted = profile(record_stage(rec), "writer", record_provider(rec, provider))
    api = OpenCodeApi()
    api.require_v2()
    # a recorded session switched to the provider needs the plugin as a new one does
    require_provider_follow(api, base, wanted["model"]["providerID"])
    session = rec.get("opencode_session")
    if not session and args.resume and not rec.get("fresh"):
        session = latest_opencode_session(base)
    if session and not opencode_session_exists(api, session):
        # deleted by cleanup or by hand: `--session` would make the terminal create it
        # again on the default agent and model
        gone = session
        session = create_opencode_session(api, base, wanted)
        print(f"pair.py: OpenCode session {gone} no longer exists; started {session} on the "
              f"{record_stage(rec)} {wanted['agent']} profile", file=sys.stderr)
    elif session:
        apply_writer_profile(api, rec, session, wanted)
    else:
        session = create_opencode_session(api, base, wanted)
    rec["opencode_session"] = session
    rec["opencode_profile"] = {"session": session, "agent": wanted["agent"],
                               "model": wanted["model"]}
    save_record(base, args.single, rec)
    print(f"--session {session}")
    return 0


def env_seconds(name: str, default: float) -> float:
    """A wait from the environment; a value that is not a number keeps the default."""
    try:
        return float(os.environ.get(name, default))
    except ValueError:
        return default


# how long `opencode-run` waits for the server to load the session's agent and command
OPENCODE_LOAD_SECONDS = env_seconds("PAIR_OPENCODE_LOAD_SECONDS", 60)
# how long a loaded plugin list may still lack provider-follow before a session is refused
PROVIDER_FOLLOW_SETTLE_SECONDS = env_seconds("PAIR_PROVIDER_FOLLOW_SETTLE_SECONDS", 2)


def split_command(prompt: str) -> tuple[str, str]:
    """`/name arguments` as the OpenCode terminal reads it: (name, arguments); plain text
    gives ("", text). Only the command route runs a command's template. A name with a `/`
    or a `.` is a path, which the terminal sends as text."""
    if not prompt.startswith("/"):
        return "", prompt
    name, _, rest = prompt[1:].partition(" ")
    name = name.strip()
    if not name or "/" in name or "." in name:
        return "", prompt
    return name, rest.strip()


def location_commands(api: OpenCodeApi, location: Path) -> set[str]:
    commands = api.request("GET", "/api/command", directory=location) or []
    return {c.get("name") for c in commands if isinstance(c, dict)}


def answered(read):
    """`read()`, or None while the server does not answer yet (a 5xx while it warms up, a
    CLI timeout); a session that does not exist still fails at once."""
    try:
        return read()
    except OpenCodeNotFound:
        raise
    except PairError:
        return None


def wait_for(read, what: str):
    """Poll `read` until it gives a value, with one progress line when it has to wait."""
    value = answered(read)
    if value:
        return value
    print(f"pair.py: waiting for {what}...", file=sys.stderr, flush=True)
    return wait_until(lambda: answered(read), what, OPENCODE_LOAD_SECONDS)


def prepare_opencode_run(args: argparse.Namespace) -> list[str]:
    """Everything before the terminal starts: the folder, the agent, the first prompt."""
    api = OpenCodeApi()
    api.require_v2()
    info = wait_for(lambda: api.request("GET", f"/api/session/{args.session}"),
                    f"OpenCode to answer for the session {args.session}")
    if not isinstance(info, dict) or info.get("id") != args.session:
        raise PairError(f"OpenCode has no session {args.session}")
    agent = info.get("agent")
    directory = (info.get("location") or {}).get("directory")
    location = Path(directory) if directory else Path(os.path.realpath("."))
    if agent:
        def listed():
            agents = api.request("GET", "/api/agent", directory=location) or []
            return next((a for a in agents if isinstance(a, dict) and a.get("id") == agent),
                        None)
        found = wait_for(listed, f"OpenCode to load the {agent} agent of {location}")
        if found.get("mode") == "subagent" or found.get("hidden"):
            # the terminal lists only visible primary agents: it would pick another one
            raise PairError(f"the {agent} agent is not a visible primary agent at {location}: "
                            "the OpenCode terminal would switch the session to another")
    # checked before any prompt: a turn must never start without its terminal
    if not shutil.which("opencode"):
        raise PairError("opencode is not on PATH")
    os.chdir(location)
    if args.prompt:
        name, text = split_command(args.prompt)
        if name:
            wait_for(lambda: name in location_commands(api, location),
                     f"OpenCode to load the /{name} command of {location}")
            run_command(api, args.session, name, text)
        else:
            prompt_session(args.session, args.prompt)
    return ["opencode", "--auto", "--session", args.session]


def latest_user_input(api: OpenCodeApi, session: str) -> tuple:
    """The newest user message and the inbox items of a session: a command the server took
    adds one of them."""
    messages = api.request("GET", f"/api/session/{session}/message?limit=1&type=user") or []
    inbox = api.request("GET", f"/api/session/{session}/inbox") or []
    newest = next((m.get("id") for m in messages if isinstance(m, dict)), None)
    return newest, tuple(sorted(str(i.get("id")) for i in inbox if isinstance(i, dict)))


def run_command(api: OpenCodeApi, session: str, name: str, text: str) -> None:
    """The command route answers 204 with no message; a reply lost after the server took
    the command counts once the session stores a new user message or inbox item (a turn
    that already runs proves nothing)."""
    before = latest_user_input(api, session)
    try:
        api.request("POST", f"/api/session/{session}/command", {"name": name, "text": text})
    except OpenCodeNotFound:
        raise
    except PairError as exc:
        try:
            wait_until(lambda: answered(lambda: latest_user_input(api, session) != before),
                       f"session {session} to take /{name}", CONFIRM_SECONDS)
        except PairError:
            raise PairError(f"OpenCode did not run /{name} in session {session}: {exc}") from None


def pane_failure(error: BaseException) -> int:
    """The pane's command failed before the terminal started: agterm closes a session whose
    command exits, so the error stays on screen until the user presses Enter."""
    print(f"pair.py: {error}", file=sys.stderr)
    print("pair.py: the OpenCode terminal did not start. Press Enter to close this pane.",
          file=sys.stderr, flush=True)
    with contextlib.suppress(OSError, ValueError):
        sys.stdin.readline()
    return 1


def cmd_opencode_run(args: argparse.Namespace) -> int:
    """Open the OpenCode terminal on a session that keeps its agent and model.

    The 2.5.1 terminal sends its `--prompt` with the agent it picks itself: the first one of
    its list while the location still loads (`build`, which the user may disable), and it
    switches the session to it. So the first prompt goes through the server instead, once
    the location lists the session's agent (and the command of a `/name` prompt), and the
    terminal then opens with `--session` alone, in the session's physical folder. A failure
    before that stays on the pane until the user presses Enter.
    """
    try:
        argv = prepare_opencode_run(args)
        sys.stdout.flush()
        sys.stderr.flush()
        os.execvp(argv[0], argv)
    except (PairError, OSError, ValueError) as exc:
        # ValueError: a reply that is not JSON
        return pane_failure(exc)
    return 1  # not reached


SESSION_ID_RE = re.compile(r"[A-Za-z0-9_-]+")


def restart_record(args: argparse.Namespace) -> dict:
    """The record of a restart; refused with exit 5 while a pair thread is open."""
    base = Path(args.base).resolve()
    if is_pair(base, args.single):
        busy = [meta["id"] for _path, meta in all_threads(base) if meta["status"] == "open"]
        if busy:
            raise PairError(f"thread {', '.join(busy)} is open: settle and close it before the "
                            "sessions restart (its liaison and reviewer subagent die with the "
                            "restart)", code=5)
    rec = load_record(base, args.single)
    record_launcher(rec, args)
    return rec


def refuse_live_companions(old: str) -> None:
    """Exit 5 while `old` has companions: closing a parent closes them too."""
    tree = json.loads(ctl("tree", "--json"))
    names = [node.get("name") or node["id"]
             for workspace in tree["result"]["tree"]["workspaces"]
             for node in workspace.get("sessions", [])
             if str(node.get("parent", "")).lower() == old.lower()]
    if names:
        raise PairError(f"companion session {', '.join(names)} is open: wait for it or close "
                        "it, then run this again (closing the task session closes its "
                        "companions)", code=5)


def restart(args: argparse.Namespace, rec: dict, stage: str, purpose: str | None) -> int:
    """Restart the sessions of the task on the models of `stage` (SKILL.md, Stages).

    A running session cannot switch its model or clear its context, so the writer terminal
    is respawned with the command the workspace launcher prints, and in pair mode `launch
    --reopen` starts the reviewer in the new split. The old terminal closes with both
    panes, so the reviewer is never restarted on its own first. The restart runs detached:
    this command usually runs inside the session it replaces.

    Without `purpose` every agent resumes its recorded conversation. With one (`fresh`)
    every agent starts a new conversation, and the writer gets the first prompt of that
    purpose (FRESH_PROMPTS).
    """
    base = Path(args.base).resolve()
    pair = is_pair(base, args.single)
    old = rec.get("agterm_session") if pair else os.environ.get("AGTERM_SESSION_ID")
    if not old:
        raise PairError("no agterm session to restart: " + (
            "pair.py launch records it" if pair else "run it inside the task session"))
    if not rec.get("launcher"):
        raise PairError("no launcher recorded for this task (it was opened before stages): "
                        "pass --launcher <the workspace new-task.sh> --branch <branch>")
    refuse_live_companions(old)
    if purpose == "reviews":
        # the one way back from IMPL: the record of the other mode must not keep impl
        reopen_plan(base)
    if purpose:
        # no conversation to resume: never an old id, never the newest OpenCode session
        if pair and purpose in WRITER_ONLY_FRESH:
            # the reviewer keeps its conversation: only the writer's is dropped
            rec.get("claude_session", {}).pop("writer", None)
            if rec["roles"]["reviewer"]["kind"] == "opencode" and rec["opencode"].get("session"):
                # init_pair clears the OpenCode session: the reviewer start line reads this
                rec["reviewer_resume"] = rec["opencode"]["session"]
        else:
            rec.pop("claude_session", None)
        dropped = rec.pop("opencode_session", None)
        if dropped:
            # its turn runs on the shared server until stage-handoff stops it
            rec["fresh_from"] = dropped
        rec["fresh"] = purpose
    elif (pair and rec["roles"]["writer"]["kind"] == "claude"
            and not rec.get("claude_session", {}).get("writer")):
        raise PairError("the conversation of the Claude writer is not recorded: run stage "
                        "from the writer, or pass --session-id writer=<id>")
    rec["stage"] = stage
    if stage == "impl":
        release_plan_log(base)
    if pair:
        if rec["roles"]["reviewer"]["kind"] == "opencode":
            # the agent of the reviewer session that launch creates
            rec["roles"]["reviewer"]["agent"] = REVIEWER_AGENT
        elif rec["opencode"].get("session") and not purpose:
            # the OpenCode writer resumes the session that launch bound
            rec["opencode_session"] = rec["opencode"]["session"]
    save_record(base, args.single, rec)
    handoff = [sys.executable, str(PAIR_PY), "stage-handoff", "--base", str(base),
               "--old", old, "--wait-seconds", str(args.wait_seconds)]
    if args.single:
        handoff.append("--single")
    if args.foreground:
        return main(handoff[2:])
    log = (pair_dir(base) / "stage.log") if pair else base / f"{STAGE_FILE}.log"
    env = dict(os.environ)
    # detached from the old session: respawn closes it at once, not after we return
    env.pop("AGTERM_SESSION_ID", None)
    with open(log, "w") as out:
        subprocess.Popen(handoff, stdin=subprocess.DEVNULL, stdout=out,
                         stderr=subprocess.STDOUT, env=env, start_new_session=True)
    print(json.dumps({"stage": stage, "changed": True, "restart": "started",
                      "log": str(log)}))
    return 0


def cmd_stage(args: argparse.Namespace) -> int:
    """Switch the task stage and restart the sessions on its models, each agent in its
    recorded conversation (SKILL.md, Stages)."""
    base = Path(args.base).resolve()
    if args.stage == "plan":
        refuse_plan_reopen(base)
    rec = restart_record(args)
    pair = is_pair(base, args.single)
    # the writer runs this command: its own conversation is the one to resume. An agy
    # started from a Claude Code shell inherits CLAUDE_CODE_SESSION_ID, so agy comes first.
    own_agy = os.environ.get("ANTIGRAVITY_CONVERSATION_ID", "")
    own = "" if own_agy else os.environ.get("CLAUDE_CODE_SESSION_ID", "")
    if own_agy and (not pair or rec["roles"]["writer"]["kind"] == "antigravity"):
        write_agy_session(agy_session_file(base, "writer", pair), own_agy)
    if UUID_RE.fullmatch(own):
        if not pair:
            rec["claude_session"] = own
        elif rec["roles"]["writer"]["kind"] == "claude":
            rec.setdefault("claude_session", {})["writer"] = own
    for item in args.session_id or []:
        role, _, sid = item.partition("=")
        if role not in ROLES or not SESSION_ID_RE.fullmatch(sid):
            raise PairError(f"--session-id {item}: use ROLE=ID, ROLE writer or reviewer")
        if sid.startswith("ses_"):
            if role != "writer":
                raise PairError("only the OpenCode writer resumes a recorded session")
            rec["opencode_session"] = sid
        elif pair and rec["roles"][role]["kind"] == "antigravity":
            write_agy_session(agy_session_file(base, role, pair), sid)
        elif pair:
            rec.setdefault("claude_session", {})[role] = sid
        else:
            rec["claude_session"] = sid
    if rec.get("stage") == args.stage:
        save_record(base, args.single, rec)
        print(json.dumps({"stage": args.stage, "changed": False}))
        return 0
    return restart(args, rec, args.stage, None)


def cmd_fresh(args: argparse.Namespace) -> int:
    """Restart the writer and the reviewer in new conversations on the same task, worktree
    and agterm session (references/fresh.md), even on the same stage.

    --then picks the stage and the first prompt: reviews (PLAN), impl or finish (IMPL).
    reviews is the only one that reopens the plan on IMPL (sadensmol-review references/plan-steps.md).
    Without it the recorded stage stays and the writer reports where the task stands.
    """
    rec = restart_record(args)
    stage = FRESH_STAGES[args.then] if args.then else record_stage(rec)
    return restart(args, rec, stage, args.then or "continue")


def cmd_plan_open(args: argparse.Namespace) -> int:
    """Exit 1 on IMPL: the plan gate scripts run this before they open PLAN.md."""
    refuse_plan_reopen(Path(args.base).resolve())
    return 0


def launcher_command(rec: dict, single: bool, kind: str, pair: bool) -> str:
    """The writer start command the workspace launcher prints for the recorded stage."""
    launcher = rec["launcher"]
    argv = [launcher["script"], launcher["branch"], "--print-command"]
    if single:
        argv.append("--single")
    env = dict(os.environ)
    for name in ("OPENCODE", "TASK_CONTINUE", "TASK_HARNESS", "ANTIGRAVITY_AGENT",
                 "ANTIGRAVITY_CONVERSATION_ID", "AGY_SESSION_FILE"):
        # the process that runs the restart is no proof of the writer's harness
        env.pop(name, None)
    env["TASK_HARNESS"] = kind
    if kind == "opencode":
        env["OPENCODE"] = "1"
    if rec.get("fresh"):
        # the first prompt of the new conversation, instead of the stage-change one
        decisions = ".pair/decisions.md" if pair else SINGLE_DECISIONS_FILE
        env["TASK_CONTINUE"] = FRESH_PROMPTS[rec["fresh"]].format(
            decisions=decisions, stage=record_stage(rec).upper())
    result = subprocess.run(argv, capture_output=True, text=True, env=env, timeout=120,
                            check=False)
    command = result.stdout.strip()
    if result.returncode != 0 or not command:
        raise PairError(f"{' '.join(argv)} failed: {(result.stderr or result.stdout).strip()}")
    return command.splitlines()[-1]


def cmd_stage_handoff(args: argparse.Namespace) -> int:
    """The detached half of `stage` and `fresh`: respawn the writer, then start the reviewer."""
    base = Path(args.base).resolve()
    time.sleep(STAGE_SETTLE_SECONDS)  # let the agent that ran the restart take its result
    pair = is_pair(base, args.single)
    rec = load_record(base, args.single)
    node = find_session(args.old)
    kind = rec["roles"]["writer"]["kind"] if pair else agent_kind(node.get("foreground"))
    if kind == "none":
        raise PairError(f"no agent runs in agterm session {args.old}")
    # a switch of agent or model reaches a running turn at its next step: the old turns
    # stop before the launcher puts the recorded session on the new stage, as closing the
    # pane stopped them with OpenCode 1
    running = {rec.get("opencode_session") if kind == "opencode" else None,
               rec.get("fresh_from"),
               rec.get("opencode", {}).get("session") if pair else None} - {None}
    if running:
        stop_opencode_turns(sorted(running))
    if pair:
        # the stage overlay, and no reviewer session until launch binds one
        init_pair(base, kind)
        if rec.get("fresh"):
            # the new conversations never get the old backlog: held FYIs and unread
            # messages are dropped before any agent starts
            bus_skip_all(base)
    command = launcher_command(rec, args.single, kind, pair)
    sid = respawn(args.old, node.get("name") or base.name, str(base), command)
    if pair:
        launch(base, sid, True, args.wait_seconds)
    rec = load_record(base, args.single)
    if rec.pop("fresh", None):
        # the new conversations are recorded: later restarts resume them again
        rec.pop("reviewer_resume", None)
        rec.pop("fresh_from", None)
        save_record(base, args.single, rec)
    print(json.dumps({"stage": rec["stage"], "session": sid}))
    return 0


def overlay_target(base: Path) -> Path:
    """The overlay path, checked: no symbolic link on the way, and inside the base.

    A link would make pair mode write or delete a file elsewhere, with the user's rights.
    """
    root = Path(os.path.realpath(base))
    target = root / OVERLAY_FILE
    for path in (target.parent, target):
        if path.is_symlink():
            raise PairError(f"{path} is a symbolic link: pair mode writes its OpenCode config "
                            "only to a plain file in the worktree base")
    if target.parent.exists() and not target.parent.is_dir():
        raise PairError(f"{target.parent} is not a folder: pair mode cannot write its "
                        "OpenCode config there")
    if Path(os.path.realpath(target)).parent != target.parent:
        raise PairError(f"{target} resolves outside {root}")
    return target


def pair_overlay(path: Path) -> bool:
    """The file at `path` is an overlay that pair mode wrote: only the pair agents and the
    pair plugin."""
    try:
        config = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return False
    return (isinstance(config, dict) and set(config) <= {"agents", "plugins", "small_model"}
            and PAIR_PANE_PLUGIN.as_uri() in (config.get("plugins") or []))


def write_overlay(base: Path, stage: str, provider: str) -> None:
    """Write the task's OpenCode config: the reviewer agent of the stage and the pair pane
    plugin. OpenCode reads it for every session at the base; `pair.py end` removes it."""
    tracked = subprocess.run(["git", "-C", str(base), "ls-files", "--error-unmatch",
                              OVERLAY_FILE], capture_output=True, check=False).returncode == 0
    if tracked:
        raise PairError(f"{base / OVERLAY_FILE} is a file of the repository, and pair mode "
                        "writes its own OpenCode config there: move that config out of the "
                        "worktree base")
    target = overlay_target(base)
    if target.exists() and not pair_overlay(target):
        raise PairError(f"{target} is an OpenCode config that pair mode did not write: move "
                        "it out of the worktree base, then start the pair again")
    target.parent.mkdir(exist_ok=True)
    target = overlay_target(base)  # the folder may have been swapped for a link meanwhile
    text = json.dumps(profile(stage, "reviewer", provider)["overlay"], indent=2) + "\n"
    fd, tmp = tempfile.mkstemp(dir=target.parent, prefix=".opencode.json.")
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as out:
            out.write(text)
        # a rename replaces a link at the target itself and never follows it
        os.replace(tmp, target)
    except OSError:
        Path(tmp).unlink(missing_ok=True)
        raise
    exclude_from_git(base, f"/{OVERLAY_FILE}")


def remove_overlay(base: Path) -> bool:
    """Remove the overlay pair mode wrote, and its folder when nothing else is in it."""
    target = overlay_target(base)
    if not target.is_file() or not pair_overlay(target):
        return False
    target.unlink()
    with contextlib.suppress(OSError):
        target.parent.rmdir()  # only when empty
    return True


def cmd_end(args: argparse.Namespace) -> int:
    """The end of a pair: its OpenCode config goes, so a later session at the base is a
    plain one."""
    base = Path(args.base).resolve()
    try:
        archived = archive_scorecard(base)
    except (OSError, KeyError, ValueError) as exc:
        archived = None
        print(f"pair.py: the scorecard was not archived: {exc}", file=sys.stderr)
    print(json.dumps({"scorecard_archived": archived, "overlay_removed": remove_overlay(base)}))
    return 0


def init_pair(base: Path, writer: str, provider: str | None = None,
              reviewer: str | None = None) -> None:
    """Create or refresh .pair/ and the OpenCode overlay of a task.

    The provider and the roles are checked, and signed in, before anything is written: the
    launcher opens the writer only after init succeeds. A pair without an OpenCode role
    (Claude Code with Antigravity) needs no OpenCode sign-in, plugin or overlay.
    """
    wanted, moved = cli_provider(provider)
    root = pair_dir(base)
    known = load_config(base) if (root / "config.json").is_file() else {}
    if known:
        started = known["roles"]["writer"]["kind"]
        if started != writer:
            raise PairError(f"this task was started with a {started} writer; "
                            "re-open it with the same agent")
        reviewer_kind = known["roles"]["reviewer"]["kind"]
        if (reviewer or moved) and pair_reviewer(writer, reviewer, moved) != reviewer_kind:
            raise PairError(f"this task was started with the {reviewer_kind} reviewer; "
                            "re-open it with the same agents")
    else:
        reviewer_kind = pair_reviewer(writer, reviewer, moved)
    has_opencode = "opencode" in (writer, reviewer_kind)
    # a single session turned into a pair keeps its provider too
    provider = (wanted or known.get("opencode_provider")
                or single_record(base).get("opencode_provider") or DEFAULT_PROVIDER)
    if has_opencode:
        check_provider_sign_in(provider)
        require_provider_follow(OpenCodeApi(), base,
                                profile(STAGES[0], "writer", provider)["model"]["providerID"])
    (root / "files").mkdir(parents=True, exist_ok=True)
    bus_file(base).touch(exist_ok=True)
    with bus_lock(base):
        pass  # creates the bus state, and moves an old task's inbox files into the journal
    if known:
        # an existing config keeps its stage and session ids: a re-open reads them
        cfg = load_config(base)
        if impl_reached(base):
            cfg["stage"] = "impl"
    else:
        # a single session turned into a pair keeps its stage
        stage = single_record(base).get("stage")
        stage = stage if stage in STAGES else "plan"
        cfg = {"version": 1, "stage": stage,
               "roles": {"writer": {"kind": writer}, "reviewer": {"kind": reviewer_kind}}}
        if reviewer_kind == "opencode":
            cfg["roles"]["reviewer"]["agent"] = REVIEWER_AGENT
    cfg["pair_py"] = str(PAIR_PY)
    cfg.pop("started_ms", None)
    # no session until launch binds one: a new reviewer session, or the writer's
    cfg["opencode"] = {"session": None}
    if has_opencode:
        record_provider(cfg, provider)
        write_overlay(base, record_stage(cfg), cfg["opencode_provider"])
    for role in ROLES:
        if cfg["roles"][role]["kind"] == "claude":
            # the agent starts with --settings <this file>: its hook forwards user messages
            claude_settings_file(base, role).write_text(
                json.dumps(claude_settings(base, role), indent=2) + "\n")
    save_config(base, cfg)
    for role in ROLES:
        waiter_pid_file(base, role).unlink(missing_ok=True)
    exclude_from_git(base)


def cmd_init(args: argparse.Namespace) -> int:
    init_pair(Path(args.base).resolve(), args.writer, args.provider, args.reviewer)
    return 0


SHELL_SPECIAL = set("'\"$`\\")
CATCH_UP = ("This task was re-opened: read PLAN.md, .pair/decisions.md (every pair "
            f"decision so far) and {USER_DECISIONS_READ} to catch up first; read "
            ".pair/bus.jsonl only for a topic they do not cover.")
# a reviewer restarted by `fresh`, per purpose: never the old messages
FRESH_ONLY_NEEDED = "Load any skill only when a step of your work needs it."
# a review is a step that needs the code skills: the reviewer loads them before it reviews
REVIEWER_SKILLS = ("Load the review skills that pair-reviewer.md names before your first "
                   "review, and any other skill only when a step of your work needs it.")
FRESH_CATCH_UPS = {
    "impl": ("The context of both agents was cleared on purpose after the user approved "
             "PLAN.md, and the writer implements it now: read PLAN.md, .pair/decisions.md, "
             f"{USER_DECISIONS_READ} and the git diff, and never the old messages in "
             f".pair/bus.jsonl. {FRESH_ONLY_NEEDED}"),
    "finish": ("The context of the writer was cleared on purpose for task finish, and the "
               "writer runs it now. You keep your conversation and stay the reviewer: read "
               f"{USER_DECISIONS_READ} and the git diff for what changed since your last "
               f"check, and never the old messages in .pair/bus.jsonl. {FRESH_ONLY_NEEDED}"),
    "reviews": ("The context of both agents was cleared on purpose for task reviews, and the "
                "task is on PLAN again: the writer walks the plan steps with the user. Read "
                f"PLAN.md, .pair/decisions.md, {USER_DECISIONS_READ} and the git diff, and "
                f"never the old messages in .pair/bus.jsonl. {FRESH_ONLY_NEEDED}"),
    "continue": ("The context of both agents was cleared on purpose by task fresh: load no "
                 "skill and read nothing about the task now, never the old messages in "
                 ".pair/bus.jsonl, and wait for the messages of the writer."),
}


def brief(base: Path, cfg: dict, role: str, then: str | None = None,
          reopen: bool = False) -> str:
    kind = cfg["roles"][role]["kind"]
    peer = other(role)
    py = cfg["pair_py"]
    parts = [
        f"PAIR MODE is on: you are the {role.upper()} of a writer and reviewer pair. "
        f"The {peer} runs in the {PANES[peer]} split pane of this agterm session.",
        f"Read {SKILL_DIR / 'pair.md'} now and follow it for the whole task.",
        f"Send every message to the {peer} with: python3 {py} send --base {base} "
        f"--to {peer} --stdin",
    ]
    if kind in WAITER_KINDS:
        parts.append(f"Receive messages now: start python3 {py} wait --base {base} "
                     f"--role {role} {BACKGROUND_HOW[kind]}. It has no "
                     "timeout and exits when a batch of messages arrives, so each batch "
                     "comes as one completion notice. Start it again before you handle "
                     "each batch.")
    else:
        parts.append(f"Messages from the {peer} arrive by themselves as prompts, one line "
                     "per message, each headed [pair#<id> <sender>]. Peer messages are for "
                     "agents only: write yours terse, with facts and file:line.")
    parts.append("This is pair programming with a fast default: the writer decides a "
                 "clear case alone (simple, settled by the plan, a skill or a convention, "
                 "or done before, and 100% sure). A hard case (not clear what or how, or "
                 "not 100% sure) is decided by both agents BEFORE the code is typed: each "
                 "agent forms its own view before it sees the view of the other, then the "
                 "two views are merged. When in doubt, it is hard. The reviewer is ALWAYS "
                 "in code review: every landed change, the final check and every "
                 "code-review run. A user message that only runs a command, subcommand or "
                 "skill, such as task finish, task plan or run the tests, is not a "
                 "decision: run it at once and send the peer FYI: running the command. "
                 "See Decision weight in pair.md.")
    if uses_threads(cfg, role):
        parts.append("A clear user question or request: answer or do it at once, alone. "
                     "A hard opinion question gets your own answer at once, labelled "
                     "reviewer check pending, and is then checked by both agents; afterwards "
                     "tell the user only Reviewer agreed. or Changed after review: the new "
                     "answer. You are the DRIVER: for each hard decision and each hard user "
                     "question or request, write your own view to a file, then run a "
                     "background liaison subagent that settles it with the reviewer in a "
                     "pair thread (see Liaison in pair.md). Edit or answer it only with the "
                     "result it returns.")
    else:
        parts.append(f"A clear user question or request: answer or do it at once, alone. "
                     f"A hard opinion question gets your own answer at once, labelled "
                     f"{peer} check pending: send the {peer} DECISION: user asked: the "
                     f"question (the {peer} answers VIEW: user asked: with its own answer), "
                     "and give the user your answer right away. After the merge, "
                     f"tell the user only The {peer} agreed. or Changed after review: the "
                     "new answer; give both answers when you still disagree. A user "
                     f"message forwarded from the {peer} is context only: no VIEW, no ack.")
    if role == "writer":
        if not uses_threads(cfg, role):
            parts.append("You are the DRIVER: decide each clear case alone and type it. "
                         "For each hard decision, write your own view to a file, send the "
                         "reviewer a DECISION with the problem only, never your view, and "
                         "wait for its VIEW. Then send your VIEW and a MERGE that takes the "
                         "best of both, and edit only after the reviewer agrees.")
    else:
        parts.append(f"You are the NAVIGATOR and the CRITIC, and you are READ-ONLY: never "
                     "edit, create or delete files in the worktree. Read "
                     f"{SKILL_DIR / 'pair-reviewer.md'} now: it is how you review (the skills "
                     "to load first, the rubric, the evidence, the severity gate, the ledger "
                     "and the pre-mortem). You review every change as it lands (git diff), "
                     "send STOP: only for a P0 or P1 finding or for a hard decision taken "
                     "alone, and log every review batch with python3 "
                     f"{py} reviewed --base {base} --stdin, a clean one too; a P2 finding "
                     "goes only to that ledger. You co-own every hard decision: "
                     "answer each DECISION first with your own VIEW, formed from the code "
                     "and the project conventions before you read the view of the writer. "
                     "Answer a MERGE with AGREE only after you name the strongest objection "
                     "you checked in the code and why it does not hold, or with COUNTER. "
                     "Start reading the ticket and the code now.")
        if kind == "opencode":
            parts.append("Threads in .pair/threads/ belong to their own reviewer subagents: "
                         "never read their files and never run thread send.")
    if reopen:
        catch_up = FRESH_CATCH_UPS[cfg["fresh"]] if cfg.get("fresh") else CATCH_UP
        if role == "reviewer":
            catch_up = catch_up.replace(FRESH_ONLY_NEEDED, REVIEWER_SKILLS)
        parts.append(catch_up)
    if then:
        parts.append(f"Then do this: {then}")
    text = " ".join(parts)
    # the launchers nest the brief in "..." inside '...' on a shell line
    bad = sorted(SHELL_SPECIAL.intersection(text))
    if bad:
        raise PairError(f"the brief contains shell-special characters {bad} (from a path "
                        "or --then); the launcher cannot quote them")
    return text


def cmd_brief(args: argparse.Namespace) -> int:
    base = resolve_base(args.base)
    print(brief(base, load_config(base), args.role, then=args.then, reopen=args.reopen))
    return 0


def find_session(sid: str) -> dict:
    tree = json.loads(ctl("tree", "--json"))
    for workspace in tree["result"]["tree"]["workspaces"]:
        for node in workspace.get("sessions", []):
            if node["id"].lower() == sid.lower():
                return node
    raise PairError(f"agterm session {sid} not found")


def wait_until(check, what: str, seconds: float):
    deadline = time.monotonic() + seconds
    while True:
        value = check()
        if value:
            return value
        if time.monotonic() >= deadline:
            raise PairError(f"timed out waiting for {what}")
        time.sleep(0.5)


def runs(argv: list | None, kind: str) -> bool:
    name = PROCESS_NAMES.get(kind, kind)
    return any(name in Path(str(arg)).name for arg in (argv or []))


def reviewer_command(base: Path, cfg: dict, reopen: bool) -> str:
    """Write the reviewer start script and return the short line typed to run it.

    The flags live in the script, never in the typed line: a keystroke lost while the
    split shell starts must break the line, not silently start the reviewer on another
    session or without its brief. An OpenCode reviewer gets its brief from start_reviewer.
    """
    root = pair_dir(base)
    brief_file = root / "reviewer-brief.txt"
    brief_file.write_text(brief(base, cfg, "reviewer", reopen=reopen), encoding="utf-8")
    brief_arg = f"\"$(cat {shlex.quote(str(brief_file))})\""
    kind = cfg["roles"]["reviewer"]["kind"]
    # after `fresh` the first prompt carries FRESH_MARK, so the router hooks skip it too
    fresh_start = reopen and cfg.get("fresh") and cfg["fresh"] not in WRITER_ONLY_FRESH
    where = "below" if kind == "antigravity" else "in your system prompt"
    first = (f"Pair mode start: {FRESH_MARK}. Follow the pair brief {where} now."
             if fresh_start else f"Pair mode start: follow the pair brief {where} now.")
    if kind == "claude":
        settings = shlex.quote(str(claude_settings_file(base, "reviewer")))
        # the stage model, and --resume of the recorded conversation after a restart
        flags = stage_flags(base, cfg, "reviewer", pair=True)
        save_config(base, cfg)
        start = ("exec claude --dangerously-skip-permissions --disallowedTools Edit Write "
                 f"NotebookEdit --settings {settings} {flags} --append-system-prompt {brief_arg} "
                 f"\"{first}\"")
    elif kind == "antigravity":
        # agy has no flag that takes the edit tools away, and --mode plan turns every
        # request into a plan that waits for approval (agy 1.5.32), so the reviewer could
        # not run pair.py send or git diff either: the brief alone keeps it read-only.
        # The brief is its first prompt (-i), after the start line; --log-file puts a path
        # on its command line that only this reviewer has (reviewer_pids).
        text = f"{first} {AGY_BRIEF_SEP} $(cat {shlex.quote(str(brief_file))})"
        start = agy_start_line(base, cfg, "reviewer", True, text,
                               log_file=agy_reviewer_log(base), exec_=True)
    else:
        # the session exists before the pane starts, on the agent and model of the stage
        start = f"exec opencode --auto --session {shlex.quote(cfg['opencode']['session'])}"
    script = root / "reviewer-start.sh"
    script.write_text(f"#!/bin/sh\n{start}\n", encoding="utf-8")
    return f"sh {shlex.quote(str(script))}"


def location_agents(api: OpenCodeApi, location: Path) -> set[str]:
    """The agent ids of a folder; a folder the server has not loaded yet has none."""
    agents = api.request("GET", "/api/agent", directory=location) or []
    return {a.get("id") for a in agents if isinstance(a, dict)}


def bind_reviewer_session(base: Path, cfg: dict, reopen: bool, wait_seconds: float) -> None:
    """Bind the OpenCode reviewer session before its pane starts.

    The overlay holds the reviewer agent of the stage. A re-open after `fresh --then
    finish` keeps the recorded session; every other start creates one on the profile.
    """
    api = OpenCodeApi()
    location = Path(os.path.realpath(base))
    stage = record_stage(cfg)
    provider = record_provider(cfg, None)
    write_overlay(base, stage, provider)
    # never POST /api/location/reload: it rebuilds every location of the shared server
    # and cancels the user's pending permissions and forms. The server watches the
    # location's config and reloads that location alone; a cold one reads it on load.
    wait_until(lambda: REVIEWER_AGENT in location_agents(api, location),
               f"the {REVIEWER_AGENT} agent of {base / OVERLAY_FILE}", wait_seconds * 2)
    resume = cfg.get("reviewer_resume") if reopen else None
    if resume and not opencode_session_exists(api, resume):
        print(f"pair.py: the kept reviewer session {resume} no longer exists; starting a new "
              "one", file=sys.stderr)
        resume = None
    # session rules, so a subagent the reviewer starts cannot edit either
    rules = reviewer_permissions(api, base, REVIEWER_AGENT)
    if resume:
        api.request("PATCH", f"/api/session/{resume}", {"permissions": rules})
    cfg["opencode"]["session"] = resume or create_opencode_session(
        api, base, profile(stage, "reviewer", provider),
        {"title": REVIEWER_TITLE, "permissions": rules})
    cfg["roles"]["reviewer"]["agent"] = REVIEWER_AGENT
    drop_thread_sessions(base, cfg["opencode"]["session"])


def launch(base: Path, sid: str, reopen: bool, wait_seconds: float,
           provider: str | None = None) -> dict:
    cfg = load_config(base)
    provider, moved = cli_provider(provider)
    if moved == "antigravity" and "opencode" in (cfg["roles"]["writer"]["kind"],
                                                 cfg["roles"]["reviewer"]["kind"]):
        raise PairError(GOOGLE_RUNS_ON_AGY.format(
            fix="this pair has an OpenCode role, so start a new pair with --provider google"))
    if moved == "claude" and cfg["roles"]["reviewer"]["kind"] != "claude":
        raise PairError(CLAUDE_RUNS_NO_OPENCODE.format(
            fix=f"this pair has the {cfg['roles']['reviewer']['kind']} reviewer, so start a "
                "new pair with --provider claude"))
    before = cfg.get("opencode_provider") or DEFAULT_PROVIDER
    if (reopen and provider and provider != before and cfg.get("reviewer_resume")
            and cfg["roles"]["reviewer"]["kind"] == "opencode"):
        # the kept reviewer session would stay on the old provider's model
        raise PairError(f"this re-open keeps the reviewer session on {before}: re-open "
                        "without --provider")
    chosen = record_provider(cfg, provider)
    if (chosen != before and cfg["roles"]["writer"]["kind"] == "opencode"
            and cfg.get("opencode_session")):
        # the record and the running writer session never differ
        api = OpenCodeApi()
        wanted = profile(record_stage(cfg), "writer", chosen)
        require_provider_follow(api, base, wanted["model"]["providerID"])
        apply_writer_profile(api, cfg, cfg["opencode_session"], wanted)
    cfg["agterm_session"] = sid
    save_config(base, cfg)
    start_reviewer(base, cfg, sid, reopen, wait_seconds)
    return cfg


def cmd_launch(args: argparse.Namespace) -> int:
    cfg = launch(resolve_base(args.base), args.session, args.reopen, args.wait_seconds,
                 args.provider)
    print(json.dumps({"session": args.session, "opencode_session": cfg["opencode"]["session"]}))
    return 0


def start_reviewer(base: Path, cfg: dict, sid: str, reopen: bool, wait_seconds: float) -> None:
    """Bind the opencode session, start the reviewer in the right pane, flush backlogs."""
    kind = cfg["roles"]["reviewer"]["kind"]
    if kind == "opencode":
        bind_reviewer_session(base, cfg, reopen, wait_seconds)
    elif cfg["roles"]["writer"]["kind"] != "opencode":
        pass  # Claude Code with Antigravity: no OpenCode session to bind
    elif cfg.get("opencode_session"):
        # the OpenCode writer runs the session that opencode-args created or resumed
        cfg["opencode"]["session"] = cfg["opencode_session"]
    else:
        raise PairError("the OpenCode writer session is not recorded: the launcher runs "
                        f"python3 {PAIR_PY} opencode-args before launch")
    save_config(base, cfg)
    ctl("session", "split", "on", "--target", sid)
    wait_until(lambda: find_session(sid).get("splitForegroundShell"), "the split shell",
               wait_seconds)
    pane = ("--stdin", "--target", sid, "--pane", "right")
    line = reviewer_command(base, cfg, reopen)
    for attempt in range(1, LAUNCH_ATTEMPTS + 1):
        ctl("session", "type", *pane, input_text=line)
        # Return as its own event: a TUI can read text+Enter in one burst as a paste
        ctl("session", "type", *pane, input_text="\n")
        try:
            wait_until(lambda: runs(find_session(sid).get("splitForeground"), kind),
                       f"the {kind} reviewer", wait_seconds)
            break
        except PairError:
            node = find_session(sid)
            # retype only into an idle shell: a garbled line failed and left the prompt
            if (attempt == LAUNCH_ATTEMPTS or node.get("splitForeground")
                    or not node.get("splitForegroundShell")):
                raise
    if kind == "opencode":
        # the brief before any peer message: the backlog below must never be the
        # reviewer's first prompt
        prompt_session(cfg["opencode"]["session"], (pair_dir(base) / "reviewer-brief.txt")
                       .read_text(encoding="utf-8"))
    for role in ROLES:
        if cfg["roles"][role]["kind"] == "opencode":
            # messages queued while no opencode session existed (a failed send, a re-open)
            flush_opencode(base, cfg, role)


# a reviewer gets this long to exit on SIGTERM before it gets SIGKILL
KILL_GRACE_SECONDS = 5


def process_command(pid: int) -> str:
    return subprocess.run(["ps", "-o", "command=", "-p", str(pid)], capture_output=True,
                          text=True, check=False).stdout.strip()


def agy_reviewer_log(base: Path) -> Path:
    return pair_dir(base) / "agy-reviewer.log"


def is_reviewer_process(base: Path, cfg: dict, command: str) -> bool:
    """Only the reviewer runs this command line: a recycled pid or a neighbour does not."""
    if cfg["roles"]["reviewer"]["kind"] == "antigravity":
        words = command.split()
        mark = ["--log-file", str(agy_reviewer_log(base))]
        return (bool(words) and Path(words[0]).name == PROCESS_NAMES["antigravity"]
                and any(words[i:i + 2] == mark for i in range(len(words))))
    if cfg["roles"]["reviewer"]["kind"] == "opencode":
        session = cfg["opencode"].get("session")
        words = command.split()
        return (bool(session) and any(Path(w).name == "opencode" for w in words)
                and any(words[i:i + 2] == ["--session", session] for i in range(len(words))))
    return "claude" in command and f"--settings {claude_settings_file(base, 'reviewer')}" in command


def reviewer_pids(base: Path, cfg: dict) -> list[int]:
    """The live reviewer processes: the terminal of the OpenCode reviewer session, or the
    Claude Code or Antigravity reviewer."""
    if cfg["roles"]["reviewer"]["kind"] == "opencode":
        session = cfg["opencode"].get("session")
        if not session:
            return []
        mark = f"--session {session}"
    elif cfg["roles"]["reviewer"]["kind"] == "antigravity":
        mark = str(agy_reviewer_log(base))
    else:
        mark = str(claude_settings_file(base, "reviewer"))
    out = subprocess.run(["pgrep", "-f", "--", mark], capture_output=True, text=True,
                         check=False).stdout
    # pgrep -f matches any command line with the mark: keep only the reviewer itself
    return [pid for pid in sorted({int(x) for x in out.split() if x.isdigit()})
            if pid != os.getpid() and is_reviewer_process(base, cfg, process_command(pid))]


def reviewer_alive(base: Path, cfg: dict) -> bool:
    if cfg["roles"]["reviewer"]["kind"] == "opencode":
        # the shared server outlives the pane: the reviewer is its terminal
        return opencode_up() and bool(reviewer_pids(base, cfg))
    return bool(reviewer_pids(base, cfg))


def kill_reviewer(base: Path, cfg: dict) -> list[int]:
    pids = reviewer_pids(base, cfg)
    for pid in pids:
        try:
            os.kill(pid, signal.SIGTERM)
        except ProcessLookupError:
            pass
    deadline = time.monotonic() + KILL_GRACE_SECONDS
    while any(pid_alive(p) for p in pids) and time.monotonic() < deadline:
        time.sleep(0.2)
    for pid in pids:
        # check again: the pid may have been reused after the reviewer exited
        if pid_alive(pid) and is_reviewer_process(base, cfg, process_command(pid)):
            try:
                os.kill(pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
    return pids


def drop_thread_sessions(base: Path, pair_session: str) -> None:
    """Delete the thread sessions of every other pair session.

    A thread keeps its session while its pair session runs, so `thread resume` reaches the
    reviewer subagent that knows the topic; after a relaunch it cannot be resumed.
    """
    api = OpenCodeApi()
    with threads_lock(base):
        for path, meta in all_threads(base):
            if meta.get("pair_session") == pair_session or meta.get("session_deleted"):
                continue
            try:
                api.request("DELETE", f"/api/session/{meta['reviewer_session']}")
            except OpenCodeNotFound:
                pass
            except PairError as exc:
                # the next launch tries again; a launch never fails on cleanup
                print(f"pair.py: could not delete the session of thread {meta['id']}: {exc}",
                      file=sys.stderr)
                continue
            meta["session_deleted"] = True
            save_meta(path, meta)


def close_threads_of(base: Path, session: str | None) -> list[str]:
    """Close the threads of a dead reviewer: free their files, refuse late replies."""
    now = int(time.time() * 1000)
    closed = []
    with threads_lock(base):
        for path, meta in all_threads(base):
            if meta["status"] != "closed" and meta.get("pair_session") == session:
                meta.update(status="closed", closed_ms=now, restarted_ms=now)
                save_meta(path, meta)
                closed.append(meta["id"])
    return closed


def cmd_restart_reviewer(args: argparse.Namespace) -> int:
    base = resolve_base(args.base)
    if args.check:
        print(json.dumps({"alive": reviewer_alive(base, load_config(base))}))
        return 0
    print(json.dumps(restart_reviewer(base, args.wait_seconds)))
    return 0


def restart_reviewer(base: Path, wait_seconds: float) -> dict:
    """Kill a dead or stuck reviewer and start it again in its pane with the catch-up brief."""
    cfg = load_config(base)
    seen = cfg.get("reviewer_generation", 0)
    with open(pair_dir(base) / "restart.lock", "w") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        cfg = load_config(base)
        if cfg.get("reviewer_generation", 0) != seen:
            # another caller restarted it while this one waited for the lock
            return {"restarted": False, "opencode_session": cfg["opencode"]["session"],
                    "reason": "already restarted by another caller"}
        sid = cfg.get("agterm_session")
        if not sid:
            raise PairError("no agterm session in .pair/config.json (pair.py launch sets it)")
        kind = cfg["roles"]["reviewer"]["kind"]
        if kind == "opencode" and not opencode_up():
            # nothing can start a new session: the old one stays bound for its return
            raise PairError("the OpenCode server does not answer: start it (any opencode "
                            "command starts the background server), then run this again")
        killed = kill_reviewer(base, cfg)
        with bus_lock(base) as state:
            state.pop("pending", None)  # the new reviewer answers from the catch-up brief
        closed = []
        if kind == "opencode":
            old = cfg["opencode"].get("session")
            closed = close_threads_of(base, old)
            if old:
                # its turn runs on without its terminal
                stop_opencode_turns([old])
            # launch creates and binds a new session
            cfg["opencode"] = {"session": None}
        else:
            # the OpenCode writer keeps its server and session; only the old waiter goes
            retire_waiter(base, "reviewer")
        save_config(base, cfg)
        try:
            wait_until(lambda: not runs(find_session(sid).get("splitForeground"), kind),
                       "the reviewer pane to return to its shell", wait_seconds)
        except PairError:
            pass  # start_reviewer retypes the start line into a pane that lost it
        start_reviewer(base, cfg, sid, True, wait_seconds)
        cfg["reviewer_generation"] = seen + 1
        save_config(base, cfg)
    return {"restarted": True, "killed": killed, "closed_threads": closed,
            "opencode_session": cfg["opencode"]["session"]}


THREAD_STATUSES = ("open", "agreed", "disputed", "closed")
# how long thread open waits for a cold folder to list the agent of its session
THREAD_AGENT_SECONDS = float(os.environ.get("PAIR_THREAD_AGENT_SECONDS", "15"))
# what a reviewer session denies besides its agent's asks: edits, and the actions a blanket
# allow does not grant (OpenCode 2.5.1 `explicitActions`), whose ask nobody answers
REVIEWER_DENIES = [{"action": "artifact_publish", "resource": "*", "effect": "deny"},
                   REVIEWER_EDIT_DENY]
THREAD_BRIEF = (
    "PAIR THREAD {id}: you are the REVIEWER of this one decision only, in a subagent "
    "session of the pair reviewer. Topic: {topic}. Files: {files}. Read {thread_md} and "
    "follow it: you are READ-ONLY, and you check the proposal against the "
    "code and the project conventions before you answer. Answer ONLY with: python3 {py} "
    "thread send --base {base} --id {id} --key {key} --to writer --stdin, with a body that "
    "starts with "
    "VIEW:, AGREE:, COUNTER:, QUESTION: or ANSWER:. Form your own VIEW before you read the "
    "view of the writer. Keep the key to yourself. Later messages of this thread arrive here and "
    "start with [pair#<n> writer {id}].")


def threads_dir(base: Path) -> Path:
    return pair_dir(base) / "threads"


def thread_dir(base: Path, tid: str) -> Path:
    path = threads_dir(base) / tid
    if not re.fullmatch(r"t\d+", tid) or not (path / "meta.json").is_file():
        raise PairError(f"no thread {tid}")
    return path


def load_meta(path: Path) -> dict:
    return json.loads((path / "meta.json").read_text())


def save_meta(path: Path, meta: dict) -> None:
    tmp = path / "meta.json.tmp"
    tmp.write_text(json.dumps(meta, indent=2) + "\n")
    tmp.replace(path / "meta.json")


def all_threads(base: Path) -> list[tuple[Path, dict]]:
    root = threads_dir(base)
    if not root.is_dir():
        return []
    found = [(p, load_meta(p)) for p in root.glob("t*") if (p / "meta.json").is_file()]
    return sorted(found, key=lambda item: int(item[0].name[1:]))


def norm_files(raw: str) -> list[str]:
    files = []
    for item in raw.split(","):
        item = item.strip()
        while item.startswith("./"):
            item = item[2:]
        if item:
            files.append(item)
    if not files:
        raise PairError("--files names no file")
    return files


def overlaps(a: str, b: str) -> bool:
    """Same file, or one is a directory (ends with /) that holds the other."""
    return a == b or (a.endswith("/") and b.startswith(a)) or (b.endswith("/") and a.startswith(b))


def threads_lock(base: Path):
    """Two forks may open or resume threads at the same moment."""
    root = threads_dir(base)
    root.mkdir(parents=True, exist_ok=True)
    lock = open(root / ".lock", "w")
    fcntl.flock(lock, fcntl.LOCK_EX)
    return lock


def refuse_overlap(base: Path, files: list[str], skip: str | None = None) -> None:
    for path, meta in all_threads(base):
        if meta["status"] == "closed" or path.name == skip:
            continue
        for mine in files:
            for theirs in meta["files"]:
                if overlaps(mine, theirs):
                    raise PairError(f"thread {path.name} ({meta['status']}) already covers "
                                    f"{theirs}; go on after it is closed", code=5)


def new_thread_dir(base: Path, files: list[str]) -> Path:
    """Take the next free t<n>, refusing files that an unclosed thread covers."""
    root = threads_dir(base)
    with threads_lock(base):
        refuse_overlap(base, files)
        n = 1
        while (root / f"t{n}").exists():
            n += 1
        path = root / f"t{n}"
        path.mkdir()
        return path


def key_hash(key: str) -> str:
    return hashlib.sha256(key.encode()).hexdigest()


def flush_thread(base: Path, cfg: dict, path: Path, meta: dict) -> None:
    """Deliver the thread's queued writer messages to its reviewer child as one prompt.

    The first delivery carries the thread brief with a fresh reply key. Neither is
    written to disk: the main reviewer reads .pair/ and must not answer the thread.
    """
    records = unread(base, "reviewer", meta["id"])
    if not records:
        return
    text = render_all(records)
    key = None
    if not meta.get("briefed"):
        key = secrets.token_hex(8)
        text = THREAD_BRIEF.format(id=meta["id"], topic=meta["topic"], key=key,
                                   files=", ".join(meta["files"]), base=base,
                                   thread_md=SKILL_DIR / "pair-thread.md",
                                   py=PAIR_PY) + "\n\n" + text
    prompt_session(meta["reviewer_session"], text)
    if key:
        meta.update(briefed=True, key_sha256=key_hash(key))
        save_meta(path, meta)
    mark_read(base, "reviewer", records[-1]["id"], meta["id"])


def reviewer_permissions(api: OpenCodeApi, base: Path, agent: str) -> list[dict]:
    """The rules a reviewer session (the pair reviewer or a thread) adds to its agent's:
    restrictions only.

    OpenCode 2 puts a session's rules after its agent's, and the last matching rule wins,
    so an allow here would override the agent's and the user's own denies. A subagent the
    session starts runs its own agent's rules plus these session rules, so the edit ban
    reaches it too: the agent's own ban does not. No terminal answers a thread session,
    so an `ask` would wait forever: each ask rule of the agent comes back as a deny. An
    allow of the agent after an overlapping ask is denied too, which is the safe side.
    """
    location = Path(os.path.realpath(base))

    def listed() -> dict | None:
        agents = api.request("GET", "/api/agent", directory=location) or []
        return next((a for a in agents if isinstance(a, dict) and a.get("id") == agent), None)

    info = listed()
    if info is None:
        # a folder the server is still loading lists no agents, or only built-in ones
        try:
            info = wait_until(listed, f"the {agent} agent", THREAD_AGENT_SECONDS)
        except PairError:
            raise PairError(f"the OpenCode server lists no agent {agent} for {base}") from None
    asks = []
    for rule in info.get("permissions") or []:
        if not isinstance(rule, dict) or rule.get("effect") != "ask":
            continue
        if not isinstance(rule.get("action"), str) or not isinstance(rule.get("resource"), str):
            raise PairError(f"the {agent} agent has a permission rule without an action or a "
                            f"resource: {json.dumps(rule)}")
        asks.append({"action": rule["action"], "resource": rule["resource"], "effect": "deny"})
    return [*asks, *REVIEWER_DENIES]


def cmd_thread_open(args: argparse.Namespace) -> int:
    base = resolve_base(args.base)
    cfg = load_config(base)
    if cfg["roles"]["reviewer"]["kind"] != "opencode":
        raise PairError("threads need an OpenCode reviewer; use send and the decision loop",
                        code=2)
    refuse_stopped(base, "reviewer")
    parent = cfg["opencode"].get("session")
    if not parent:
        raise PairError("the opencode session is not bound yet (pair.py launch binds it)")
    files = norm_files(args.files)
    body = read_body(args)
    path = new_thread_dir(base, files)
    tid = path.name
    api = OpenCodeApi()
    try:
        # the agent and model the pair reviewer runs now; a top-level session, because a
        # child session wakes its parent after each turn, which costs the reviewer a turn
        wanted = profile(record_stage(cfg), "reviewer", record_provider(cfg, None))
        pair_info = api.request("GET", f"/api/session/{parent}") or {}
        agent = pair_info.get("agent") or wanted["agent"]
        session = create_opencode_session(
            api, base, {"agent": agent, "model": pair_info.get("model") or wanted["model"]},
            {"title": f"pair {tid}: {args.topic}", "metadata": {"pair": parent, "thread": tid},
             "permissions": reviewer_permissions(api, base, agent)})
    except PairError as exc:
        shutil.rmtree(path, ignore_errors=True)
        raise PairError(f"could not create the reviewer session of the thread: {exc}") from exc
    meta = {"id": tid, "topic": args.topic, "files": files, "status": "open",
            "reviewer_session": session, "pair_session": parent, "briefed": False,
            "created_ms": int(time.time() * 1000)}
    save_meta(path, meta)
    bus_send(base, "writer", "reviewer", body, ch=tid)
    try:
        # off the session list of the terminal, where only the pair sessions belong
        api.request("PATCH", f"/api/session/{session}", {"archived": True})
        flush_thread(base, cfg, path, meta)
    except PairError as exc:
        # a thread nobody answers only holds its files and its liaison: leave none
        with contextlib.suppress(PairError):
            api.request("DELETE", f"/api/session/{session}")
        shutil.rmtree(path, ignore_errors=True)
        raise PairError(f"thread not opened: its proposal did not reach the reviewer "
                        f"subagent ({exc})") from exc
    print(json.dumps({"id": tid, "reviewer_session": session}))
    return 0


def cmd_thread_send(args: argparse.Namespace) -> int:
    base = resolve_base(args.base)
    cfg = load_config(base)
    refuse_stopped(base, args.to)
    path = thread_dir(base, args.id)
    meta = load_meta(path)
    if meta["status"] != "open" and args.to == "reviewer":
        raise PairError(f"thread {args.id} is {meta['status']}: to discuss it again with its "
                        f"reviewer subagent, run python3 {PAIR_PY} thread resume --base {base} "
                        f"--id {args.id} --stdin")
    if meta["status"] != "open":
        raise PairError(f"thread {args.id} is {meta['status']}: the writer has settled it. "
                        "Do not send it again, here or anywhere else.")
    if args.to == "writer":
        if not args.key:
            raise PairError("--key is required: only the reviewer subagent of the thread, "
                            "which got the key in its first prompt, replies to the writer")
        if key_hash(args.key) != meta.get("key_sha256"):
            raise PairError(f"wrong --key for thread {args.id}")
    body = read_body(args)
    rec = bus_send(base, other(args.to), args.to, body, ch=args.id)
    if args.to == "reviewer":
        flush_thread(base, cfg, path, meta)
    # with threads the main reviewer sends the writer nothing but FYIs, so no main-channel
    # message would ever release them; the writer's wait delivers them as one batch
    release_held(base, "writer")
    print(json.dumps({"sent": rec["id"], "thread": args.id}))
    return 0


def cmd_thread_resume(args: argparse.Namespace) -> int:
    """Discuss a topic again with the reviewer subagent that already knows it."""
    base = resolve_base(args.base)
    cfg = load_config(base)
    refuse_stopped(base, "reviewer")
    path = thread_dir(base, args.id)
    body = read_body(args)
    with threads_lock(base):
        meta = load_meta(path)
        if meta.get("pair_session") != cfg["opencode"].get("session"):
            raise PairError(f"the reviewer of thread {args.id} is gone with its pair session "
                            "(the reviewer was relaunched): run thread open", code=6)
        if meta["status"] == "open":
            # a second liaison would race the running one for the same replies
            raise PairError(f"thread {args.id} is open: its liaison still runs. Send it the "
                            "follow-up with SendMessage instead", code=5)
        refuse_overlap(base, meta["files"], skip=args.id)
        # the rules of thread open may be stale: a later ask of the agent would hang it
        api = OpenCodeApi()
        session = meta["reviewer_session"]
        agent = (api.request("GET", f"/api/session/{session}") or {}).get("agent")
        api.request("PATCH", f"/api/session/{session}",
                    {"permissions": reviewer_permissions(api, base, agent or REVIEWER_AGENT)})
        meta["status"] = "open"
        meta.pop("closed_ms", None)
        save_meta(path, meta)
    bus_send(base, "writer", "reviewer", body, ch=args.id)
    flush_thread(base, cfg, path, meta)
    print(json.dumps({"id": args.id, "reviewer_session": meta["reviewer_session"],
                      "status": "open"}))
    return 0


def cmd_thread_wait(args: argparse.Namespace) -> int:
    """Block until the thread's reviewer replies (0), stops without a reply (9), fails (10).

    The reviewer subagent's event stream decides 9 and 10 at once, so the liaison never
    pings a reviewer that is still working, and never waits out a dead one.
    """
    base = resolve_base(args.base)
    cfg = load_config(base)
    meta = load_meta(thread_dir(base, args.id))
    session = meta.get("reviewer_session")
    deadline = time.monotonic() + args.timeout if args.timeout else None
    events = None
    idle_at = down_at = None
    if session and cfg["roles"]["reviewer"]["kind"] == "opencode":
        events = SessionEvents({session})
        events.start()
        if opencode_busy(session) is False:
            idle_at = time.monotonic()  # it may have stopped before this wait started
    with BusWatch(base) as watch:
        while True:
            records = take_unread(base, "writer", args.id)
            if records:
                print(f"THREAD {args.id} MESSAGES ({len(records)}):")
                print(render_all(records))
                return 0
            now = time.monotonic()
            for kind, _session, detail in events.drain() if events else []:
                if kind == "busy":
                    idle_at = None
                elif kind == "idle":
                    idle_at = idle_at or now
                elif kind == "up":
                    down_at = None
                elif kind == "down":
                    down_at = down_at or now
                elif kind == "error":
                    print(f"THREAD {args.id} ERROR: the reviewer subagent failed: {detail}")
                    return THREAD_ERROR_EXIT
            if idle_at is not None and now - idle_at >= IDLE_GRACE_SECONDS:
                print(f"THREAD {args.id} IDLE: the reviewer subagent ended its turn without "
                      "a reply.")
                return THREAD_IDLE_EXIT
            if down_at is not None and now - down_at >= DOWN_GRACE_SECONDS:
                print(f"THREAD {args.id} ERROR: the reviewer's OpenCode server does not answer.")
                return THREAD_ERROR_EXIT
            left = WATCH_SECONDS
            if deadline is not None:
                left = deadline - now
                if left <= 0:
                    return 4
            watch.wait(min(left, WATCH_SECONDS))


def cmd_thread_close(args: argparse.Namespace) -> int:
    base = resolve_base(args.base)
    path = thread_dir(base, args.id)
    meta = load_meta(path)
    replies = unread(base, "writer", args.id)
    if replies:
        raise PairError(f"thread {args.id} has {len(replies)} unread reviewer repl"
                        f"{'y' if len(replies) == 1 else 'ies'}: read them first with "
                        f"python3 {PAIR_PY} thread wait --base {base} --id {args.id}, "
                        "answer them, then close", code=8)
    if args.status in ("agreed", "disputed"):
        if not args.stdin:
            raise PairError(f"--status {args.status} needs the decision on --stdin")
        decision = read_body(args)
        (path / "decision.md").write_text(decision + "\n", encoding="utf-8")
        ids = [r["id"] for r in bus_records(base) if r["ch"] == args.id]
        trace = f"- messages: pair#{ids[0]}–pair#{ids[-1]} in .pair/bus.jsonl" if ids else ""
        append_decision(base, f"{args.id} {args.status}: {meta['topic']} "
                              f"[{', '.join(meta['files'])}]", decision, trace)
    meta["status"] = args.status
    if args.status == "closed":
        meta["closed_ms"] = int(time.time() * 1000)
    save_meta(path, meta)
    print(json.dumps({"id": args.id, "status": args.status}))
    return 0


def decisions_file(base: Path) -> Path:
    return pair_dir(base) / "decisions.md"


def append_decision(base: Path, title: str, text: str, trace: str = "") -> None:
    """One log of every pair decision, read on catch-up instead of the whole message log.

    It is the only copy in every stage: the planner copies it into PLAN.md (SKILL.md,
    Model decisions log). `trace` names the journal messages of the decision.
    """
    logged = f"{text}\n{trace}" if trace else text
    with open(decisions_file(base), "a", encoding="utf-8") as log:
        log.write(f"## {title}\n\n{logged}\n\n")


def section_bounds(lines: list[str], heading: str) -> tuple[int, int] | None:
    """The line range of a `## ` section (heading included), outside code fences."""
    start, fenced = None, False
    for i, line in enumerate(lines):
        if line.startswith("```"):
            fenced = not fenced
        if fenced:
            continue
        if start is None and line.rstrip("\n") == heading:
            start = i
        elif start is not None and line.startswith("## "):
            return start, i
    return (start, len(lines)) if start is not None else None


def insert_before_heading(text: str, heading: str, entry: str) -> str:
    """Put the entry above `heading`, or at the end of the file without it."""
    block = entry.strip("\n") + "\n\n"
    lines = text.splitlines(keepends=True)
    bounds = section_bounds(lines, heading)
    if bounds is None:
        head = text.rstrip("\n")
        return f"{head}\n\n{block}" if head else block
    start, _ = bounds
    head = "".join(lines[:start]).rstrip("\n")
    return f"{head}\n\n{block}{''.join(lines[start:])}" if head else block + "".join(lines[start:])


def load_pending(base: Path) -> list[dict]:
    path = base / PLAN_LOG_PENDING
    try:
        return json.loads(path.read_text(encoding="utf-8"))
    except FileNotFoundError:
        return []
    except json.JSONDecodeError as exc:
        raise PairError(f"{path} is not JSON: {exc}") from exc


def save_pending(base: Path, pending: list[dict]) -> None:
    path = base / PLAN_LOG_PENDING
    if not pending:
        path.unlink(missing_ok=True)
        return
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_name(path.name + ".tmp")
    tmp.write_text(json.dumps(pending, indent=1, ensure_ascii=False) + "\n", encoding="utf-8")
    tmp.replace(path)


def task_log_file(base: Path, kind: str) -> Path:
    return base / (QA_FILE if kind == "qa" else SINGLE_DECISIONS_FILE)


def append_task_log(base: Path, kind: str, entry: str) -> Path:
    path = task_log_file(base, kind)
    text = path.read_text(encoding="utf-8") if path.exists() else ""
    text = insert_before_heading(text, REVIEWS_HEADING, entry)
    path.write_text(text, encoding="utf-8")
    exclude_from_git(base, f"/{path.name}")
    return path


def release_plan_log(base: Path) -> int:
    """Move the entries an older pair.py held for PLAN.md to the task logs: the number moved.
    A held pair decision is dropped: .pair/decisions.md already has it."""
    moved = [item for item in load_pending(base) if not item.get("mirror")]
    for item in moved:
        append_task_log(base, item["kind"], item["entry"])
    save_pending(base, [])
    return len(moved)


def next_log_id(base: Path, kind: str) -> int:
    """The next Q<n> / D<n> over PLAN.md, the held entries and the task log."""
    texts = [item["entry"] for item in load_pending(base) if item["kind"] == kind]
    for path in (base / "PLAN.md", task_log_file(base, kind)):
        if path.is_file():
            texts.append(path.read_text(encoding="utf-8"))
    ids = [int(m) for t in texts for m in PLAN_LOG_IDS[kind].findall(t)]
    return max(ids, default=0) + 1


def log_entry(base: Path, kind: str, heading: str, body: str) -> str:
    """Log one Q&A entry or one model decision of a single session in its task log; the
    heading carries the task stage."""
    release_plan_log(base)
    stage = "IMPL" if impl_reached(base) else "PLAN"
    prefix = "Q" if kind == "qa" else "D"
    entry = (f"### {prefix}{next_log_id(base, kind)} — {heading.format(stage=stage)}"
             f"\n\n{body}")
    return str(append_task_log(base, kind, entry))


def cmd_qa(args: argparse.Namespace) -> int:
    """Log one question and its answers (SKILL.md, Q&A log)."""
    base = Path(args.base).resolve()
    body = sys.stdin.read().strip()
    if not body:
        raise PairError("empty entry")
    date = time.strftime("%Y-%m-%d")
    logged = log_entry(base, "qa", f"{args.topic} ({date}, {{stage}})", body)
    print(json.dumps({"logged": logged}))
    return 0


def cmd_model_decided(args: argparse.Namespace) -> int:
    """Log one model decision of a single session (SKILL.md, Model decisions log)."""
    base = Path(args.base).resolve()
    body = sys.stdin.read().strip()
    if not body:
        raise PairError("empty entry")
    date = time.strftime("%Y-%m-%d")
    logged = log_entry(base, "decision", f"{args.topic} ({date}, {{stage}}, {args.by})", body)
    print(json.dumps({"logged": logged}))
    return 0


def cmd_plan_log_flush(args: argparse.Namespace) -> int:
    """Move the entries an older pair.py held for PLAN.md to the task logs (kept for old
    callers and old tasks; PLAN.md is never written)."""
    moved = release_plan_log(Path(args.base).resolve())
    print(json.dumps({"written": moved, "held": 0}))
    return 0


def cmd_decided(args: argparse.Namespace) -> int:
    """Log a decision settled on the main channel (no thread records it there)."""
    base = resolve_base(args.base)
    append_decision(base, f"main: {args.topic}", read_body(args))
    print(json.dumps({"logged": str(decisions_file(base))}))
    return 0


def cmd_user_decided(args: argparse.Namespace) -> int:
    """Log a user decision made on IMPL, in either mode: a single session has no .pair/."""
    base = Path(args.base).resolve()
    words = sys.stdin.read().strip()
    if not words:
        raise PairError("empty decision")
    path = base / USER_DECISIONS_FILE
    with open(path, "a", encoding="utf-8") as log:
        log.write(f"### {time.strftime('%Y-%m-%d')}\n\n{words}\n\n")
    exclude_from_git(base, f"/{USER_DECISIONS_FILE}")
    print(json.dumps({"logged": str(path)}))
    return 0


REVIEW_LEDGER = "review-ledger.md"
PREMORTEM_FILE = "files/premortem.md"
LEDGER_ENTRY_RE = re.compile(r"^## R(\d+) ", re.M)
FINDING_RE = re.compile(r"^\s*-\s*(P[012])\b", re.M)
KIND_RE = re.compile(r"^([A-Z]+):")
# the writer takes the reviewer's amended merge (pair.md, The decision loop, step 6)
TAKEN_MERGE = "AGREE: taking your amended merge"
DECISION_HEADING_RE = re.compile(r"^## (\S+) (agreed|disputed|closed)\b", re.M)
SCORECARD_ARCHIVE = "pair-scorecards.jsonl"


def ledger_line(body: str, key: str) -> str:
    """The value of the `key:` line of a ledger entry, or an empty string."""
    match = re.search(rf"^{key}:\s*(.*)$", body, re.M)
    return match.group(1).strip() if match else ""


def cmd_reviewed(args: argparse.Namespace) -> int:
    """Log one review batch of the reviewer: the files it read, what it checked, and its
    findings. It sends nothing, so it costs the writer no turn (pair-reviewer.md)."""
    base = resolve_base(args.base)
    body = sys.stdin.read().strip()
    if not ledger_line(body, "files") or not ledger_line(body, "checked"):
        raise PairError("a ledger entry needs a 'files:' line and a 'checked:' line "
                        "(pair-reviewer.md, Review ledger)")
    path = pair_dir(base) / REVIEW_LEDGER
    text = path.read_text(encoding="utf-8") if path.exists() else ""
    n = max((int(m) for m in LEDGER_ENTRY_RE.findall(text)), default=0) + 1
    stage = load_config(base).get("stage", "plan").upper()
    with open(path, "a", encoding="utf-8") as ledger:
        ledger.write(f"## R{n} {time.strftime('%Y-%m-%d %H:%M')} {stage}\n\n{body}\n\n")
    findings = {p: 0 for p in ("P0", "P1", "P2")}
    for p in FINDING_RE.findall(body):
        findings[p] += 1
    print(json.dumps({"logged": str(path), "id": f"R{n}", "findings": findings}))
    return 0


def reviewed_by(entries: list[str], landed: str) -> bool:
    """Whether a ledger entry names the landed file: the same path, or a path that the
    reviewer wrote relative to its repo or as a folder."""
    for entry in entries:
        entry = entry.strip().rstrip("/")
        if entry and (landed == entry or landed.endswith(f"/{entry}")
                      or landed.startswith(f"{entry}/")):
            return True
    return False


# generated files that no reviewer reads: they never count as unreviewed (retro 2026-12-27:
# go.mod and go.sum churn were 34 of 111 unreviewed flags)
GENERATED_RE = re.compile(r"(?:^|/)(?:go\.sum|package-lock\.json|yarn\.lock|pnpm-lock\.yaml"
                          r"|uv\.lock|poetry\.lock|Cargo\.lock)$|\.pb\.go$")


def landed_path(base: Path, entry: str) -> str | None:
    """The path of one LANDED entry: the whole entry when that file exists (a path can hold
    spaces: `docs/01. general.md`), else its first word, as an OpenCode writer types the line
    by hand and can add words after the files. None for a word that is no path."""
    whole = entry.strip()
    if whole and (base / whole).exists():
        return whole
    first = whole.split()[0] if whole else ""
    return first if first and ("." in first or "/" in first or (base / first).exists()) else None


def module_reviewed(landed: set[str], reviewed: list[str], path: str) -> bool:
    """A landed `go.mod` counts as reviewed when another landed file of its module was."""
    if not path.endswith("go.mod"):
        return False
    module = path[: -len("go.mod")]
    return any(f != path and f.startswith(module) and reviewed_by(reviewed, f) for f in landed)


def scorecard(base: Path) -> dict:
    """How the reviewer of one task performed: the numbers a weekly retro reads."""
    cfg = load_config(base)
    records = bus_records(base)
    messages: dict[str, dict[str, int]] = {role: {} for role in ROLES}
    landed_lines: list[str] = []
    taken = 0
    for rec in records:
        body = str(rec.get("b", ""))
        match = KIND_RE.match(body)
        if match and rec.get("from") in messages:
            kinds = messages[rec["from"]]
            kinds[match.group(1)] = kinds.get(match.group(1), 0) + 1
        if rec.get("from") == "writer" and body.startswith(TAKEN_MERGE):
            taken += 1
        landed_lines += [line for line in body.splitlines() if line.startswith("LANDED:")]
    with contextlib.suppress(FileNotFoundError, ValueError):
        state = json.loads((pair_dir(base) / "bus-state.json").read_text())
        for held in state.get("held", {}).get("reviewer", []):
            landed_lines += [line for line in str(held.get("b", "")).splitlines()
                             if line.startswith("LANDED:")]
    landed = {p for line in landed_lines for f in landed_files(line)
              if (p := landed_path(base, f)) is not None}
    ledger_path = pair_dir(base) / REVIEW_LEDGER
    ledger = ledger_path.read_text(encoding="utf-8") if ledger_path.exists() else ""
    reviewed = [f for line in re.findall(r"^files:\s*(.*)$", ledger, re.M)
                for f in line.split(",")]
    findings = {p: 0 for p in ("P0", "P1", "P2")}
    for p in FINDING_RE.findall(ledger):
        findings[p] += 1
    decisions = {"agreed": 0, "disputed": 0, "closed": 0}
    with contextlib.suppress(FileNotFoundError):
        for _, status in DECISION_HEADING_RE.findall(decisions_file(base).read_text(encoding="utf-8")):
            decisions[status] += 1
    stamps = [rec["ts"] for rec in records if isinstance(rec.get("ts"), (int, float))]
    iso = lambda ms: time.strftime("%Y-%m-%dT%H:%M:%S", time.localtime(ms / 1000))  # noqa: E731
    return {
        "task": base.name,
        "stage": cfg.get("stage"),
        "writer": cfg["roles"]["writer"]["kind"],
        "reviewer": cfg["roles"]["reviewer"]["kind"],
        "provider": cfg.get("opencode_provider"),
        "first": iso(min(stamps)) if stamps else None,
        "last": iso(max(stamps)) if stamps else None,
        "messages": messages,
        "stops": messages["reviewer"].get("STOP", 0),
        "counters": messages["reviewer"].get("COUNTER", 0),
        "reviewer_merges_taken": taken,
        "decisions": decisions,
        "premortem": (pair_dir(base) / PREMORTEM_FILE).is_file(),
        "ledger": {"entries": len(LEDGER_ENTRY_RE.findall(ledger)), "findings": findings},
        "landed_files": len(landed),
        "unreviewed": sorted(f for f in landed if not GENERATED_RE.search(f)
                             and not reviewed_by(reviewed, f)
                             and not module_reviewed(landed, reviewed, f)),
        "reviewer_restarts": cfg.get("reviewer_generation", 0),
    }


def cmd_scorecard(args: argparse.Namespace) -> int:
    print(json.dumps(scorecard(resolve_base(args.base)), indent=2))
    return 0


def workspace_dir(base: Path) -> Path | None:
    """The `.workspace/` folder of the workspace that holds the worktree base, or None."""
    for folder in base.resolve().parents:
        if (folder / ".workspace").is_dir():
            return folder / ".workspace"
    return None


def archive_scorecard(base: Path) -> str | None:
    """Keep the scorecard of a pair that ends: cleanup removes `.pair/` with the base, and
    the weekly retro reads the archive. Returns the archive path, or None."""
    if not (pair_dir(base) / "config.json").is_file():
        return None
    folder = workspace_dir(base)
    if folder is None:
        return None
    card = {"ended": time.strftime("%Y-%m-%dT%H:%M:%S"), **scorecard(base)}
    path = folder / SCORECARD_ARCHIVE
    fd = os.open(path, os.O_WRONLY | os.O_APPEND | os.O_CREAT, 0o600)
    with os.fdopen(fd, "a", encoding="utf-8") as archive:
        archive.write(json.dumps(card) + "\n")
    return str(path)


def age(ms: int) -> str:
    seconds = max(0, int(time.time() - ms / 1000))
    if seconds < 60:
        return f"{seconds}s"
    if seconds < 3600:
        return f"{seconds // 60}m"
    return f"{seconds // 3600}h"


def cmd_threads(args: argparse.Namespace) -> int:
    base = resolve_base(args.base)
    rows = all_threads(base)
    for _path, meta in rows:
        print(f"{meta['id']:<4} {meta['status']:<8} {age(meta['created_ms']):>4}  "
              f"{meta['topic']}  [{', '.join(meta['files'])}]")
    if not rows:
        print("no threads")
    return 0


THREAD_COMMANDS = {"open": cmd_thread_open, "send": cmd_thread_send, "resume": cmd_thread_resume,
                   "wait": cmd_thread_wait, "close": cmd_thread_close}


def cmd_thread(args: argparse.Namespace) -> int:
    return THREAD_COMMANDS[args.thread_cmd](args)


COMMANDS = {"send": cmd_send, "wait": cmd_wait, "status": cmd_status, "log": cmd_log,
            "init": cmd_init, "end": cmd_end, "brief": cmd_brief, "launch": cmd_launch,
            "flush": cmd_flush, "inspect": cmd_inspect, "respawn": cmd_respawn,
            "user-prompt": cmd_user_prompt, "session-start": cmd_session_start,
            "guard": cmd_guard, "edit-guard": cmd_edit_guard, "idle": cmd_idle,
            "restart-reviewer": cmd_restart_reviewer, "decided": cmd_decided,
            "user-decided": cmd_user_decided, "plan-open": cmd_plan_open,
            "qa": cmd_qa, "model-decided": cmd_model_decided,
            "reviewed": cmd_reviewed, "scorecard": cmd_scorecard,
            "plan-log-flush": cmd_plan_log_flush,
            "thread": cmd_thread, "threads": cmd_threads, "stage": cmd_stage, "fresh": cmd_fresh,
            "stage-handoff": cmd_stage_handoff, "claude-args": cmd_claude_args,
            "opencode-args": cmd_opencode_args, "opencode-run": cmd_opencode_run,
            "agy-command": cmd_agy_command}


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(prog="pair.py", description=__doc__.splitlines()[0])
    sub = parser.add_subparsers(dest="cmd", required=True)

    send = sub.add_parser("send", help="send a message to the other agent")
    send.add_argument("--base", help="worktree base (default: found from the cwd)")
    send.add_argument("--to", choices=ROLES, required=True)
    send.add_argument("--user-request", action="store_true",
                      help="reviewer only: relay a change the user asked for")
    source = send.add_mutually_exclusive_group(required=True)
    source.add_argument("--stdin", action="store_true")
    source.add_argument("--file")

    decided = sub.add_parser("decided", help="log a decision settled on the main channel")
    decided.add_argument("--base")
    decided.add_argument("--topic", required=True)
    decided_source = decided.add_mutually_exclusive_group(required=True)
    decided_source.add_argument("--stdin", action="store_true")
    decided_source.add_argument("--file")

    user_decided = sub.add_parser("user-decided",
                                  help="log a user decision made after the plan approval")
    user_decided.add_argument("--base", required=True)
    user_decided.add_argument("--stdin", action="store_true", required=True)

    plan_open = sub.add_parser("plan-open", help="exit 1 once the plan is approved and closed")
    plan_open.add_argument("--base", required=True)

    qa = sub.add_parser("qa", help="log one question and its answers in "
                                   f"{QA_FILE}, in every stage")
    qa.add_argument("--base", required=True)
    qa.add_argument("--topic", required=True)
    qa.add_argument("--stdin", action="store_true", required=True)

    model_decided = sub.add_parser("model-decided",
                                   help="log a model decision of a single session in "
                                        f"{SINGLE_DECISIONS_FILE}, in every stage")
    model_decided.add_argument("--base", required=True)
    model_decided.add_argument("--topic", required=True)
    model_decided.add_argument("--by", choices=("main", "builder", "fixer"), required=True)
    model_decided.add_argument("--stdin", action="store_true", required=True)

    plan_log_flush = sub.add_parser("plan-log-flush",
                                    help="move the entries an older pair.py held for PLAN.md "
                                         "to the task logs")
    plan_log_flush.add_argument("--base", required=True)

    wait = sub.add_parser("wait", help="block until a message arrives (Claude side)")
    wait.add_argument("--base")
    wait.add_argument("--role", choices=ROLES, required=True)
    wait.add_argument("--timeout", type=float, default=0, help="seconds; 0 waits forever")
    wait.add_argument("--follow", action="store_true",
                      help="keep listening after a batch (run it under the Monitor tool)")

    flush = sub.add_parser("flush", help="deliver the unread backlog of an opencode role")
    flush.add_argument("--base")
    flush.add_argument("--to", choices=ROLES, required=True)

    inspect = sub.add_parser("inspect", help="one fact about an agterm task session")
    inspect.add_argument("--base")
    inspect.add_argument("--session", required=True)
    inspect.add_argument("--get", choices=("writer", "status", "paired"), required=True)

    respawn = sub.add_parser("respawn", help="replace a session with a new one after it")
    respawn.add_argument("--old", required=True)
    respawn.add_argument("--name", required=True)
    respawn.add_argument("--cwd", required=True)
    respawn.add_argument("--command", required=True)

    user_prompt = sub.add_parser("user-prompt",
                                 help="UserPromptSubmit hook: forward the user message to the peer")
    user_prompt.add_argument("--base")
    user_prompt.add_argument("--role", choices=ROLES, required=True)

    session_start = sub.add_parser("session-start",
                                   help="SessionStart hook after /clear: re-arm the pair")
    session_start.add_argument("--base")
    session_start.add_argument("--role", choices=ROLES, required=True)

    guard = sub.add_parser("guard", help="PostToolUse/Stop hook: catch a waiter nobody re-armed")
    guard.add_argument("--base")
    guard.add_argument("--role", choices=ROLES, required=True)

    edit_guard = sub.add_parser("edit-guard",
                                help="PreToolUse hook: refuse an edit to a file of an open "
                                     "thread")
    edit_guard.add_argument("--base")
    edit_guard.add_argument("--role", choices=ROLES, required=True)

    idle = sub.add_parser("idle", help="no work left: stop the waiter until new work arrives")
    idle.add_argument("--base")
    idle.add_argument("--role", choices=ROLES, required=True)

    status = sub.add_parser("status", help="roles, reachability and unread counts")
    status.add_argument("--base")

    log = sub.add_parser("log", help="print the message journal, oldest first")
    log.add_argument("--base")
    log.add_argument("--ch", help="one channel: main or a thread id (t3)")
    log.add_argument("--last", type=int, default=0, help="only the last N messages")

    end_cmd = sub.add_parser("end", help="end a pair: archive its scorecard to the workspace "
                                         "and remove the OpenCode config it wrote")
    end_cmd.add_argument("--base", required=True)

    reviewed = sub.add_parser("reviewed", help="reviewer: log one review batch in "
                                               f".pair/{REVIEW_LEDGER} (no message, no turn)")
    reviewed.add_argument("--base")
    reviewed.add_argument("--stdin", action="store_true", required=True)

    score = sub.add_parser("scorecard", help="how the reviewer performed: messages, STOPs, "
                                             "ledger findings, landed files never reviewed")
    score.add_argument("--base")

    init = sub.add_parser("init", help="create or refresh .pair/ for a task")
    init.add_argument("--base", required=True)
    init.add_argument("--writer", choices=KINDS, required=True)
    init.add_argument("--reviewer", choices=KINDS,
                      help="the reviewer kind, never the writer's except Claude (default: "
                           "OpenCode for a Claude writer, Claude for an OpenCode or "
                           "Antigravity writer)")
    init.add_argument("--provider", help="openai (default), google (the OpenCode role runs on "
                                         "Antigravity), claude (a Claude Code reviewer) or "
                                         "google-opencode; a re-init keeps the stored one")

    brief_cmd = sub.add_parser("brief", help="print the start brief for a role")
    brief_cmd.add_argument("--base")
    brief_cmd.add_argument("--role", choices=ROLES, required=True)
    brief_cmd.add_argument("--then", help="an instruction appended after the brief")
    brief_cmd.add_argument("--reopen", action="store_true", help="add the catch-up sentence")

    launch = sub.add_parser("launch", help="open the split and start the reviewer")
    launch.add_argument("--base")
    launch.add_argument("--session", required=True, help="agterm session id")
    launch.add_argument("--reopen", action="store_true",
                        help="add the catch-up sentence to the reviewer brief")
    launch.add_argument("--wait-seconds", type=float, default=30)
    launch.add_argument("--provider", help="the OpenCode provider: openai or google-opencode "
                                           "(default: the stored one)")

    restart = sub.add_parser("restart-reviewer",
                             help="kill a dead or stuck reviewer and start it again")
    restart.add_argument("--base")
    restart.add_argument("--check", action="store_true",
                         help="only print whether the reviewer is alive")
    restart.add_argument("--wait-seconds", type=float, default=30)

    thread = sub.add_parser("thread", help="one decision discussed with a reviewer subagent")
    thread_sub = thread.add_subparsers(dest="thread_cmd", required=True)
    t_open = thread_sub.add_parser("open", help="start a thread: reviewer child + first proposal")
    t_open.add_argument("--topic", required=True)
    t_open.add_argument("--files", required=True,
                        help="comma-separated paths from the worktree base; a dir ends with /")
    t_send = thread_sub.add_parser("send", help="send a message inside a thread")
    t_send.add_argument("--to", choices=ROLES, required=True)
    t_send.add_argument("--key", help="--to writer: the key from the thread brief")
    t_resume = thread_sub.add_parser("resume", help="discuss a thread again with its subagent")
    t_wait = thread_sub.add_parser("wait", help="block until the thread's reviewer replies")
    t_wait.add_argument("--timeout", type=float, default=0, help="seconds; 0 waits forever")
    t_close = thread_sub.add_parser("close", help="set the thread status")
    t_close.add_argument("--status", choices=THREAD_STATUSES[1:], required=True)
    for p in (t_open, t_send, t_resume, t_wait, t_close):
        p.add_argument("--base")
    for p in (t_send, t_resume, t_wait, t_close):
        p.add_argument("--id", required=True)
    for p in (t_open, t_send, t_resume):
        p.add_argument("--stdin", action="store_true", required=True)
    t_close.add_argument("--stdin", action="store_true", help="the decision, for agreed|disputed")

    threads = sub.add_parser("threads", help="list the threads and their status")
    threads.add_argument("--base")

    stage = sub.add_parser("stage", help="switch the task stage and restart the sessions on "
                                         "its models; PLAN to IMPL is one-way (only fresh "
                                         "--then reviews reopens the plan)")
    stage.add_argument("stage", choices=STAGES)
    stage.add_argument("--session-id", action="append", metavar="ROLE=ID",
                       help="the conversation to resume when none is recorded")

    fresh = sub.add_parser("fresh", help="restart the writer and the reviewer in new "
                                         "conversations on the same task")
    fresh.add_argument("--then", choices=tuple(FRESH_STAGES),
                       help="the first prompt and its stage: reviews (PLAN), impl or finish "
                            "(IMPL); reviews also reopens an approved plan; omitted: "
                            "the recorded stage and a status report")
    for p in (stage, fresh):
        p.add_argument("--foreground", action="store_true",
                       help="restart from this process (only from outside the task session)")
        p.add_argument("--wait-seconds", type=float, default=30)

    handoff = sub.add_parser("stage-handoff",
                             help="internal: the detached restart of stage and fresh")
    handoff.add_argument("--old", required=True, help="the agterm session to replace")
    handoff.add_argument("--wait-seconds", type=float, default=30)

    claude_args = sub.add_parser("claude-args", help="the claude flags of the task stage")
    claude_args.add_argument("--role", choices=ROLES, default="writer")
    claude_args.add_argument("--resume-id", help="the conversation of the role, given by the "
                                                 "session that runs the launcher")

    opencode_args = sub.add_parser("opencode-args",
                                   help="the opencode writer flags of the task stage")
    opencode_args.add_argument("--resume", action="store_true",
                               help="no session recorded: take the newest of the base")
    opencode_args.add_argument("--provider", help="the OpenCode provider: openai or "
                                                  "google-opencode (default: the stored one, "
                                                  "else openai); google runs on agy instead")

    opencode_run = sub.add_parser(
        "opencode-run", help="send the first prompt through the server, then open the "
                             "OpenCode terminal on the session with --session alone")
    opencode_run.add_argument("--session", required=True)
    opencode_run.add_argument("--prompt", help="the first prompt; `/name args` runs a command")

    agy_command = sub.add_parser("agy-command",
                                 help="the agy start line of the task stage: ensure-agy, the "
                                      "pair environment, the stage model, the first prompt")
    agy_command.add_argument("--role", choices=ROLES, default="writer")
    agy_command.add_argument("--resume-id", help="the conversation of the role, given by the "
                                                 "agy that runs the launcher")
    agy_command.add_argument("--prompt", help="the first prompt (default: wait for the user)")
    agy_command.add_argument("--system", help="the standing instructions, after the prompt")

    for p in (stage, fresh, handoff, claude_args, opencode_args, agy_command):
        p.add_argument("--base", required=True)
        p.add_argument("--single", action="store_true",
                       help="the record of a single session (.task-stage), even beside a pair")
    for p in (stage, fresh, claude_args, opencode_args, agy_command):
        p.add_argument("--launcher", help="the workspace new-task.sh, recorded for stage")
        p.add_argument("--branch", help="the task branch, with --launcher")
    return parser


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    if isinstance(getattr(args, "base", None), str):
        CALL_BASES.append(os.path.abspath(args.base))
    try:
        return COMMANDS[args.cmd](args)
    except PairError as exc:
        print(f"pair.py: {exc}", file=sys.stderr)
        return exc.code


if __name__ == "__main__":
    sys.exit(main())
