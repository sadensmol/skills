#!/usr/bin/env python3
"""The token budget of a task: the spend of each role, priced at API prices, and its record.

The limit and the display are in percent of the role's subscription plan week and its part of
the plan's price (subscription.py); the API price stays the unit the check counts in.

Design: docs/superpowers/specs/2026-12-19-task-token-budget-design.md. A role's spend comes
from its harness's own records: Claude Code transcripts, Antigravity transcripts and the
OpenCode server. <base>/.task-budget.json holds the budget of each role (writer and
reviewer in a pair, else single); <base>/.task-budget.cache.json holds how far each record
was read, so a check reads only what is new. <state>/task-budget/history.json holds the spend
of this machine's tasks, from which a new role's first budget is set (`seed` adds the task
worktrees that ran before the budget existed).

The harness hooks call `check` before every tool call (a role over its limit is refused with
the stop message) and `prompt` on every typed prompt (only a typed `task budget raise <n>%`
raises a limit). `task new` and `task status` call `show` for the budget line of each role.
"""

from __future__ import annotations

import argparse
import contextlib
import dataclasses
import fcntl
import json
import os
import re
import shlex
import signal
import sqlite3
import statistics
import subprocess
import sys
import threading
import time
import urllib.parse
from collections.abc import Callable, Iterable, Iterator, Mapping
from dataclasses import dataclass, fields
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import IO

SCRIPTS = Path(__file__).resolve().parent
sys.path.insert(0, str(SCRIPTS))
import pair  # noqa: E402
import subscription  # noqa: E402
from subscription import Plan  # noqa: E402

PRICES_FILE = SCRIPTS.parents[2] / "harness" / "model-prices.json"
RECORD_FILE = ".task-budget.json"
CACHE_FILE = ".task-budget.cache.json"
LOCK_FILE = ".task-budget.lock"
GIT_EXCLUDE = "/.task-budget*"
PER_MTOK = 1_000_000
SEEN_LINES = 200
OPENCODE_REFRESH_SECONDS = 20
OPENCODE_LIST_LIMIT = 200
KEEP_ERRORS = 5
INDEX_KEEP = 2000
# the first budget when the price table, or the model's default in it, cannot be read
FALLBACK_INITIAL_USD = 50
# the first budget is the PERCENTILE of past tasks' spend times HEADROOM, rounded up; with
# fewer than MIN_PAST_TASKS it is the model's shipped default_task_usd
PERCENTILE = 90
HEADROOM = 1.5
MIN_PAST_TASKS = 5
# a task counts as past once its history entry had no update for this long
PAST_TASK_AGE_SECONDS = 24 * 3600
HISTORY_WRITE_SECONDS = 60
HISTORY_FILE = "history.json"
SEED_ROLE = "seed:"
OPENCODE_SEED_LIMIT = 100_000
EPOCH = datetime(1970, 1, 1, tzinfo=UTC)
# the task base in a folder path: the deepest .worktrees/<branch>
TASK_BASE_RE = re.compile(r"^(.*/\.worktrees/[^/]+)")
TASK_BASE_IN_TEXT_RE = re.compile(r"(?:/[\w.@+-]+)*/\.worktrees/[\w.@+-]+")
# a model with no price is priced as the most expensive model of the provider its id names
PROVIDER_PREFIXES = (("claude-", "anthropic"), ("gpt-", "openai"), ("openai/", "openai"),
                     ("gemini-", "google"))
# a check slower than this allows the call: a broken check never blocks a session
DEADLINE_SECONDS = 2.0
# how long a check waits for another check of the same task to free the record
LOCK_WAIT_SECONDS = 1.0
LOCK_POLL_SECONDS = 0.02
# how long a cause command typed while stopped (task fresh, task switch --single) may run
PASS_SECONDS = 10 * 60
# `show` runs for the agent, not in a hook: it may wait for a check that holds the record
SHOW_LOCK_WAIT_SECONDS = 10
ROLE_ORDER = ("single", "writer", "reviewer")
# a raise is a percent of the first budget; the step recommended by the model's price tier
RAISE_STEPS = (25, 50, 100)
TIER_STEPS = {"high": 25, "mid": 50, "low": 100}
MAX_RAISE_PCT = 1000
# `task budget raise [writer|reviewer] <n>%`: a named pair role is raised from any session of the
# task the user types in (a stopped reviewer is raised from the main, writer session)
RAISE_RE = re.compile(r"^\s*/?task budget raise(?:\s+(writer|reviewer))?\s+(\d{1,4})\s*%\s*[:.!]?\s*$",
                      re.IGNORECASE)
CAUSE_RE = re.compile(r"^\s*/?task\s+(fresh|switch\s+--single)\b", re.IGNORECASE)
# a shell command that may raise a budget itself: the raise path, the budget module, the
# raise text, the budget files (also through a glob), the machine's state folder (named under
# its state parent, or by one of its files: the session index moves a session to another task),
# text typed into a terminal session that names the budget, or a prompt or a command posted to an
# OpenCode server (`opencode api`, curl): both reach the OpenCode prompt hook, the command route
# with the `agents` list of its payload. A text filter cannot be complete; it closes the ordinary
# ways only.
RAISE_PATH_RE = re.compile(
    r"-m\s*budget\b|\bimport\s+budget\b|\bfrom\s+budget\s+import\b"
    r"|(?:^|[\s/'\"=(;&|])budget\.py\b[^\n;|&]*\bprompt\b"
    r"|\.task-budge"
    r"|(?:state|XDG_STATE_HOME\}?)/+task-budget\b"
    r"|task-budget/+\.?(?:sessions|history|rates|plans|calibrate)\b"
    r"|\bagtermctl\b[^\n]*\b(?:type|paste|send)\b[^\n]*budget"
    r"|(?:\bopencode\s+api\b[^\n]*/+prompt(?:_async)?"
    r"|/session/+[^\s/]+/+(?:prompt(?:_async)?|command))(?![\w.-])",
    re.IGNORECASE)
# the raise text counts only outside quotes: a quoted one is data, such as a decision log line
# (retro 2026-12-27: a `printf` of "no reviewer budget raise" was refused)
RAISE_TEXT_RE = re.compile(r"budget\s+raise", re.IGNORECASE)
# a command that can hand text to a session or a server: there a quoted raise text counts too
SENDS_RE = re.compile(r"\b(?:agtermctl|opencode|curl|tmux|wget|nc)\b")
QUOTED_RE = re.compile(r"'[^']*'|\"(?:[^\"\\]|\\.)*\"")
# a glob that can match the budget files counts only in a command that can write: `ls .task-*`
# only reads (retro 2026-12-27: 4 refusals)
TASK_GLOB_RE = re.compile(r"\.task(?:-[\w-]*)?[*?\[]")
QUIET_REDIRECT_RE = re.compile(r"\d*>&\d+|\d*>\s*/dev/null")
WRITES_RE = re.compile(r">|\b(?:tee|mv|cp|rm|ln|dd|install|truncate|touch|chmod|perl|ruby|node|"
                       r"python3?|bash|sh|zsh|xargs|find)\b|\bsed\b[^;|&\n]*\s-i")
# the shell characters that chain, pipe, redirect or substitute outside quotes
SHELL_CHAINS = (";", "&", "|", ">", "`", "\n", "$(")
# the programs a cause command runs: the task scripts of this folder, run by path directly
# or as the script of an interpreter named bare, and the terminal, named bare
PASS_SCRIPTS = frozenset({"pair.py", "new-task.sh", "task-base.sh"})
# the scripts a workspace's own task skill may also hold (`task switch --single` runs its
# new-task.sh)
SKILL_SCRIPTS = frozenset({"new-task.sh", "task-base.sh"})
TERMINAL = "agtermctl"
INTERPRETERS = frozenset({"python3", "python", "bash", "sh"})
ENV_ASSIGNMENT_RE = re.compile(r"[A-Za-z_][A-Za-z0-9_]*=")
# the agtermctl subcommands a pass allows: they only show or select, and run nothing
TERMINAL_DISPLAY = frozenset({("tree",), ("notify",), ("session", "select"), ("session", "hud"),
                              ("session", "overlay")})
# the page forms of `session overlay open`; without one it runs a command
OVERLAY_PAGES = frozenset({"--html", "--url", "--image", "--markdown", "--text", "--pdf"})
# the shell tools of Claude Code, OpenCode and Antigravity, lower case
SHELL_TOOLS = frozenset({"bash", "shell", "run_command"})
# the read and skill tools a stopped role may use during a pass, lower case: Claude Code,
# OpenCode (`read`, `grep`, `glob`, `skill`: the read tools of its 2.5.1 registry, whose file
# changes go through `write`, `edit` or `patch`) and Antigravity
PASS_TOOLS = frozenset({"read", "grep", "glob", "skill", "ls", "toolsearch", "taskoutput",
                        "read_file"})
ALLOW = {"decision": "allow"}
ONLY_USER_RAISES = ("TASK BUDGET: only the user raises a budget, by typing `task budget raise "
                    "<n>%`. Never run the budget's raise path or change its files.")
RAISE_ELSEWHERE = ("TASK BUDGET: the raise was not applied. A raise counts only when the user "
                   "types it in the task's own session. Tell the user in one line.")


class BudgetError(Exception):
    """A budget record, cache or price table that cannot be read."""


class RecordLocked(BudgetError):
    """The budget record stayed locked by another check."""


@dataclass(slots=True)
class Usage:
    input: int = 0
    output: int = 0
    reasoning: int = 0
    cache_read: int = 0
    cache_write: int = 0
    cache_write_1h: int = 0

    def add(self, other: Usage) -> None:
        for f in fields(self):
            setattr(self, f.name, getattr(self, f.name) + getattr(other, f.name))

    def total(self) -> int:
        return sum(getattr(self, f.name) for f in fields(self))

    def usd(self, price: dict) -> float:
        """The API price of these tokens; reasoning is billed as output."""
        one_hour = price.get("cache_write_1h", price["cache_write"])
        return (self.input * price["input"]
                + (self.output + self.reasoning) * price["output"]
                + self.cache_read * price["cache_read"]
                + self.cache_write * price["cache_write"]
                + self.cache_write_1h * one_hour) / PER_MTOK

    def as_dict(self) -> dict[str, int]:
        return dataclasses.asdict(self)

    @classmethod
    def from_dict(cls, raw: Mapping[str, object]) -> Usage:
        return cls(**{f.name: int(raw.get(f.name) or 0) for f in fields(cls)})


def add_usage(totals: dict[str, Usage], more: Mapping[str, Usage]) -> None:
    for model, usage in more.items():
        totals.setdefault(model, Usage()).add(usage)


class Prices:
    """The USD per million tokens of each model (harness/model-prices.json)."""

    def __init__(self, models: dict) -> None:
        self.models = models

    @classmethod
    def load(cls, path: Path) -> Prices:
        try:
            table = json.loads(path.read_text(encoding="utf-8"))
        except (OSError, ValueError) as exc:
            raise BudgetError(f"cannot read the price table {path}: {exc}") from exc
        models = table.get("models") if isinstance(table, dict) else None
        if not isinstance(models, dict) or not any("output" in m for m in models.values()):
            raise BudgetError(f"the price table {path} prices no model")
        return cls(models)

    def _priced(self, name: str) -> tuple[str, dict] | None:
        """The model a name prices as, through its price_of chain; None on a dead end."""
        seen = set()
        while name in self.models and name not in seen:
            seen.add(name)
            entry = self.models[name]
            if "price_of" not in entry:
                return name, entry
            name = entry["price_of"]
        return None

    def price_for(self, model: str) -> tuple[dict, str | None]:
        """The price of a model, with its priced model id under "id", and a note when the
        model has no price of its own and is priced as its provider's (or the table's) most
        expensive model."""
        short = model.partition("/")[2] or model
        bare = re.sub(r"#.*$", "", short).replace("[1m]", "")
        for name in (model, short, bare):
            found = self._priced(name)
            if found:
                return {**found[1], "id": found[0]}, None
        provider = next((p for prefix, p in PROVIDER_PREFIXES
                         for name in (model, bare) if name.startswith(prefix)), None)
        priced = {k: v for k, v in self.models.items() if "output" in v}
        pool = {k: v for k, v in priced.items() if v.get("provider") == provider} or priced
        name = max(pool, key=lambda k: pool[k]["output"])
        return {**pool[name], "id": name}, f"no price for {model}: priced as {name}"


def parse_time(value: object) -> datetime | None:
    if not isinstance(value, str):
        return None
    try:
        parsed = datetime.fromisoformat(value)
    except ValueError:
        return None
    return parsed if parsed.tzinfo else parsed.replace(tzinfo=UTC)


def before(value: object, since: datetime) -> bool:
    """A record with no readable time counts: an over-count never lets a task run on."""
    when = parse_time(value)
    return when is not None and when < since


# (id, model, usage) of one counted record line, or None for a line that is no spend
Step = tuple[object, str, Usage] | None


def claude_step(line: dict, since: datetime) -> Step:
    message = line.get("message")
    if line.get("type") != "assistant" or not isinstance(message, dict):
        return None
    usage = message.get("usage")
    if not isinstance(usage, dict) or before(line.get("timestamp"), since):
        return None
    created = usage.get("cache_creation")
    one_hour = (int(created.get("ephemeral_1h_input_tokens") or 0)
                if isinstance(created, dict) else 0)
    written = int(usage.get("cache_creation_input_tokens") or 0)
    return message.get("id"), str(message.get("model") or ""), Usage(
        input=int(usage.get("input_tokens") or 0), output=int(usage.get("output_tokens") or 0),
        cache_read=int(usage.get("cache_read_input_tokens") or 0),
        cache_write=max(written - one_hour, 0), cache_write_1h=one_hour)


def agy_step(line: dict, since: datetime) -> Step:
    if line.get("type") != pair.AGY_MODEL_STEP or before(line.get("created_at"), since):
        return None
    # the transcript does not say whether input_tokens holds the cached part: it is priced
    # in full, which can only over-count
    return line.get("step_index"), str(line.get("model") or ""), Usage(
        input=int(line.get("input_tokens") or 0), output=int(line.get("output_tokens") or 0),
        cache_read=int(line.get("cache_read_tokens") or 0))


@dataclass(frozen=True, slots=True)
class Transcript:
    """A JSONL record file of one harness: `mark` is in every line that can hold spend,
    `step` reads one line."""

    mark: bytes
    step: Callable[[dict, datetime], Step]

    def usage(self, path: Path, since: datetime, cache: dict) -> dict[str, Usage]:
        """The spend of one file since `since`, reading only the bytes past the cached
        offset. A file that shrank, or a new start, is read again from 0."""
        key = str(path)
        entry = cache.get(key)
        try:
            size = path.stat().st_size
        except FileNotFoundError:
            return {}
        if (not isinstance(entry, dict) or entry.get("since") != since.isoformat()
                or size < entry.get("offset", 0)):
            entry = {"since": since.isoformat(), "offset": 0, "seen": [], "usage": {}}
        totals = {model: Usage.from_dict(raw) for model, raw in entry["usage"].items()}
        seen = list(entry["seen"])
        with path.open("rb") as f:
            f.seek(entry["offset"])
            data = f.read()
        # a line still being written is read by the next check
        end = data.rfind(b"\n") + 1
        for raw in data[:end].splitlines():
            if self.mark not in raw:
                continue
            try:
                line = json.loads(raw)
            except ValueError:
                continue
            found = self.step(line, since) if isinstance(line, dict) else None
            if found is None:
                continue
            ident, model, usage = found
            if ident is not None:
                # one Claude message is written on several lines with the same usage
                if ident in seen:
                    continue
                seen.append(ident)
            totals.setdefault(model, Usage()).add(usage)
        cache[key] = {"since": since.isoformat(), "offset": entry["offset"] + end,
                      "seen": seen[-SEEN_LINES:],
                      "usage": {model: usage.as_dict() for model, usage in totals.items()}}
        return totals


CLAUDE_TRANSCRIPT = Transcript(b'"usage"', claude_step)
AGY_TRANSCRIPT = Transcript(pair.AGY_MODEL_STEP.encode(), agy_step)


def claude_projects() -> Path:
    return Path(os.environ.get("CLAUDE_CONFIG_DIR") or Path.home() / ".claude") / "projects"


def claude_usage(session: str, since: datetime, cache: dict) -> dict[str, Usage]:
    """Model → spend of a Claude Code session and its subagents. `cache` is the `files` map
    of the cache file."""
    if not pair.SESSION_ID_RE.fullmatch(session):
        return {}
    root = claude_projects()
    totals: dict[str, Usage] = {}
    for path in [*root.glob(f"*/{session}.jsonl"),
                 *root.glob(f"*/{session}/subagents/agent-*.jsonl")]:
        add_usage(totals, CLAUDE_TRANSCRIPT.usage(path, since, cache))
    return totals


def agy_usage(conversation: str, since: datetime, cache: dict) -> dict[str, Usage]:
    """Model → spend of an Antigravity conversation. `cache` is the `files` map of the cache
    file."""
    if not pair.SESSION_ID_RE.fullmatch(conversation):
        return {}
    path = (pair.agy_data_dir() / "brain" / conversation / ".system_generated" / "logs"
            / "transcript_full.jsonl")
    return AGY_TRANSCRIPT.usage(path, since, cache)


def opencode_api() -> pair.OpenCodeApi:
    """The OpenCode server through `opencode api`, which sends the server's password. The
    direct PAIR_OPENCODE_URL route sends none, so a real server refuses it and the check
    would allow a role over its budget."""
    return pair.OpenCodeApi(url="")


def opencode_sessions(roots: list[str], api: pair.OpenCodeApi) -> dict[str, dict]:
    """The sessions whose parentID chain reaches one of the roots, roots included."""
    found: dict[str, dict] = {}
    directories = set()
    for root in roots:
        try:
            info = api.request("GET", f"/api/session/{urllib.parse.quote(root, safe='')}")
        except pair.OpenCodeNotFound:
            continue
        if isinstance(info, dict) and info.get("id"):
            found[info["id"]] = info
            directory = (info.get("location") or {}).get("directory")
            if directory:
                directories.add(directory)
    for directory in sorted(directories):
        query = urllib.parse.urlencode({"directory": directory, "limit": OPENCODE_LIST_LIMIT})
        listed = api.request("GET", f"/api/session?{query}")
        for info in listed if isinstance(listed, list) else []:
            if isinstance(info, dict) and info.get("id"):
                found.setdefault(info["id"], info)
    kept = {}
    for sid, info in found.items():
        current, walked = sid, set()
        while current and current not in walked:
            if current in roots:
                kept[sid] = info
                break
            walked.add(current)
            current = (found.get(current) or {}).get("parentID")
    return kept


def opencode_session_usage(info: dict) -> tuple[str, Usage]:
    tokens = info.get("tokens") or {}
    cached = tokens.get("cache") or {}
    model = info.get("model") or {}
    name = model.get("id") or ""
    if model.get("providerID"):
        name = f"{model['providerID']}/{name}"
    return name, Usage(input=int(tokens.get("input") or 0), output=int(tokens.get("output") or 0),
                       reasoning=int(tokens.get("reasoning") or 0),
                       cache_read=int(cached.get("read") or 0),
                       cache_write=int(cached.get("write") or 0))


def opencode_usage(roots: list[str], api: pair.OpenCodeApi, cache: dict, now: float, *,
                   since: datetime | None = None) -> dict[str, Usage]:
    """Model → spend of OpenCode sessions and their children, read from the server at most
    every OPENCODE_REFRESH_SECONDS. `cache` is the role's entry of the cache file's
    `opencode` map. A session the server no longer has keeps its last spend. With `since`, a
    session created before it counts only the tokens it adds after it was first seen."""
    if cache.get("at") is not None and now - cache["at"] < OPENCODE_REFRESH_SECONDS:
        return {model: Usage.from_dict(raw) for model, raw in cache.get("usage", {}).items()}
    # a failed read is retried after the same wait, not on every tool call
    cache["at"] = now
    try:
        found = opencode_sessions(roots, api)
    except (pair.PairError, ValueError) as exc:
        # ValueError: a reply that is not JSON
        raise BudgetError(f"cannot read the OpenCode sessions: {exc}") from exc
    known = cache.setdefault("sessions", {})
    for sid, info in found.items():
        model, usage = opencode_session_usage(info)
        entry = known.get(sid) or {}
        start = entry.get("base")
        created_ms = (info.get("time") or {}).get("created")
        if (start is None and sid not in known and since is not None
                and isinstance(created_ms, (int, float))
                and created_ms / 1000 < since.timestamp()):
            start = usage.as_dict()
        known[sid] = {"model": model, "usage": usage.as_dict(),
                      **({"base": start} if start is not None else {})}
    totals: dict[str, Usage] = {}
    for entry in known.values():
        usage = Usage.from_dict(entry["usage"])
        start = Usage.from_dict(entry.get("base") or {})
        counted = Usage(**{f.name: max(getattr(usage, f.name) - getattr(start, f.name), 0)
                           for f in fields(Usage)})
        totals.setdefault(entry["model"], Usage()).add(counted)
    cache["usage"] = {model: usage.as_dict() for model, usage in totals.items()}
    return totals


CODEX_HOME_ENV = "CODEX_HOME"
CALIBRATE_LOCK = ".calibrate.lock"
CALIBRATE_STAMP = ".calibrate.started"
CALIBRATE_FILES = "calibrate-files.json"
# a check starts at most one background calibrate in this time
CALIBRATE_RESPAWN_SECONDS = 5 * 60
# BUDGET_CALIBRATE=off keeps a check from starting a background calibrate (the tests)
CALIBRATE_ENV = "BUDGET_CALIBRATE"


def provider_of(model: str, prices: Prices) -> str:
    return str(prices.price_for(model)[0].get("provider") or "")


def minus(usage: Usage, start: Usage) -> Usage:
    return Usage(**{f.name: max(getattr(usage, f.name) - getattr(start, f.name), 0)
                    for f in fields(Usage)})


def changed_since(paths: Iterable[Path], since: datetime) -> list[Path]:
    """The files written at or after `since`: an older file holds no spend of the window."""
    floor = since.timestamp()
    found = []
    for path in paths:
        try:
            if path.stat().st_mtime >= floor:
                found.append(path)
        except OSError:
            continue
    return found


def opencode_store() -> Path:
    data = os.environ.get("XDG_DATA_HOME") or Path.home() / ".local" / "share"
    return Path(data) / "opencode" / "opencode.db"


# the assistant messages of the OpenCode store: OpenCode 2 (`session_message`) and the
# messages an OpenCode 1 store kept (`message`)
OPENCODE_MESSAGE_QUERIES = {
    "session_message": "SELECT json_extract(data, '$.model.providerID'), "
                       "json_extract(data, '$.model.id'), json_extract(data, '$.tokens') "
                       "FROM session_message WHERE type = 'assistant' AND time_created >= ?",
    "message": "SELECT json_extract(data, '$.providerID'), json_extract(data, '$.modelID'), "
               "json_extract(data, '$.tokens') FROM message WHERE time_created >= ? "
               "AND json_extract(data, '$.role') = 'assistant'"}


def opencode_week_usage(since: datetime) -> dict[str, Usage]:
    """Model → spend of every OpenCode assistant message since `since`, read-only from its
    store."""
    path = opencode_store()
    if not path.is_file():
        return {}
    rows = []
    try:
        con = sqlite3.connect(f"file:{path}?mode=ro", uri=True, timeout=1)
        try:
            tables = {row[0] for row in con.execute(
                "SELECT name FROM sqlite_master WHERE type = 'table'")}
            for table, query in OPENCODE_MESSAGE_QUERIES.items():
                if table in tables:
                    rows += con.execute(query, (int(since.timestamp() * 1000),)).fetchall()
        finally:
            con.close()
    except sqlite3.Error as exc:
        raise BudgetError(f"cannot read the OpenCode store: {exc}") from exc
    totals: dict[str, Usage] = {}
    for provider, model, raw in rows:
        try:
            tokens = json.loads(raw) if isinstance(raw, str) else {}
        except ValueError:
            continue
        if not isinstance(tokens, dict):
            continue
        cached = tokens.get("cache") if isinstance(tokens.get("cache"), dict) else {}
        name = f"{provider}/{model}" if provider else str(model or "")
        totals.setdefault(name, Usage()).add(Usage(
            input=int(tokens.get("input") or 0), output=int(tokens.get("output") or 0),
            reasoning=int(tokens.get("reasoning") or 0), cache_read=int(cached.get("read") or 0),
            cache_write=int(cached.get("write") or 0)))
    return totals


def codex_sessions() -> Path:
    return Path(os.environ.get(CODEX_HOME_ENV) or Path.home() / ".codex") / "sessions"


def codex_tokens(total: Mapping[str, object]) -> Usage:
    """A Codex token count; its input holds the cached part, its output the reasoning."""
    cached = int(total.get("cached_input_tokens") or 0)  # type: ignore[call-overload]
    return Usage(input=max(int(total.get("input_tokens") or 0) - cached, 0),  # type: ignore[call-overload]
                 output=int(total.get("output_tokens") or 0),  # type: ignore[call-overload]
                 cache_read=cached)


def codex_week_usage(since: datetime) -> dict[str, Usage]:
    """Model → spend of the Codex sessions since `since`: per session file, its last
    cumulative token count minus the last one before `since`."""
    totals: dict[str, Usage] = {}
    for path in changed_since(codex_sessions().glob("*/*/*/*.jsonl"), since):
        model, start, end = "", Usage(), None
        try:
            text = path.read_text(encoding="utf-8", errors="replace")
        except OSError:
            continue
        for raw in text.splitlines():
            if '"turn_context"' not in raw and '"token_count"' not in raw:
                continue
            try:
                line = json.loads(raw)
            except ValueError:
                continue
            payload = line.get("payload") if isinstance(line, dict) else None
            if not isinstance(payload, dict):
                continue
            if line.get("type") == "turn_context":
                model = str(payload.get("model") or model)
                continue
            info = payload.get("info")
            total = info.get("total_token_usage") if isinstance(info, dict) else None
            if payload.get("type") != "token_count" or not isinstance(total, dict):
                continue
            if before(line.get("timestamp"), since):
                start = codex_tokens(total)
            else:
                end = codex_tokens(total)
        if end is not None:
            totals.setdefault(model, Usage()).add(minus(end, start))
    return totals


def week_spend(provider: str, since: datetime, files: dict, prices: Prices) -> float:
    """The API price of this machine's spend on a provider since `since`: Claude Code
    transcripts for anthropic; OpenCode and Codex for openai; Antigravity and OpenCode for
    google. `files` is the read-offset cache of the transcripts."""
    totals: dict[str, Usage] = {}
    if provider == "anthropic":
        root = claude_projects()
        for path in changed_since([*root.glob("*/*.jsonl"),
                                   *root.glob("*/*/subagents/agent-*.jsonl")], since):
            add_usage(totals, CLAUDE_TRANSCRIPT.usage(path, since, files))
    if provider == "google":
        brain = pair.agy_data_dir() / "brain"
        for path in changed_since(brain.glob("*/.system_generated/logs/transcript_full.jsonl"),
                                  since):
            add_usage(totals, AGY_TRANSCRIPT.usage(path, since, files))
    if provider in ("openai", "google"):
        add_usage(totals, opencode_week_usage(since))
    if provider == "openai":
        add_usage(totals, codex_week_usage(since))
    return sum(usage.usd(prices.price_for(model)[0]) for model, usage in totals.items()
               if usage.total() and provider_of(model, prices) == provider)


def load_json_dict(path: Path) -> dict:
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return {}
    return data if isinstance(data, dict) else {}


def calibrate(providers: Iterable[str], now: datetime) -> dict:
    """Record each provider's weekly rate: this machine's API-priced spend since its window
    opened, divided by the percent the plan reports used. Below MIN_USED_PCT, or on an
    error, the last rate stands. Returns the rates file's content."""
    state = state_dir()
    state.mkdir(parents=True, exist_ok=True)
    with (state / CALIBRATE_LOCK).open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        rates = subscription.load_rates(state)
        files = load_json_dict(state / CALIBRATE_FILES)
        prices = Prices.load(PRICES_FILE)
        for provider in providers:
            known = rates["providers"].get(provider) or {}
            try:
                window = subscription.read_window(provider)
                api = week_spend(provider, window.opened, files, prices)
            except (subscription.PlanError, BudgetError, OSError) as exc:
                rates["providers"][provider] = {**known, "at": iso(now), "error": str(exc)}
                continue
            entry: dict[str, object] = {"api_usd": round(api, 4),
                                        "used_pct": round(window.used_pct, 2),
                                        "window_opened": iso(window.opened), "at": iso(now)}
            if window.used_pct >= subscription.MIN_USED_PCT and api > 0:
                entry["usd_per_pct"] = round(api / window.used_pct, 6)
            elif known.get("usd_per_pct"):
                entry["usd_per_pct"] = known["usd_per_pct"]
            rates["providers"][provider] = entry
        subscription.save_rates(state, rates)
        tmp = state / f"{CALIBRATE_FILES}.{os.getpid()}.tmp"
        tmp.write_text(json.dumps(files) + "\n", encoding="utf-8")
        tmp.replace(state / CALIBRATE_FILES)
    return rates


def calibrate_later(provider: str, rates: Mapping[str, object], now: datetime) -> None:
    """Start a background calibrate of a stale rate, at most once per
    CALIBRATE_RESPAWN_SECONDS on this machine. A check never waits for it."""
    if (os.environ.get(CALIBRATE_ENV) == "off" or provider not in subscription.PROVIDERS
            or not subscription.is_stale(rates, provider, now)):
        return
    stamp = state_dir() / CALIBRATE_STAMP
    try:
        if time.time() - stamp.stat().st_mtime < CALIBRATE_RESPAWN_SECONDS:
            return
    except FileNotFoundError:
        pass
    stamp.parent.mkdir(parents=True, exist_ok=True)
    stamp.touch()
    subprocess.Popen([sys.executable, str(SCRIPTS / "budget.py"), "calibrate", "--provider",
                      provider], stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                     stderr=subprocess.DEVNULL, start_new_session=True)


def role_provider(role: Mapping[str, object], prices: Prices) -> str:
    return str(role.get("provider") or provider_of(str(role.get("model") or ""), prices))


def role_plan(role: Mapping[str, object], prices: Prices, plans: Mapping[str, float],
              rates: Mapping[str, object]) -> Plan | str:
    """The plan a role spends, or why it cannot be shown in plan terms."""
    return subscription.plan_for(role_provider(role, prices), plans, rates)


def sync_week_pct(role: dict, plan: Plan) -> None:
    """Give a role with only API-dollar limits its limits in percent of the week, at the
    plan's rate now; from then on the percent is the limit. A default (no estimate, no
    raise) is at most MAX_ESTIMATE_WEEK_PCT: one task never takes the plan's week."""
    cap = subscription.MAX_ESTIMATE_WEEK_PCT
    if not isinstance(role.get("limit_week_pct"), (int, float)):
        initial = min(subscription.round_pct(plan.pct(float(role["initial_usd"]))), cap)
        raised = max(float(role["limit_usd"]) - float(role["initial_usd"]), 0)
        role["initial_week_pct"] = initial
        role["limit_week_pct"] = (initial + subscription.round_pct(plan.pct(raised))
                                  if raised else initial)
    elif not role.get("estimate") and not role.get("raises") and role["limit_week_pct"] > cap:
        role["initial_week_pct"] = role["limit_week_pct"] = cap


def week_limit(role: Mapping[str, object], plan: Plan | str) -> float | None:
    limit = role.get("limit_week_pct")
    return float(limit) if isinstance(plan, Plan) and isinstance(limit, (int, float)) else None


def limit_api_usd(role: Mapping[str, object], plan: Plan | str) -> float:
    """The API-dollar limit a check compares the spend with: the week percent at the plan's
    rate now, else the role's recorded dollars."""
    pct = week_limit(role, plan)
    return plan.api_usd(pct) if isinstance(plan, Plan) and pct is not None \
        else float(role["limit_usd"])  # type: ignore[arg-type]


def plans_and_rates() -> tuple[dict[str, float], dict]:
    return subscription.load_plans(state_dir()), subscription.load_rates(state_dir())


def load_cache(base: Path) -> dict:
    """The read state of a task's records: `files` (path → offset, seen ids, spend),
    `opencode` (role → last read, spend) and the last `errors`. A broken file starts over."""
    try:
        cache = json.loads((base / CACHE_FILE).read_text(encoding="utf-8"))
    except (OSError, ValueError):
        cache = {}
    if not isinstance(cache, dict):
        cache = {}
    for key, empty in (("files", {}), ("opencode", {}), ("errors", [])):
        if not isinstance(cache.get(key), type(empty)):
            cache[key] = empty
    return cache


def save_cache(base: Path, cache: dict) -> None:
    path = base / CACHE_FILE
    created = not path.exists()
    # a check that failed records its error without the record lock: its own temp file
    tmp = path.with_name(f"{CACHE_FILE}.{os.getpid()}.tmp")
    tmp.write_text(json.dumps(cache) + "\n", encoding="utf-8")
    tmp.replace(path)
    if created:
        pair.exclude_from_git(base, GIT_EXCLUDE)


def add_error(cache: dict, error: str, at: datetime) -> None:
    cache["errors"] = [*cache.get("errors", []), {"at": iso(at), "error": error}][-KEEP_ERRORS:]


def iso(when: datetime) -> str:
    return when.astimezone(UTC).strftime("%Y-%m-%dT%H:%M:%SZ")


def find_base(cwd: str) -> Path | None:
    """The task worktree base of a folder: the folder whose parent is named .worktrees."""
    if not cwd:
        return None
    path = Path(cwd).resolve()
    for candidate in (path, *path.parents):
        if candidate.parent.name == ".worktrees":
            return candidate
    return None


def state_dir() -> Path:
    state = os.environ.get("XDG_STATE_HOME") or Path.home() / ".local" / "state"
    return Path(state) / "task-budget"


def index_file() -> Path:
    return state_dir() / "sessions.json"


def read_index() -> dict:
    try:
        index = json.loads(index_file().read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return {}
    return index if isinstance(index, dict) else {}


def index_session(session: str, base: Path) -> None:
    """Record the task of a session on this machine, so the session is still checked after
    it leaves the worktree. The oldest entries go past INDEX_KEEP."""
    root = state_dir()
    root.mkdir(parents=True, exist_ok=True)
    with (root / ".sessions.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        index = read_index()
        index.pop(session, None)
        index[session] = str(base)
        kept = dict(list(index.items())[-INDEX_KEEP:])
        tmp = index_file().with_name("sessions.json.tmp")
        tmp.write_text(json.dumps(kept) + "\n", encoding="utf-8")
        tmp.replace(index_file())


def launcher_recorded(base: Path, session: str) -> bool:
    """A task launcher started the session: the pair config, an agy session file or a thread
    of the pair records it, or .task-stage for a single session."""
    if pair_role(base, session):
        return True
    try:
        stage = pair.single_record(base)
    except (pair.PairError, OSError):
        stage = {}
    profile = stage.get("opencode_profile")
    recorded = (stage.get("claude_session"), stage.get("opencode_session"),
                profile.get("session") if isinstance(profile, dict) else None,
                pair.read_agy_session(pair.agy_session_file(base, "single", False)))
    return session in recorded


def base_for(cwd: str, session: str, parent: str | None = None,
             start_cwd: str | None = None) -> Path | None:
    """The task a session belongs to, or None. A session belongs to a task when it started
    inside its base (`start_cwd`: the folder the harness started it in) or a task launcher
    recorded it (then the base of its folder). The machine index holds the task of every
    session that belonged to one, so a session keeps its task when it moves to another
    worktree and cannot start a fresh budget there. Any other session is not checked,
    wherever its folder is."""
    index = read_index()
    for sid in (session, parent):
        known = index.get(sid) if sid else None
        # an entry the agent forged to point outside a task is not a task
        if isinstance(known, str) and Path(known).is_dir() \
                and find_base(known) == Path(known).resolve():
            return Path(known)
    started = find_base(start_cwd or "")
    if started is not None:
        return started
    here = find_base(cwd)
    if here is not None and any(launcher_recorded(here, sid) for sid in (session, parent) if sid):
        return here
    return None


def round_up(usd: float) -> int:
    """The next round number at or above usd: 1, 2, 3 or 5 times a power of ten."""
    step = 1
    while True:
        for factor in (1, 2, 3, 5):
            if factor * step >= usd:
                return factor * step
        step *= 10


def headroom_usd(spent: list[float]) -> int:
    """The PERCENTILE of the spend of past tasks times HEADROOM, rounded up."""
    return round_up(percentile_usd(spent) * HEADROOM)


def initial_usd(harness: str, model: str, prices: Prices, history: list[dict]) -> int:
    """The first budget of a role: from the past tasks of the same harness and API model
    (history holds past tasks only), else the model's shipped default. Raises BudgetError
    when the table has no default for the model."""
    priced, _note = prices.price_for(model)
    spent = [float(entry["spent_usd"]) for entry in history
             if entry.get("harness") == harness
             and isinstance(entry.get("spent_usd"), (int, float))
             and prices.price_for(str(entry.get("model") or ""))[0]["id"] == priced["id"]]
    if len(spent) >= MIN_PAST_TASKS:
        return headroom_usd(spent)
    default = priced.get("default_task_usd")
    if not isinstance(default, (int, float)) or default <= 0:
        raise BudgetError(f"the price table has no default_task_usd for {priced['id']}")
    return int(default)


def history_file() -> Path:
    return state_dir() / HISTORY_FILE


def load_history() -> dict:
    """The spend of this machine's tasks: {"<base>#<started>": {"<role>": {"harness",
    "model", "spent_usd", "updated"}}}. A broken file reads as empty."""
    try:
        history = json.loads(history_file().read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return {}
    return history if isinstance(history, dict) else {}


def update_history(change: Callable[[dict], bool]) -> None:
    """Apply `change` to the history under the machine's history lock; write it when
    `change` returns True."""
    root = state_dir()
    root.mkdir(parents=True, exist_ok=True)
    with (root / ".history.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        history = load_history()
        if not change(history):
            return
        tmp = history_file().with_name(HISTORY_FILE + ".tmp")
        tmp.write_text(json.dumps(history, indent=1) + "\n", encoding="utf-8")
        tmp.replace(history_file())


def task_key(base: Path, rec: Record) -> str:
    """The history key of a task: its base and the start of its first role."""
    started = min((role.get("started") or "" for role in rec.roles.values()), default="")
    return f"{base}#{started}"


def record_history(base: Path, rec: Record, spent: Mapping[str, float], now: datetime) -> None:
    """Upsert the spend of each role of a task, at most once every HISTORY_WRITE_SECONDS."""
    key = task_key(base, rec)
    stamp = iso(now)

    def change(history: dict) -> bool:
        task = history.get(key)
        if not isinstance(task, dict):
            task = history[key] = {}
        last = [parse_time(entry.get("updated")) for entry in task.values()
                if isinstance(entry, dict)]
        if last and all(when is not None
                        and (now - when).total_seconds() < HISTORY_WRITE_SECONDS
                        for when in last) and set(spent) <= set(task):
            return False
        for name, usd in spent.items():
            role = rec.roles.get(name) or {}
            task[name] = {"harness": role.get("harness", ""), "model": role.get("model", ""),
                          "spent_usd": round(usd, 4), "updated": stamp}
        return True

    update_history(change)


def task_base_of_key(key: str) -> str:
    return key.rpartition("#")[0]


def checked_bases(history: Mapping[str, object]) -> set[str]:
    """The tasks a check recorded; their seeded entries are not counted again."""
    return {task_base_of_key(key) for key, task in history.items() if isinstance(task, dict)
            and any(not name.startswith(SEED_ROLE) for name in task)}


def past_tasks(history: Mapping[str, object], now: datetime) -> list[dict]:
    """The role entries of tasks with no update for PAST_TASK_AGE_SECONDS. A task the check
    recorded counts once, without the entries `seed` found for the same base."""
    checked = checked_bases(history)
    past = []
    for key, task in history.items():
        if not isinstance(task, dict):
            continue
        for name, entry in task.items():
            if not isinstance(entry, dict):
                continue
            if name.startswith(SEED_ROLE) and task_base_of_key(key) in checked:
                continue
            when = parse_time(entry.get("updated"))
            if when is not None and (now - when).total_seconds() >= PAST_TASK_AGE_SECONDS:
                past.append(entry)
    return past


def pair_kind(base: Path, role: str) -> str | None:
    """The harness .pair/config.json records for a pair role."""
    if role not in pair.ROLES or not (pair.pair_dir(base) / "config.json").is_file():
        return None
    try:
        kind = pair.load_config(base)["roles"][role]["kind"]
    except (OSError, ValueError, KeyError, TypeError):
        return None
    return kind if kind in pair.KINDS else None


def new_role(base: Path, role: str, harness: str) -> dict:
    """A role's budget from now. A pair role runs the harness of the pair config. When its
    model cannot be read, the model is "" (priced as the table's most expensive model); when
    the price table or the model's default cannot be read, the first budget is
    FALLBACK_INITIAL_USD: never an unlimited role."""
    harness = pair_kind(base, role) or harness
    now = datetime.now(tz=UTC)
    try:
        model = pair.role_model(base, role, harness)
    except (pair.PairError, OSError, ValueError, KeyError) as exc:
        print(f"budget.py: the {role} budget uses the most expensive price: {exc}",
              file=sys.stderr)
        model = ""
    provider = ""
    try:
        prices = Prices.load(PRICES_FILE)
        provider = provider_of(model, prices)
        first = initial_usd(harness, model, prices, past_tasks(load_history(), now))
    except BudgetError as exc:
        print(f"budget.py: the {role} budget is ${FALLBACK_INITIAL_USD}: {exc}",
              file=sys.stderr)
        first = FALLBACK_INITIAL_USD
    return {"started": iso(now), "harness": harness, "model": model, "provider": provider,
            "sessions": [], "initial_usd": first, "limit_usd": first, "raises": [],
            "stopped": None, "pass": None}


def take_lock(lock: IO[str], wait: float | None) -> None:
    if wait is None:
        fcntl.flock(lock, fcntl.LOCK_EX)
        return
    give_up = time.monotonic() + wait
    while True:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            return
        except BlockingIOError:
            if time.monotonic() >= give_up:
                raise RecordLocked(f"the budget record is locked by another check for {wait} s") \
                    from None
            time.sleep(LOCK_POLL_SECONDS)


class Record:
    """The budget record of a task, <base>/.task-budget.json.

    `load` takes an exclusive lock on <base>/.task-budget.lock and holds it until `close`
    (or the end of a `with` block, or the process), so two checks never lose each other's
    change. A pair config beside a `single` role and no `writer` turns `single` into
    `writer`, with its spend, limit and raises.
    """

    def __init__(self, base: Path, data: dict, lock: IO[str]) -> None:
        self.base = base
        self.data = data
        self._lock: IO[str] | None = lock

    @classmethod
    def load(cls, base: Path, wait: float | None = None) -> Record:
        """With `wait`, a lock still held by another check after `wait` seconds raises
        BudgetError instead of waiting on."""
        created = not (base / LOCK_FILE).exists()
        lock = (base / LOCK_FILE).open("a")
        try:
            if created:
                pair.exclude_from_git(base, GIT_EXCLUDE)
            take_lock(lock, wait)
        except BaseException:
            lock.close()
            raise
        try:
            data = json.loads((base / RECORD_FILE).read_text(encoding="utf-8"))
        except FileNotFoundError:
            data = {"version": 1, "roles": {}}
        except (OSError, ValueError) as exc:
            lock.close()
            raise BudgetError(f"cannot read {base / RECORD_FILE}: {exc}") from exc
        if not isinstance(data, dict) or not isinstance(data.get("roles"), dict):
            lock.close()
            raise BudgetError(f"{base / RECORD_FILE} has no roles")
        rec = cls(base, data, lock)
        roles = rec.roles
        if (pair.pair_dir(base) / "config.json").is_file() and "single" in roles \
                and "writer" not in roles:
            roles["writer"] = roles.pop("single")
        return rec

    @property
    def roles(self) -> dict:
        return self.data["roles"]

    def save(self) -> None:
        # load already kept /.task-budget* out of git when it created the lock
        path = self.base / RECORD_FILE
        tmp = path.with_name(RECORD_FILE + ".tmp")
        tmp.write_text(json.dumps(self.data, indent=2) + "\n", encoding="utf-8")
        tmp.replace(path)

    def close(self) -> None:
        if self._lock is not None:
            self._lock.close()
            self._lock = None

    def __enter__(self) -> Record:
        return self

    def __exit__(self, *exc: object) -> None:
        self.close()


def pair_role(base: Path, session: str) -> str | None:
    """The pair role .pair/config.json, the agy session files or a thread record a session
    under."""
    if not (pair.pair_dir(base) / "config.json").is_file():
        return None
    try:
        cfg = pair.load_config(base)
    except (OSError, ValueError):
        return None
    for role, recorded in (cfg.get("claude_session") or {}).items():
        if recorded == session and role in pair.ROLES:
            return role
    kinds = {role: (cfg.get("roles") or {}).get(role, {}).get("kind") for role in pair.ROLES}
    if (cfg.get("opencode") or {}).get("session") == session:
        # the OpenCode session of the pair: the reviewer's, or the writer's when only the
        # writer runs OpenCode
        return "writer" if kinds["reviewer"] != "opencode" and kinds["writer"] == "opencode" \
            else "reviewer"
    if cfg.get("opencode_session") == session:
        return "writer"
    for role in pair.ROLES:
        if pair.read_agy_session(pair.agy_session_file(base, role, True)) == session:
            return role
    try:
        threads = pair.all_threads(base)
    except (OSError, ValueError):
        threads = []
    if any(meta.get("reviewer_session") == session for _path, meta in threads):
        return "reviewer"
    return None


def session_harness(role: dict, session: str) -> str:
    """The harness a session of a role ran in; a record from before `session_harness`
    knows only the role's."""
    return (role.get("session_harness") or {}).get(session) or role["harness"]


def known_role(base: Path, rec: Record, session: str) -> str | None:
    for name, role in rec.roles.items():
        if session in role.get("sessions", []):
            return name
    return pair_role(base, session)


def resolve_role(base: Path, rec: Record, harness: str, session: str, parent: str | None) -> str:
    """The role of a session: a recorded one, the pair's, its parent's, else `writer` in a
    pair (a single session beside a pair spends the writer's budget) and `single` alone.
    A role is created on its first session; a new session id joins the role and the machine
    index; `session_harness` keeps the harness of each id. The caller saves the record."""
    role = known_role(base, rec, session) or (known_role(base, rec, parent) if parent else None)
    if role is None:
        paired = (pair.pair_dir(base) / "config.json").is_file()
        role = "writer" if paired or ("writer" in rec.roles and "single" not in rec.roles) \
            else "single"
    if role not in rec.roles:
        rec.roles[role] = new_role(base, role, harness)
    sessions = rec.roles[role].setdefault("sessions", [])
    if session not in sessions:
        sessions.append(session)
        rec.roles[role].setdefault("session_harness", {})[session] = harness
    if read_index().get(session) != str(base):
        index_session(session, base)
    return role


def role_spend(base: Path, name: str, role: dict, cache: dict, now: datetime) -> dict[str, Usage]:
    """Model → spend of a role since it started: each session id read by its own harness,
    and for the reviewer the OpenCode sessions of its pair threads, which may never run a
    tool."""
    since = parse_time(role.get("started")) or EPOCH
    totals: dict[str, Usage] = {}
    roots = []
    for session in role.get("sessions", []):
        harness = session_harness(role, session)
        if harness == "claude":
            add_usage(totals, claude_usage(session, since, cache["files"]))
        elif harness == "antigravity":
            add_usage(totals, agy_usage(session, since, cache["files"]))
        else:
            roots.append(session)
    if name == "reviewer":
        try:
            threads = pair.all_threads(base)
        except (OSError, ValueError) as exc:
            raise BudgetError(f"cannot read the pair threads: {exc}") from exc
        roots += [str(meta["reviewer_session"]) for _path, meta in threads
                  if meta.get("reviewer_session")]
    if roots:
        add_usage(totals, opencode_usage(sorted(set(roots)), opencode_api(),
                                         cache["opencode"].setdefault(name, {}), now.timestamp(),
                                         since=since))
    return totals


@dataclass(frozen=True, slots=True)
class Spend:
    """A role's spend: tokens by class over all its models, their API price, and a note for
    each model with no price of its own."""

    usage: Usage
    usd: float
    notes: list[str]

    @classmethod
    def priced(cls, spent: Mapping[str, Usage], prices: Prices) -> Spend:
        usage, usd, notes = Usage(), 0.0, []
        for model, used in spent.items():
            if not used.total():
                continue
            price, note = prices.price_for(model)
            usage.add(used)
            usd += used.usd(price)
            if note:
                notes.append(note)
        return cls(usage=usage, usd=usd, notes=notes)


def fmt_usd(usd: float) -> str:
    return f"${usd:.0f}" if round(usd, 2).is_integer() else f"${usd:.2f}"


def fmt_tokens(count: float) -> str:
    if count >= 100_000:
        return f"{count / PER_MTOK:.1f}M"
    if count >= 1000:
        return f"{count / 1000:.0f}k"
    return f"{count:.0f}"


def tokens_by_class(usage: Usage) -> str:
    classes = (("in", usage.input), ("out", usage.output + usage.reasoning),
               ("cache read", usage.cache_read),
               ("cache write", usage.cache_write + usage.cache_write_1h))
    return ", ".join(f"{name} {fmt_tokens(count)}" for name, count in classes if count) \
        or "no tokens"


def limit_tokens(limit_usd: float, spend: Spend, price: dict) -> int:
    """The tokens a limit buys: at the role's USD per token so far, or, before any spend, at
    the plain mean of the model's four class prices."""
    if spend.usd > 0 and spend.usage.total():
        per_token = spend.usd / spend.usage.total()
    else:
        per_token = statistics.mean(price[c] for c in ("input", "output", "cache_read",
                                                       "cache_write")) / PER_MTOK
    return int(limit_usd / per_token)


def budget_line(name: str, rec_role: dict, spend: Spend, prices: Prices,
                plan: Plan | str = "") -> str:
    """With a plan: `Budget <role> (<provider> plan $<price>/mo, week <p>% used): limit <p>%
    of the week ($<part of the price>) · used <p>% of the week ($<part>)`. Without one, the
    API-price line: `Budget <role>: $<limit> ≈ <tokens> tokens at <model> API prices (spent
    $<n>, <p>%: <tokens by class>)`."""
    limit_pct = week_limit(rec_role, plan)
    if isinstance(plan, Plan) and limit_pct is not None:
        return (f"Budget {name} ({plan.title}): limit {plan.share(limit_pct)} · "
                f"used {plan.share(plan.pct(spend.usd))}")
    price, _note = prices.price_for(rec_role.get("model") or "")
    limit = rec_role["limit_usd"]
    used = f": {tokens_by_class(spend.usage)}" if spend.usage.total() else ""
    return (f"Budget {name}: {fmt_usd(limit)} ≈ {fmt_tokens(limit_tokens(limit, spend, price))} "
            f"tokens at {price['id']} API prices (spent ${spend.usd:.2f}, "
            f"{spend.usd / limit * 100:.0f}%{used})")


def recommended_step(tier: str) -> int:
    """The raise step for a model's price tier; an unknown tier gets the smallest."""
    return TIER_STEPS.get(tier, min(RAISE_STEPS))


def stop_message(role: str, spent: Usage, spent_usd: float, rec_role: dict,
                 prices: Prices | None, plan: Plan | str = "") -> str:
    """What a stopped role's agent reads on every refused tool call: the spend, the raise
    steps from the first budget with the tier's recommended one, and the actions on the
    cause; in percent of the plan's week and its part of the plan's price when the role has
    a plan. Without prices the model's own id stands and the smallest step is recommended."""
    model = str(rec_role.get("model") or "")
    price, note = prices.price_for(model) if prices else ({"id": model or "this model"}, None)
    limit_pct = week_limit(rec_role, plan)
    if isinstance(plan, Plan) and limit_pct is not None:
        initial_pct = float(rec_role.get("initial_week_pct") or limit_pct)
        lines = [f"TASK BUDGET STOP ({role}): used {plan.share(plan.pct(spent_usd))} of the "
                 f"{plan.title}; the limit is {plan.share(limit_pct)}. Every tool is blocked."]

        def new_limit(pct: int) -> str:
            return plan.share(limit_pct + initial_pct * pct / 100)
    else:
        limit, initial = rec_role["limit_usd"], rec_role["initial_usd"]
        lines = [f"TASK BUDGET STOP ({role}): spent ${spent_usd:.2f} ({tokens_by_class(spent)}) "
                 f"of {fmt_usd(limit)}. Every tool is blocked."]

        def new_limit(pct: int) -> str:
            return fmt_usd(limit + initial * pct / 100)
    if note:
        lines.append(f"({note})")
    # a pair reviewer never asks the user in its own session: the writer asks in the main one
    asked_by_writer = role == "reviewer"
    lines.append("End the turn and never ask the user here: the writer asks the user in the main "
                 "session, with these choices:" if asked_by_writer
                 else "Show the user these choices and end the turn:")
    named = "reviewer " if asked_by_writer else ""
    recommended = recommended_step(str(price.get("tier") or ""))
    for pct in RAISE_STEPS:
        step = f"task budget raise {named}{pct}%"
        row = f"  {step:<{24 + len(named)}}→ new limit {new_limit(pct)}"
        if pct == recommended:
            row += f"   (recommended for {price['id']})"
        lines.append(row)
    switch = " task switch --single," if role in pair.ROLES else ""
    lines += [f"  or act on the cause: task fresh,{switch} or stop the task.",
              "  The task stays stopped until a raise. A raise whose new limit is below the "
              "spend stops it again at the next tool call.",
              "  Type each one as plain text, not as a /task command"
              + (", in the main (writer) session." if asked_by_writer else ".")]
    return "\n".join(lines)


def parse_raise(prompt: str) -> int | None:
    """The percent of `task budget raise <n>%`, typed alone; None for any other text or a
    percent outside 1..MAX_RAISE_PCT."""
    match = RAISE_RE.match(prompt)
    if match is None or not 1 <= int(match[2]) <= MAX_RAISE_PCT:
        return None
    return int(match[2])


def raise_role(prompt: str) -> str | None:
    """The pair role a raise names (`task budget raise reviewer 50%`), lower case; None when
    the raise names none and so raises the typing session's own role."""
    match = RAISE_RE.match(prompt)
    return match[1].lower() if match and match[1] else None


def raise_limit(role: dict, pct: int, now: datetime) -> float:
    """Add pct of the first budget to the limit, log the raise and lift the stop."""
    limit = round(role["limit_usd"] + role["initial_usd"] * pct / 100, 2)
    if limit.is_integer():
        limit = int(limit)
    role["limit_usd"] = limit
    raised = {"at": iso(now), "pct": pct, "limit_usd": limit}
    if isinstance(role.get("limit_week_pct"), (int, float)):
        week = round(role["limit_week_pct"]
                     + float(role.get("initial_week_pct") or role["limit_week_pct"]) * pct / 100, 2)
        role["limit_week_pct"] = raised["limit_week_pct"] = week
    role.setdefault("raises", []).append(raised)
    role["stopped"] = None
    role["pass"] = None
    return limit


def pair_py() -> Path:
    # BUDGET_PAIR_PY points the tests at a stand-in
    return Path(os.environ.get("BUDGET_PAIR_PY") or SCRIPTS / "pair.py")


def tell_peer(base: Path, role: str, body: str) -> None:
    """Send the other pair role a note through `pair.py send`, started detached so the
    check does not wait for the delivery. Nothing outside a pair."""
    if role not in pair.ROLES or not (pair.pair_dir(base) / "config.json").is_file():
        return
    sender = subprocess.Popen(
        [sys.executable, str(pair_py()), "send", "--base", str(base), "--to", pair.other(role),
         "--stdin"], stdin=subprocess.PIPE, stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL, cwd=base, start_new_session=True)
    assert sender.stdin is not None
    sender.stdin.write(body.encode("utf-8"))
    sender.stdin.close()


class CheckTimeout(Exception):
    """A check or prompt that ran past DEADLINE_SECONDS."""


@contextlib.contextmanager
def deadline(seconds: float) -> Iterator[None]:
    """Raise CheckTimeout in the body after `seconds`. Off the main thread, where no signal
    can arrive, the body runs unbounded."""
    if threading.current_thread() is not threading.main_thread():
        yield
        return

    def expire(_signum: int, _frame: object) -> None:
        raise CheckTimeout(f"over {seconds} s")

    previous = signal.signal(signal.SIGALRM, expire)
    signal.setitimer(signal.ITIMER_REAL, seconds)
    try:
        yield
    finally:
        signal.setitimer(signal.ITIMER_REAL, 0)
        signal.signal(signal.SIGALRM, previous)


def start_folder(payload: Mapping[str, object]) -> str | None:
    """The folder the harness started the session in, as its hook sends it."""
    start = payload.get("start_cwd")
    return start if isinstance(start, str) and start else None


def payload_session(payload: Mapping[str, object]) -> tuple[str, str | None]:
    session = payload.get("session")
    if not isinstance(session, str) or not session:
        raise BudgetError("the hook payload has no session id")
    parent = payload.get("parent")
    return session, parent if isinstance(parent, str) and parent else None


def guarded(base: Path, cache: dict, now: datetime, run: Callable[[], dict],
            fallback: dict) -> dict:
    """`run` within DEADLINE_SECONDS; on a timeout or any error, `fallback`, with the error
    kept in the task's cache file. `run` fills `cache` once it holds the record lock."""
    try:
        with deadline(DEADLINE_SECONDS):
            return run()
    except Exception as exc:  # noqa: BLE001 - a broken check must never block a session
        kept = cache or load_cache(base)
        add_error(kept, f"{type(exc).__name__}: {exc}", now)
        with contextlib.suppress(OSError):
            save_cache(base, kept)
        return fallback


def touches_budget(payload: Mapping[str, object]) -> bool:
    """A tool call that runs the raise path, or writes or names the budget's own files or the
    machine's state folder. `path` is the file a tool writes, or the list of files one patch
    changes (OpenCode); a relative one is taken from `cwd`."""
    path = payload.get("path")
    state = state_dir().resolve()
    folder = Path(str(payload.get("cwd") or "."))
    for item in path if isinstance(path, list) else [path]:
        if not isinstance(item, str) or not item:
            continue
        if Path(item).name.startswith(".task-budget") \
                or (folder / item).resolve().is_relative_to(state):
            return True
    command = payload.get("command")
    if not isinstance(command, str):
        return False
    if RAISE_PATH_RE.search(command) is not None or str(state) in command \
            or str(state_dir()) in command:
        return True
    if RAISE_TEXT_RE.search(QUOTED_RE.sub("Q", command) if not SENDS_RE.search(command)
                            else command):
        return True
    return bool(TASK_GLOB_RE.search(command)
                and WRITES_RE.search(QUIET_REDIRECT_RE.sub("", command)))


def single_invocation(command: str) -> bool:
    """A shell command that runs one program: no chain, pipe, redirect, background job or
    substitution outside single quotes (inside double quotes, substitution still runs)."""
    quote = ""
    for n, char in enumerate(command):
        if quote == "'":
            quote = "" if char == "'" else quote
            continue
        if quote == '"':
            if char == '"':
                quote = ""
            elif char == "`" or command.startswith("$(", n):
                return False
            continue
        if char in ("'", '"'):
            quote = char
        elif any(command.startswith(chain, n) for chain in SHELL_CHAINS):
            return False
    return True


def task_script(word: str, cwd: object) -> bool:
    """A path that resolves to one of the task scripts in this folder, or to the new-task.sh
    or task-base.sh of an installed task skill; a relative one from the session's folder."""
    script = Path(word).expanduser()
    if not script.is_absolute():
        if not isinstance(cwd, str) or not cwd:
            return False
        script = Path(cwd) / script
    resolved = script.resolve()
    if resolved.parent == SCRIPTS:
        return resolved.name in PASS_SCRIPTS
    return resolved.name in SKILL_SCRIPTS and resolved.parent in task_skill_scripts()


def task_skill_scripts() -> set[Path]:
    """The scripts folders of the installed task skills, resolved through links: `<name>-task`
    in the Claude (`CLAUDE_CONFIG_DIR`) and the shared skill folders, and `<namespace>/task`
    in the shared one. TASK_SKILL_HOME replaces the home folder for tests."""
    home = Path(os.environ.get("TASK_SKILL_HOME") or Path.home())
    claude = Path(os.environ.get("CLAUDE_CONFIG_DIR") or home / ".claude") / "skills"
    shared = home / ".agents" / "skills"
    skills = [*claude.glob("*-task"), *shared.glob("*-task"), *shared.glob("*/task")]
    return {(skill / "scripts").resolve() for skill in skills}


def pass_program(command: str, cwd: object) -> bool:
    """One invocation of a task script (`task_script`) or of agtermctl. No `NAME=value`
    prefix, which could point PATH or BASH_ENV elsewhere; agtermctl and the interpreter by
    bare name, so a copy elsewhere is refused; the interpreter's next word is the script, so
    `-c` and `-m` forms are refused; agtermctl only shows (`terminal_display`)."""
    if not single_invocation(command):
        return False
    try:
        words = shlex.split(command)
    except ValueError:
        return False
    if not words or ENV_ASSIGNMENT_RE.match(words[0]):
        return False
    program, args = words[0], words[1:]
    if program == TERMINAL:
        return terminal_display(args)
    if program in INTERPRETERS:
        return bool(args) and task_script(args[0], cwd)
    # a bare name runs from PATH, not from this folder
    return "/" in program and task_script(program, cwd)


def terminal_display(args: list[str]) -> bool:
    """An agtermctl call that only shows or selects: a TERMINAL_DISPLAY subcommand, no
    `--command`, and an overlay that opens a page, never a program."""
    if any(arg == "--command" or arg.startswith("--command=") for arg in args):
        return False
    if tuple(args[:1]) not in TERMINAL_DISPLAY and tuple(args[:2]) not in TERMINAL_DISPLAY:
        return False
    if args[:2] == ["session", "overlay"] and (len(args) == 2 or args[2] == "open"
                                               or args[2].startswith("-")):
        return any(arg.split("=", 1)[0] in OVERLAY_PAGES for arg in args[2:])
    return True


def pass_allows(payload: Mapping[str, object]) -> bool:
    """While a cause command's pass is open: one invocation of the task scripts or the
    terminal, and the read and skill tools."""
    tool = str(payload.get("tool") or "").lower()
    command = payload.get("command")
    if (isinstance(command, str) and command.strip()) or tool in SHELL_TOOLS:
        return isinstance(command, str) and pass_program(command, payload.get("cwd"))
    return tool in PASS_TOOLS


def stopped_decision(name: str, role: Mapping[str, object], payload: Mapping[str, object],
                     now: datetime) -> dict | None:
    """The decision for a stopped role, from its record alone (no spend or price read):
    the pass tools while a pass is open, else deny. None for a role that is not stopped."""
    stopped = role.get("stopped")
    if not isinstance(stopped, dict):
        return None
    cause = role.get("pass") if isinstance(role.get("pass"), dict) else {}
    until = parse_time(cause.get("until"))
    open_pass = until is not None and now < until
    if open_pass and pass_allows(payload):
        return ALLOW
    reason = stopped.get("reason")
    if not isinstance(reason, str):
        reason = stop_message(name, Usage(), float(stopped.get("spent_usd") or 0), dict(role),
                              None)
    if open_pass:
        reason += (f"\nOnly the commands of `{cause.get('command')}` may run until "
                   f"{cause.get('until')}.")
    return {"decision": "deny", "reason": reason}


def unlocked_decision(base: Path, session: str, parent: str | None,
                      payload: Mapping[str, object], now: datetime) -> dict | None:
    """The decision for a stopped role while another check holds the record lock: the record
    read without the lock. None when the session's role is not known or not stopped."""
    try:
        data = json.loads((base / RECORD_FILE).read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return None
    roles = data.get("roles") if isinstance(data, dict) else None
    if not isinstance(roles, dict):
        return None
    for sid in (session, parent):
        for name, role in roles.items():
            if sid and isinstance(role, dict) and sid in role.get("sessions", []):
                return stopped_decision(name, role, payload, now)
    return None


def check(payload: Mapping[str, object], harness: str, now: datetime | None = None) -> dict:
    """The decision on one tool call: {"decision": "allow"}, or {"decision": "deny",
    "reason": <stop message>} for a role over its limit or a call that runs the raise path.
    For a session that belongs to no task (base_for), on a timeout or any error, the call is
    allowed."""
    now = now or datetime.now(tz=UTC)
    try:
        session, parent = payload_session(payload)
    except BudgetError:
        return ALLOW
    base = base_for(str(payload.get("cwd") or ""), session, parent, start_folder(payload))
    if base is None:
        return ALLOW
    if touches_budget(payload):
        return {"decision": "deny", "reason": ONLY_USER_RAISES}
    cache: dict = {}

    def run() -> dict:
        try:
            rec = Record.load(base, wait=LOCK_WAIT_SECONDS)
        except RecordLocked:
            # a stopped role is refused even while another check holds the lock
            decision = unlocked_decision(base, session, parent, payload, now)
            if decision is not None:
                return decision
            raise
        with rec:
            cache.update(load_cache(base))
            before = json.dumps(rec.data, sort_keys=True)
            name = resolve_role(base, rec, harness, session, parent)
            role = rec.roles[name]
            decision = stopped_decision(name, role, payload, now)
            if decision is not None:
                if json.dumps(rec.data, sort_keys=True) != before:
                    rec.save()
                return decision
            prices = Prices.load(PRICES_FILE)
            spend = Spend.priced(role_spend(base, name, role, cache, now), prices)
            plans, rates = plans_and_rates()
            plan = role_plan(role, prices, plans, rates)
            if isinstance(plan, Plan):
                sync_week_pct(role, plan)
            calibrate_later(role_provider(role, prices), rates, now)
            newly = spend.usd > limit_api_usd(role, plan)
            if newly:
                role["stopped"] = {"at": iso(now), "spent_usd": round(spend.usd, 2),
                                   "reason": stop_message(name, spend.usage, spend.usd, role,
                                                          prices, plan)}
            if json.dumps(rec.data, sort_keys=True) != before:
                rec.save()
            try:
                record_history(base, rec, {name: spend.usd}, now)
                if newly and name == "reviewer":
                    tell_peer(base, name, "BUDGET: The reviewer hit its budget and is stopped. "
                                          "Land nothing more: show the user its choices below "
                                          "in the main session now, and end the turn.\n"
                                          + role["stopped"]["reason"])
                elif newly:
                    tell_peer(base, name, f"BUDGET: The {name} hit its budget and is stopped.")
            except OSError as exc:
                add_error(cache, f"{type(exc).__name__}: {exc}", now)
            save_cache(base, cache)
        return {"decision": "deny", "reason": role["stopped"]["reason"]} if newly else ALLOW

    return guarded(base, cache, now, run, ALLOW)


def prompt(payload: Mapping[str, object], harness: str, now: datetime | None = None) -> dict:
    """A note for the agent on a typed prompt, or {}: `task budget raise <n>%` raises the
    pane's role and lifts its stop, only in a session the role recorded, with no parent and
    not marked `"interactive": false`; a cause command typed while stopped opens a pass for
    PASS_SECONDS, unless marked `"interactive": false` (a headless run or a posted prompt).
    Any other prompt, or an error, gives {}; the prompt itself always runs."""
    now = now or datetime.now(tz=UTC)
    text = str(payload.get("prompt") or "")
    pct = parse_raise(text)
    cause = CAUSE_RE.match(text)
    if pct is None and (cause is None or payload.get("interactive") is False):
        return {}
    try:
        session, parent = payload_session(payload)
    except BudgetError:
        return {}
    base = base_for(str(payload.get("cwd") or ""), session, parent, start_folder(payload))
    if base is None:
        return {}
    cache: dict = {}

    def run() -> dict:
        with Record.load(base, wait=LOCK_WAIT_SECONDS) as rec:
            cache.update(load_cache(base))
            if pct is not None:
                name = next((name for name, role in rec.roles.items()
                             if session in role.get("sessions", [])), None)
                # a subagent, a headless run or a session the task never recorded did not
                # get the user's typing
                if name is None or parent or payload.get("interactive") is False:
                    return {"context": RAISE_ELSEWHERE}
                target = raise_role(text)
                if target is not None:
                    if target not in rec.roles:
                        return {"context": f"TASK BUDGET: the raise was not applied: this task has "
                                           f"no {target} budget. Tell the user in one line."}
                    name = target
            else:
                name = resolve_role(base, rec, harness, session, parent)
            role = rec.roles[name]
            if pct is None:
                command = "task " + re.sub(r"\s+", " ", cause[1].lower())
                if role.get("stopped"):
                    role["pass"] = {"command": command,
                                    "until": iso(now + timedelta(seconds=PASS_SECONDS))}
                rec.save()
                if not role.get("stopped"):
                    return {}
                return {"context": f"TASK BUDGET STOP stays: run only {command}; the role "
                                   "stays stopped until a raise."}
            limit = raise_limit(role, pct, now)
            rec.save()
            share = raised_share(role, cache, now)
            try:
                tell_peer(base, name, f"BUDGET: The {name} budget was raised to "
                                      f"{share or fmt_usd(limit)}; it goes on.")
            except OSError as exc:
                add_error(cache, f"{type(exc).__name__}: {exc}", now)
            shown = share or (f"{fmt_usd(limit)} "
                              f"(≈ {fmt_tokens(raised_tokens(base, name, role, cache, now))} tokens)")
            save_cache(base, cache)
        return {"context": f"TASK BUDGET RAISED ({name}): new limit {shown}. Tell the user in "
                           "one line and go on."}

    return guarded(base, cache, now, run, {})


def recorded_harness(base: Path) -> str | None:
    """The harness the launcher of a single session started, as .task-stage records it."""
    try:
        kind = pair.single_record(base).get("harness")
    except (pair.PairError, OSError):
        return None
    return kind if kind in pair.KINDS else None


def show(base: Path, harness: str | None, create: bool) -> list[str]:
    """The budget lines of a task: one per role, then the `no price for …` notes and the last
    check errors. With `create`, a missing role is created first: in a pair the writer and the
    reviewer, on the harness of the pair config; alone `single`, on the harness its launcher
    recorded, else `harness`, else an error line."""
    now = datetime.now(tz=UTC)
    if find_base(str(base)) != base.resolve():
        raise BudgetError(f"{base} is not a task worktree base")
    problems: list[str] = []
    with Record.load(base, wait=SHOW_LOCK_WAIT_SECONDS) as rec:
        paired = (pair.pair_dir(base) / "config.json").is_file()
        if not create:
            missing: tuple[str, ...] = ()
        elif paired:
            missing = tuple(name for name in pair.ROLES if name not in rec.roles)
        else:
            missing = () if rec.roles else ("single",)
        for name in missing:
            kind = (pair_kind(base, name) if paired else recorded_harness(base)) or harness
            if kind is None:
                problems.append(f"budget.py show: no harness recorded for the {name}; pass "
                                "--harness")
            else:
                rec.roles[name] = new_role(base, name, kind)
        if any(name in rec.roles for name in missing):
            rec.save()
        prices = Prices.load(PRICES_FILE)
        cache = load_cache(base)
        lines: list[str] = []
        notes: list[str | None] = []
        plans, rates = plans_and_rates()
        stale = sorted({provider for role in rec.roles.values()
                        if (provider := role_provider(role, prices)) in plans
                        and subscription.is_stale(rates, provider, now)})
        if stale:
            try:
                rates = calibrate(stale, now)
            except (BudgetError, OSError) as exc:
                notes.append(f"weekly rate not calibrated: {exc}")
        changed = False
        for name in (n for n in ROLE_ORDER if n in rec.roles):
            role = rec.roles[name]
            model = str(role.get("model") or "")
            price, note = prices.price_for(model)
            notes.append(note if model else f"no model recorded for the {name}: priced as "
                                            f"{price['id']}")
            plan = role_plan(role, prices, plans, rates)
            if isinstance(plan, Plan):
                had = role.get("limit_week_pct")
                sync_week_pct(role, plan)
                changed = changed or had != role.get("limit_week_pct")
            else:
                notes.append(plan)
            try:
                spend = Spend.priced(role_spend(base, name, role, cache, now), prices)
            except (BudgetError, OSError) as exc:
                lines.append(f"Budget {name}: {fmt_usd(role['limit_usd'])} (spend not read: {exc})")
                continue
            notes += spend.notes
            stopped = " — stopped until a raise" if role.get("stopped") else ""
            lines.append(budget_line(name, role, spend, prices, plan) + stopped)
        if changed:
            rec.save()
        save_cache(base, cache)
    if not lines and not problems:
        lines.append("Budget: none yet; the first tool call of the task's session sets it.")
    lines += problems
    lines += dict.fromkeys(note for note in notes if note)
    lines += [f"budget check error at {error.get('at')}: {error.get('error')}"
              for error in cache["errors"] if isinstance(error, dict)]
    return lines


def raised_share(role: dict, cache: dict, now: datetime) -> str | None:
    """A raised limit in percent of the plan's week and its part of the price; None for a
    role with no plan."""
    try:
        plans, rates = plans_and_rates()
        plan = role_plan(role, Prices.load(PRICES_FILE), plans, rates)
    except BudgetError as exc:
        add_error(cache, f"prompt: {exc}", now)
        return None
    pct = week_limit(role, plan)
    return plan.share(pct) if isinstance(plan, Plan) and pct is not None else None


def raised_tokens(base: Path, name: str, role: dict, cache: dict, now: datetime) -> int:
    """The tokens of a raised limit. The raise is already saved: a spend or price table that
    cannot be read, or the deadline, falls back to the table blend, else to none."""
    try:
        prices = Prices.load(PRICES_FILE)
    except BudgetError as exc:
        add_error(cache, f"prompt: {exc}", now)
        return 0
    price, _note = prices.price_for(role.get("model") or "")
    try:
        spend = Spend.priced(role_spend(base, name, role, cache, now), prices)
    except Exception as exc:  # noqa: BLE001 - the token count is a display; the raise stands
        add_error(cache, f"prompt: {type(exc).__name__}: {exc}", now)
        spend = Spend(usage=Usage(), usd=0.0, notes=[])
    return limit_tokens(role["limit_usd"], spend, price)


@dataclass(slots=True)
class SeedGroup:
    """The spend of one task in one harness on one API model, with its first and last
    record time."""

    usage: Usage
    started: datetime
    updated: datetime


# (resolved task base, harness, priced model id)
SeedKey = tuple[str, str, str]


class Seeder:
    """Collects the spend of past task worktrees from the harness records, read-only."""

    def __init__(self, prices: Prices) -> None:
        self.prices = prices
        self.groups: dict[SeedKey, SeedGroup] = {}
        # recorded model id -> (priced id, True when the model has no price of its own)
        self._priced: dict[str, tuple[str, bool]] = {}
        self._bases: dict[str, str] = {}

    def unpriced(self) -> dict[str, str]:
        """The recorded models that had no price of their own, and the model each priced as."""
        return {model: priced for model, (priced, fell_back) in self._priced.items()
                if fell_back}

    def _key(self, base: str, harness: str, model: str) -> SeedKey:
        if model not in self._priced:
            price, note = self.prices.price_for(model)
            self._priced[model] = (price["id"], note is not None)
        if base not in self._bases:
            # the check keys a task by its resolved base: a symlinked path is the same task
            self._bases[base] = str(Path(base).resolve())
        return self._bases[base], harness, self._priced[model][0]

    def _add(self, key: SeedKey, usage: Usage, first: datetime | None,
             last: datetime | None) -> None:
        first = first or last or EPOCH
        last = last or first
        group = self.groups.get(key)
        if group is None:
            self.groups[key] = SeedGroup(usage=dataclasses.replace(usage), started=first,
                                         updated=last)
            return
        group.usage.add(usage)
        group.started = min(group.started, first)
        group.updated = max(group.updated, last)

    def claude(self) -> None:
        """Claude Code spend of every line whose cwd is in a task worktree; a message copied
        into a resumed session counts once."""
        root = claude_projects()
        seen: set[object] = set()
        for path in sorted([*root.glob("*/*.jsonl"),
                            *root.glob("*/*/subagents/agent-*.jsonl")]):
            try:
                lines = path.open("rb")
            except OSError:
                continue
            with lines:
                for raw in lines:
                    if b'"usage"' not in raw or b"/.worktrees/" not in raw:
                        continue
                    try:
                        line = json.loads(raw)
                    except ValueError:
                        continue
                    if not isinstance(line, dict):
                        continue
                    match = TASK_BASE_RE.match(str(line.get("cwd") or ""))
                    found = claude_step(line, EPOCH)
                    if match is None or found is None or not found[2].total():
                        continue
                    ident, model, usage = found
                    if ident is not None:
                        if ident in seen:
                            continue
                        seen.add(ident)
                    when = parse_time(line.get("timestamp"))
                    self._add(self._key(match[1], "claude", model), usage, when, when)

    def agy(self) -> None:
        """Antigravity spend of every conversation that names a task worktree; the worktree
        it names most is its task."""
        brain = pair.agy_data_dir() / "brain"
        for path in sorted(brain.glob("*/.system_generated/logs/transcript_full.jsonl")):
            try:
                text = path.read_text(encoding="utf-8", errors="replace")
            except OSError:
                continue
            named: dict[str, int] = {}
            for found_base in TASK_BASE_IN_TEXT_RE.findall(text):
                named[found_base] = named.get(found_base, 0) + 1
            if not named:
                continue
            base = max(named, key=lambda b: named[b])
            seen: set[object] = set()
            for raw in text.splitlines():
                if pair.AGY_MODEL_STEP not in raw:
                    continue
                try:
                    line = json.loads(raw)
                except ValueError:
                    continue
                found = agy_step(line, EPOCH) if isinstance(line, dict) else None
                if found is None or not found[2].total() or found[0] in seen:
                    continue
                seen.add(found[0])
                _ident, model, usage = found
                when = parse_time(line.get("created_at"))
                self._add(self._key(base, "antigravity", model), usage, when, when)

    def opencode(self, api: pair.OpenCodeApi) -> None:
        """OpenCode spend of every session whose folder is in a task worktree. A server that
        cannot be read adds nothing."""
        query = urllib.parse.urlencode({"limit": OPENCODE_SEED_LIMIT})
        try:
            listed = api.request("GET", f"/api/session?{query}")
        except (pair.PairError, ValueError) as exc:
            print(f"budget.py seed: no OpenCode sessions read: {exc}", file=sys.stderr)
            return
        for info in listed if isinstance(listed, list) else []:
            if not isinstance(info, dict):
                continue
            directory = str((info.get("location") or {}).get("directory") or "")
            match = TASK_BASE_RE.match(directory)
            model, usage = opencode_session_usage(info)
            if match is None or not usage.total():
                continue
            times = info.get("time") or {}
            first, last = (datetime.fromtimestamp(times[name] / 1000, tz=UTC)
                           if isinstance(times.get(name), (int, float)) else None
                           for name in ("created", "updated"))
            self._add(self._key(match[1], "opencode", model), usage, first, last)


def seed_history(groups: Mapping[SeedKey, SeedGroup], prices: Prices, history: dict) -> int:
    """Write the found tasks into the history, one `seed:<harness>:<model>` role per group,
    replacing an earlier seed of the same task. A task a check recorded keeps its own
    entries. Returns the number of tasks written."""
    checked = checked_bases(history)
    tasks: dict[str, dict[str, tuple[SeedGroup, dict]]] = {}
    for (base, harness, model), group in groups.items():
        usd = group.usage.usd(prices.price_for(model)[0])
        if usd <= 0 or base in checked:
            continue
        entry = {"harness": harness, "model": model, "spent_usd": round(usd, 4),
                 "updated": iso(group.updated)}
        tasks.setdefault(base, {})[f"{SEED_ROLE}{harness}:{model}"] = (group, entry)
    for base, roles in tasks.items():
        for key in [key for key in history if task_base_of_key(key) == base]:
            del history[key]
        started = min(group.started for group, _entry in roles.values())
        history[f"{base}#{iso(started)}"] = {name: entry for name, (_group, entry)
                                             in roles.items()}
    return len(tasks)


def percentile_usd(spent: list[float]) -> float:
    if len(spent) == 1:
        return spent[0]
    return statistics.quantiles(spent, n=100, method="inclusive")[PERCENTILE - 1]


@dataclass(frozen=True, slots=True)
class Defaults:
    """The shipped first budget of each priced model, the past tasks each came from, the
    model each model with too few past tasks is scaled from, and the recorded models that
    had no price of their own with the model each priced as."""

    usd: dict[str, int]
    tasks: dict[str, int]
    scaled_from: dict[str, str]
    unpriced: dict[str, str]


def task_defaults(past: list[dict], prices: Prices, unpriced: dict[str, str]) -> Defaults:
    """default_task_usd of every priced model: from its own past tasks when it has at least
    MIN_PAST_TASKS, else from the model with that many whose output price is nearest, of the
    same provider first, scaled by the output price ratio."""
    spent: dict[str, list[float]] = {}
    for entry in past:
        if isinstance(entry.get("spent_usd"), (int, float)):
            model = prices.price_for(str(entry.get("model") or ""))[0]["id"]
            spent.setdefault(model, []).append(float(entry["spent_usd"]))
    if not spent:
        raise BudgetError("no past task to set the defaults from")
    known = [model for model, found in spent.items() if len(found) >= MIN_PAST_TASKS] \
        or list(spent)
    usd, scaled_from = {}, {}
    for model, entry in prices.models.items():
        if "output" not in entry:
            continue
        own = spent.get(model, [])
        if len(own) >= MIN_PAST_TASKS:
            usd[model] = round_up(percentile_usd(own) * HEADROOM)
            continue
        same = [ref for ref in known
                if prices.models[ref].get("provider") == entry.get("provider")]
        reference = min(same or known, key=lambda ref: (
            abs(prices.models[ref]["output"] - entry["output"]), -len(spent[ref]), ref))
        ratio = entry["output"] / prices.models[reference]["output"]
        usd[model] = round_up(percentile_usd(spent[reference]) * HEADROOM * ratio)
        scaled_from[model] = reference
    return Defaults(usd=usd, tasks={model: len(found) for model, found in spent.items()},
                    scaled_from=scaled_from, unpriced=unpriced)


def write_defaults(path: Path, defaults: Defaults, today: str) -> None:
    """Set default_task_usd of each priced model in the price table, and say where the
    numbers come from in the table's note."""
    table = json.loads(path.read_text(encoding="utf-8"))
    for model, usd in defaults.usd.items():
        table["models"][model]["default_task_usd"] = usd
    counted = ", ".join(f"{model} {count}" for model, count in sorted(defaults.tasks.items()))
    scaled = ", ".join(f"{model} from {ref}" for model, ref in sorted(defaults.scaled_from.items()))
    # the table is public: a recorded id of a provider it does not name may be private
    priced_as = ", ".join(f"{model} sessions count as {priced}"
                          for model, priced in sorted(defaults.unpriced.items())
                          if model in table["models"]
                          or model.startswith(tuple(prefix for prefix, _ in PROVIDER_PREFIXES)))
    table["note"] = (
        f"default_task_usd ({today}, budget.py seed --write-defaults): the {PERCENTILE}th "
        f"percentile of the spend of the author's past tasks on the model, times {HEADROOM}, "
        f"rounded up to 1, 2, 3 or 5 x 10^k. Past tasks per model: {counted}. A model with "
        f"fewer than {MIN_PAST_TASKS} past tasks takes the default of the model with at least "
        f"{MIN_PAST_TASKS} whose output price is nearest, of its own provider first, scaled by "
        f"the output price: {scaled or 'none'}. Recorded models with no price of their own: "
        f"{priced_as or 'none'}.")
    tmp = path.with_name(path.name + ".tmp")
    tmp.write_text(json.dumps(table, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
    tmp.replace(path)


def cmd_seed(write: bool) -> int:
    """Add this machine's past task worktrees to the history; with `write`, set the shipped
    defaults of the price table from the past tasks. Reads the harness records only."""
    prices = Prices.load(PRICES_FILE)
    seeder = Seeder(prices)
    seeder.claude()
    seeder.agy()
    seeder.opencode(opencode_api())
    written = 0

    def change(history: dict) -> bool:
        nonlocal written
        written = seed_history(seeder.groups, prices, history)
        return written > 0

    update_history(change)
    now = datetime.now(tz=UTC)
    past = past_tasks(load_history(), now)
    print(f"seed: {written} tasks written to the history, {len(past)} past role entries")
    by_model: dict[tuple[str, str], list[float]] = {}
    for entry in past:
        model = prices.price_for(str(entry.get("model") or ""))[0]["id"]
        by_model.setdefault((str(entry.get("harness")), model), []).append(
            float(entry.get("spent_usd") or 0))
    for (harness, model), spent in sorted(by_model.items()):
        print(f"  {harness} {model}: {len(spent)} tasks, p{PERCENTILE} "
              f"${percentile_usd(spent):.2f}, first budget ${headroom_usd(spent)}")
    for model, priced in sorted(seeder.unpriced().items()):
        print(f"  no price for {model}: priced as {priced}")
    if not write:
        return 0
    defaults = task_defaults(past, prices, seeder.unpriced())
    write_defaults(PRICES_FILE, defaults, now.date().isoformat())
    for model, usd in sorted(defaults.usd.items()):
        source = (f"scaled from {defaults.scaled_from[model]}" if model in defaults.scaled_from
                  else f"{defaults.tasks.get(model, 0)} past tasks")
        print(f"  default {model}: ${usd} ({source})")
    return 0


def past_week_pcts(provider: str, plan: Plan, prices: Prices, now: datetime) -> list[float]:
    """The spend of this machine's past tasks on a provider, in percent of the week at the
    plan's rate now."""
    return [float(entry["spent_usd"]) / plan.usd_per_pct
            for entry in past_tasks(load_history(), now)
            if isinstance(entry.get("spent_usd"), (int, float))
            and provider_of(str(entry.get("model") or ""), prices) == provider]


def estimate_reference(base: Path, rec: Record, prices: Prices, now: datetime) -> list[str]:
    """What an estimate starts from: per role its plan, its limit now and the spend of past
    tasks on the same plan."""
    plans, rates = plans_and_rates()
    lines = []
    for name in (n for n in ROLE_ORDER if n in rec.roles):
        role = rec.roles[name]
        plan = role_plan(role, prices, plans, rates)
        if not isinstance(plan, Plan):
            lines.append(f"{name}: {plan}")
            continue
        sync_week_pct(role, plan)
        past = sorted(past_week_pcts(role_provider(role, prices), plan, prices, now))
        history = (f"past tasks ({len(past)}): median {subscription.fmt_pct(statistics.median(past))}"
                   f", p90 {subscription.fmt_pct(percentile_usd(past))}, max "
                   f"{subscription.fmt_pct(past[-1])} of the week" if past else "no past tasks")
        done = role.get("estimate")
        state = (f"estimated {done.get('at')}: {done.get('reason')}" if isinstance(done, dict)
                 else "not estimated yet")
        lines.append(f"{name} ({plan.title}): limit {plan.share(float(role['limit_week_pct']))}"
                     f"; {state}; {history}")
    lines.append(f"Set once per role: budget.py estimate --base {base} --role <role> --week-pct "
                 f"<n> --reason <why> (at most {subscription.fmt_pct(subscription.MAX_ESTIMATE_WEEK_PCT)}"
                 " of the week)")
    return lines


def set_estimate(base: Path, rec: Record, name: str, week_pct: float, reason: str,
                 prices: Prices, now: datetime) -> list[str]:
    """The task's own estimate of a role's budget, in percent of the week: once per role, up
    to MAX_ESTIMATE_WEEK_PCT, never on a stopped role and never below its spend."""
    role = rec.roles.get(name)
    if role is None:
        raise BudgetError(f"the task has no {name} budget yet: run budget.py show --create")
    if isinstance(role.get("estimate"), dict):
        raise BudgetError(f"the {name} budget was estimated at {role['estimate'].get('at')}; "
                          "only the user raises it now")
    if role.get("stopped"):
        raise BudgetError(f"the {name} is stopped; only the user's raise lifts it")
    if not reason.strip():
        raise BudgetError("an estimate needs its reason")
    if not 0 < week_pct <= subscription.MAX_ESTIMATE_WEEK_PCT:
        raise BudgetError(f"an estimate is above 0 and at most "
                          f"{subscription.fmt_pct(subscription.MAX_ESTIMATE_WEEK_PCT)} of the week")
    plans, rates = plans_and_rates()
    plan = role_plan(role, prices, plans, rates)
    if not isinstance(plan, Plan):
        raise BudgetError(plan)
    pct = subscription.round_pct(week_pct)
    cache = load_cache(base)
    used = plan.pct(Spend.priced(role_spend(base, name, role, cache, now), prices).usd)
    save_cache(base, cache)
    if pct <= used:
        raise BudgetError(f"the {name} used {plan.share(used)} already; estimate above it")
    usd = round(plan.api_usd(pct), 2)
    role.update(initial_week_pct=pct, limit_week_pct=pct, initial_usd=usd, limit_usd=usd,
                estimate={"at": iso(now), "week_pct": pct, "reason": reason.strip()})
    rec.save()
    return [f"Budget {name} ({plan.title}): limit {plan.share(pct)}, estimated: {reason.strip()}"]


def cmd_estimate(base: Path, name: str | None, week_pct: float | None,
                 reason: str | None) -> int:
    now = datetime.now(tz=UTC)
    try:
        if find_base(str(base)) != base.resolve():
            raise BudgetError(f"{base} is not a task worktree base")
        if (name is None) != (week_pct is None):
            raise BudgetError("give --role and --week-pct together, or neither")
        prices = Prices.load(PRICES_FILE)
        with Record.load(base, wait=SHOW_LOCK_WAIT_SECONDS) as rec:
            lines = (estimate_reference(base, rec, prices, now) if name is None or week_pct is None
                     else set_estimate(base, rec, name, week_pct, reason or "", prices, now))
    except BudgetError as exc:
        print(f"budget.py estimate: {exc}")
        return 1
    print("\n".join(lines))
    return 0


def cmd_plans(settings: list[str]) -> int:
    state = state_dir()
    try:
        plans = subscription.load_plans(state)
        for text in settings:
            provider, usd = subscription.parse_plan(text)
            plans[provider] = usd
        if settings:
            subscription.save_plans(state, plans)
    except subscription.PlanError as exc:
        print(f"budget.py plans: {exc}")
        return 1
    for provider in subscription.PROVIDERS:
        price = plans.get(provider)
        print(f"{subscription.label(provider)} plan: "
              + (f"${price:g}/mo" if price else "no price recorded"))
    return 0


def cmd_calibrate(providers: list[str]) -> int:
    now = datetime.now(tz=UTC)
    chosen = providers or sorted(subscription.load_plans(state_dir())) or list(subscription.PROVIDERS)
    try:
        rates = calibrate(chosen, now)
    except BudgetError as exc:
        print(f"budget.py calibrate: {exc}")
        return 1
    for provider in chosen:
        entry = rates["providers"].get(provider) or {}
        rate = entry.get("usd_per_pct")
        text = (f"week {subscription.fmt_pct(float(entry['used_pct']))} used, "
                f"${float(entry['api_usd']):.2f} at API prices on this machine → "
                f"${float(rate):.2f} per 1% of the week" if rate and "used_pct" in entry
                else "no rate")
        error = f" (last error: {entry['error']})" if entry.get("error") else ""
        print(f"{subscription.label(provider)}: {text}{error}")
    return 0


def cmd_hook(command: str, harness: str) -> int:
    """`check` or `prompt` for a harness hook: one JSON object out, exit 0 always."""
    fallback = ALLOW if command == "check" else {}
    try:
        payload = json.loads(sys.stdin.read() or "{}")
        answer = ((check if command == "check" else prompt)(payload, harness)
                  if isinstance(payload, dict) else fallback)
    except Exception as exc:  # noqa: BLE001 - a broken check must never block a session
        print(f"budget.py {command}: {type(exc).__name__}: {exc}", file=sys.stderr)
        answer = fallback
    print(json.dumps(answer, ensure_ascii=False))
    return 0


def cmd_show(base: Path, harness: str | None, create: bool) -> int:
    """`show` for the agent: its lines, or one error line; exit 0 always."""
    try:
        lines = show(base, harness, create)
    except BudgetError as exc:
        lines = [f"budget.py show: {exc}"]
    except Exception as exc:  # noqa: BLE001 - the agent reads one line, never a traceback
        lines = [f"budget.py show: {type(exc).__name__}: {exc}"]
    print("\n".join(lines))
    return 0


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(prog="budget.py", description=__doc__.splitlines()[0])
    commands = parser.add_subparsers(dest="command", required=True)
    seed = commands.add_parser("seed", help="add this machine's past tasks to the history")
    seed.add_argument("--write-defaults", action="store_true",
                      help="set default_task_usd of every priced model in the price table")
    for name, about in (("check", "decide on a tool call: hook payload on stdin"),
                        ("prompt", "act on a typed prompt: hook payload on stdin")):
        hook = commands.add_parser(name, help=about)
        hook.add_argument("--harness", choices=pair.KINDS, required=True)
    shown = commands.add_parser("show", help="print the budget line of each role of a task")
    shown.add_argument("--base", required=True, type=Path, help="the task worktree base")
    shown.add_argument("--create", action="store_true",
                       help="create the missing roles first (task new); never from task status")
    shown.add_argument("--harness", choices=pair.KINDS,
                       help="with --create: the harness of a single session whose launcher "
                            "recorded none")
    estimate = commands.add_parser(
        "estimate", help="the task's own estimate of a role's budget, in percent of the week; "
                         "without --role, what an estimate starts from")
    estimate.add_argument("--base", required=True, type=Path, help="the task worktree base")
    estimate.add_argument("--role", choices=ROLE_ORDER)
    estimate.add_argument("--week-pct", type=float, help="the budget in percent of the plan's week")
    estimate.add_argument("--reason", help="why the task needs that much, in one line")
    plans = commands.add_parser("plans", help="print or set the monthly price of each plan")
    plans.add_argument("--set", nargs="+", default=[], metavar="PROVIDER=USD",
                       help=f"the monthly price in USD; providers: {', '.join(subscription.PROVIDERS)}")
    calibrated = commands.add_parser("calibrate", help="read each plan's week and this "
                                                       "machine's spend in it; record the rate")
    calibrated.add_argument("--provider", action="append", choices=list(subscription.PROVIDERS),
                            default=[])
    args = parser.parse_args(argv)
    if args.command in ("check", "prompt"):
        return cmd_hook(args.command, args.harness)
    if args.command == "show":
        return cmd_show(args.base, args.harness, args.create)
    if args.command == "estimate":
        return cmd_estimate(args.base, args.role, args.week_pct, args.reason)
    if args.command == "plans":
        return cmd_plans(args.set)
    if args.command == "calibrate":
        return cmd_calibrate(args.provider)
    try:
        return cmd_seed(args.write_defaults)
    except BudgetError as exc:
        print(f"budget.py: {exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
