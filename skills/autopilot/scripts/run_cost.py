#!/usr/bin/env python3
"""The cost of autopilot runs from the harness records, and the prompt-cache state of a role worker.

Commands:
  warm   whether a worker's prompt cache is still warm: `<warm|cold> <id> idle <n>s window <m>s`
  runs   the spend of each role, idle re-writes, workers, fix rounds, review rejections and arm, per run
  ab     the two pilot arms side by side, with the verdict
  cache  the cache hit share of the first call after an idle gap, per harness, model and gap length

Records: Claude Code transcripts, the OpenCode store and Antigravity transcripts. Prices:
harness/model-prices.json. Warm windows: harness/prompt-cache.json.
"""

from __future__ import annotations

import argparse
import contextlib
import itertools
import json
import os
import re
import sqlite3
import statistics
import sys
from collections.abc import Iterable, Iterator, Mapping, Sequence
from dataclasses import dataclass, field, fields
from datetime import UTC, datetime
from pathlib import Path
from typing import Any

type Json = dict[str, Any]

REPO = Path(__file__).resolve().parents[3]
PRICES_FILE = REPO / "harness" / "model-prices.json"
WINDOWS_FILE = REPO / "harness" / "prompt-cache.json"
PER_MTOK = 1_000_000
CLAUDE, OPENCODE, ANTIGRAVITY = "claude-code", "opencode", "antigravity"
HARNESSES = (CLAUDE, OPENCODE, ANTIGRAVITY)
ROLES = ("autopilot-builder", "autopilot-qa", "autopilot-reviewer")
ALWAYS, CACHE_AWARE, BEFORE_PILOT = "always", "cache-aware", "before pilot"
ARMS = (ALWAYS, CACHE_AWARE)
MIN_RUNS = 10
TARGET_SAVING = 0.15
BUCKETS = (
    ("<1m", 60),
    ("1-3m", 180),
    ("3-5m", 300),
    ("5-10m", 600),
    ("10-30m", 1800),
    ("30-60m", 3600),
    (">60m", None),
)
WINDOW_EDGES = (1, 2, 3, 4, 5, 6, 10, 20, 30, 40, 50, 60, 75, 90, 120, 180, 360, 720, 1440)
HIT_SHARE = 0.5
WINDOW_HITS = 0.75
WINDOW_MIN_CALLS = 3
ID_RE = re.compile(r"[A-Za-z0-9_-]+")
ARM_RE = re.compile(r"^- continuation: (cache-aware|always)\b", re.MULTILINE)
SECTION_RE = re.compile(r"^### (.+?)\s*$", re.MULTILINE)
FIX_ITEM_RE = re.compile(r"\b(FIXED|OPEN)\b")
AGY_STEP = "PLANNER_RESPONSE"
PROVIDER_PREFIXES = (("claude-", "anthropic"), ("gpt-", "openai"), ("gemini-", "google"))


class RecordError(Exception):
    """A record or table that cannot be read."""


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

    @property
    def prompt(self) -> int:
        return self.input + self.cache_read + self.cache_write + self.cache_write_1h

    def usd(self, price: Mapping[str, float]) -> float:
        return (
            self.input * price["input"]
            + (self.output + self.reasoning) * price["output"]
            + self.cache_read * price["cache_read"]
        ) / PER_MTOK + self.write_usd(price)

    def write_usd(self, price: Mapping[str, float]) -> float:
        one_hour = price.get("cache_write_1h", price["cache_write"])
        return (self.cache_write * price["cache_write"] + self.cache_write_1h * one_hour) / PER_MTOK

    def cold_usd(self, price: Mapping[str, float]) -> float:
        """The extra cost of a call whose cache expired: the cache-write fee where the record has
        written tokens, else the lost cache discount on the uncached input (OpenAI and Google bill
        no write fee)."""
        if self.cache_write or self.cache_write_1h:
            return self.write_usd(price)
        return self.input * (price["input"] - price["cache_read"]) / PER_MTOK


@dataclass(frozen=True, slots=True, kw_only=True)
class Call:
    start: datetime
    end: datetime
    model: str
    usage: Usage

    @property
    def hit_share(self) -> float:
        prompt = self.usage.prompt
        return self.usage.cache_read / prompt if prompt else 0.0


@dataclass(frozen=True, slots=True, kw_only=True)
class Worker:
    harness: str
    ident: str
    role: str
    calls: list[Call] = field(default_factory=list)


class Prices:
    """The USD per million tokens of each model (harness/model-prices.json)."""

    def __init__(self, models: Mapping[str, Json]) -> None:
        self.models = models

    @classmethod
    def load(cls) -> Prices:
        try:
            table = json.loads(PRICES_FILE.read_text(encoding="utf-8"))
        except (OSError, ValueError) as exc:
            raise RecordError(f"cannot read the price table {PRICES_FILE}: {exc}") from exc
        return cls(table.get("models") or {})

    def _priced(self, name: str) -> Json | None:
        seen = set()
        while name in self.models and name not in seen:
            seen.add(name)
            entry = self.models[name]
            if "price_of" not in entry:
                return entry
            name = entry["price_of"]
        return None

    def price_for(self, model: str) -> Json:
        """The price of a model; a model with no price is priced as the most expensive model of
        its provider, which can only over-count."""
        short = model.partition("/")[2] or model
        for name in (model, short):
            found = self._priced(name)
            if found:
                return found
        provider = prefix_provider(short)
        priced = {k: v for k, v in self.models.items() if "output" in v}
        pool = {k: v for k, v in priced.items() if v.get("provider") == provider} or priced
        return pool[max(pool, key=lambda k: pool[k]["output"])]

    def provider_of(self, model: str) -> str:
        short = model.partition("/")[2] or model
        for name in (model, short):
            found = self._priced(name)
            if found and found.get("provider"):
                return str(found["provider"])
        return prefix_provider(short)


def prefix_provider(model: str) -> str:
    return next((provider for prefix, provider in PROVIDER_PREFIXES if model.startswith(prefix)), "unknown")


@dataclass(frozen=True, slots=True, kw_only=True)
class Window:
    ttl_seconds: int
    warm_seconds: int


class Windows:
    """The measured prompt-cache window of each harness and provider (harness/prompt-cache.json)."""

    def __init__(self, harnesses: Mapping[str, Json]) -> None:
        self.harnesses = harnesses

    @classmethod
    def load(cls) -> Windows:
        try:
            table = json.loads(WINDOWS_FILE.read_text(encoding="utf-8"))
        except (OSError, ValueError) as exc:
            raise RecordError(f"cannot read the window table {WINDOWS_FILE}: {exc}") from exc
        return cls(table.get("harnesses") or {})

    def window(self, harness: str, provider: str) -> Window | None:
        entry = self.harnesses.get(harness) or {}
        if "providers" in entry:
            entry = entry["providers"].get(provider) or {}
        if "warm_seconds" not in entry:
            return None
        return Window(
            ttl_seconds=int(entry.get("ttl_seconds", entry["warm_seconds"])),
            warm_seconds=int(entry["warm_seconds"]),
        )


def parse_time(value: object) -> datetime | None:
    if not isinstance(value, str):
        return None
    try:
        parsed = datetime.fromisoformat(value)
    except ValueError:
        return None
    return parsed if parsed.tzinfo else parsed.replace(tzinfo=UTC)


def from_millis(value: object) -> datetime | None:
    return datetime.fromtimestamp(value / 1000, tz=UTC) if isinstance(value, int | float) else None


def json_lines(path: Path, mark: bytes) -> Iterator[Json]:
    try:
        with path.open("rb") as f:
            for raw in f:
                if mark not in raw:
                    continue
                try:
                    line = json.loads(raw)
                except ValueError:
                    continue
                if isinstance(line, dict):
                    yield line
    except FileNotFoundError:
        return


def member(raw: Mapping[str, object], key: str) -> Json:
    value = raw.get(key)
    return value if isinstance(value, dict) else {}


def count(raw: Mapping[str, object], key: str) -> int:
    value = raw.get(key)
    return int(value) if isinstance(value, int | float) else 0


def claude_projects() -> Path:
    return Path(os.environ.get("CLAUDE_CONFIG_DIR") or Path.home() / ".claude") / "projects"


def claude_calls(path: Path) -> list[Call]:
    calls: list[Call] = []
    seen: set[str] = set()
    for line in json_lines(path, b'"usage"'):
        message = line.get("message")
        if line.get("type") != "assistant" or not isinstance(message, dict):
            continue
        usage, at = message.get("usage"), parse_time(line.get("timestamp"))
        if not isinstance(usage, dict) or at is None:
            continue
        ident = message.get("id")
        if isinstance(ident, str):
            if ident in seen:
                continue
            seen.add(ident)
        one_hour = count(member(usage, "cache_creation"), "ephemeral_1h_input_tokens")
        calls.append(
            Call(
                start=at,
                end=at,
                model=str(message.get("model") or ""),
                usage=Usage(
                    input=count(usage, "input_tokens"),
                    output=count(usage, "output_tokens"),
                    cache_read=count(usage, "cache_read_input_tokens"),
                    cache_write=max(count(usage, "cache_creation_input_tokens") - one_hour, 0),
                    cache_write_1h=one_hour,
                ),
            )
        )
    return calls


def claude_role(transcript: Path) -> str:
    meta = transcript.with_name(f"{transcript.stem}.meta.json")
    try:
        data = json.loads(meta.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return "unknown"
    return str(data.get("agentType") or "unknown") if isinstance(data, dict) else "unknown"


def claude_workers(base: Path) -> list[Worker]:
    folder = claude_projects() / re.sub(r"[/.]", "-", str(base))
    return [
        Worker(
            harness=CLAUDE,
            ident=path.stem.removeprefix("agent-"),
            role=claude_role(path),
            calls=claude_calls(path),
        )
        for path in sorted(folder.glob("*/subagents/agent-*.jsonl"))
    ]


def claude_worker_calls(worker: str) -> list[Call]:
    calls: list[Call] = []
    for path in claude_projects().glob(f"*/*/subagents/agent-{worker}.jsonl"):
        calls += claude_calls(path)
    return calls


def opencode_store() -> Path:
    data = os.environ.get("XDG_DATA_HOME") or Path.home() / ".local" / "share"
    return Path(data) / "opencode" / "opencode.db"


@contextlib.contextmanager
def opencode() -> Iterator[sqlite3.Connection | None]:
    path = opencode_store()
    if not path.is_file():
        yield None
        return
    try:
        con = sqlite3.connect(f"file:{path}?mode=ro", uri=True, timeout=5)
    except sqlite3.Error as exc:
        raise RecordError(f"cannot open the OpenCode store {path}: {exc}") from exc
    try:
        yield con
    finally:
        con.close()


def tables(con: sqlite3.Connection) -> set[str]:
    return {row[0] for row in con.execute("SELECT name FROM sqlite_master WHERE type = 'table'")}


def opencode_call(raw: str) -> Call | None:
    try:
        data = json.loads(raw)
    except ValueError:
        return None
    if not isinstance(data, dict):
        return None
    model = member(data, "model")
    provider = model.get("providerID") or data.get("providerID") or ""
    name = model.get("id") or data.get("modelID") or ""
    times = member(data, "time")
    start = from_millis(times.get("created"))
    if start is None:
        return None
    tokens = member(data, "tokens")
    cached = member(tokens, "cache")
    return Call(
        start=start,
        end=from_millis(times.get("completed")) or start,
        model=f"{provider}/{name}" if provider else str(name),
        usage=Usage(
            input=count(tokens, "input"),
            output=count(tokens, "output"),
            reasoning=count(tokens, "reasoning"),
            cache_read=count(cached, "read"),
            cache_write=count(cached, "write"),
        ),
    )


def opencode_calls(con: sqlite3.Connection, session: str, known: set[str]) -> list[Call]:
    """The assistant messages of a session: the OpenCode 2 table, else the OpenCode 1 one, which
    can hold the same messages again."""
    rows: list[tuple[str]] = []
    try:
        if "session_message" in known:
            rows = con.execute(
                "SELECT data FROM session_message WHERE session_id = ? AND type = 'assistant' "
                "ORDER BY time_created, seq",
                (session,),
            ).fetchall()
        if not rows and "message" in known:
            rows = con.execute(
                "SELECT data FROM message WHERE session_id = ? "
                "AND json_extract(data, '$.role') = 'assistant' ORDER BY time_created",
                (session,),
            ).fetchall()
    except sqlite3.Error as exc:
        raise RecordError(f"cannot read the messages of OpenCode session {session}: {exc}") from exc
    return [call for (raw,) in rows if (call := opencode_call(raw)) is not None]


def opencode_sessions(con: sqlite3.Connection, known: set[str]) -> dict[str, tuple[str, str, str]]:
    """Session id → (parent id, directory, agent), from the OpenCode 1 and 2 session tables."""
    sessions: dict[str, tuple[str, str, str]] = {}
    for table in ("session", "session_v2"):
        if table not in known:
            continue
        try:
            rows = con.execute(
                f"SELECT id, coalesce(parent_id, ''), directory, coalesce(agent, '') FROM {table}"
            ).fetchall()
        except sqlite3.Error as exc:
            raise RecordError(f"cannot read the OpenCode {table} table: {exc}") from exc
        for ident, parent, directory, agent in rows:
            sessions.setdefault(ident, (parent, directory, agent))
    return sessions


def inside(directory: str, base: Path) -> bool:
    root = str(base)
    return directory == root or directory.startswith(f"{root}/")


def opencode_workers(base: Path) -> list[Worker]:
    with opencode() as con:
        if con is None:
            return []
        known = tables(con)
        return [
            Worker(
                harness=OPENCODE,
                ident=ident,
                role=agent or "unknown",
                calls=opencode_calls(con, ident, known),
            )
            for ident, (parent, directory, agent) in sorted(opencode_sessions(con, known).items())
            if parent and inside(directory, base)
        ]


def opencode_worker_calls(worker: str) -> list[Call]:
    with opencode() as con:
        return [] if con is None else opencode_calls(con, worker, tables(con))


def agy_brain() -> Path:
    return Path(os.environ.get("AGY_DATA_DIR") or Path.home() / ".gemini" / "antigravity-cli") / "brain"


def agy_calls(conversation: str) -> list[Call]:
    """Antigravity counts the cached part outside `input_tokens`: on the measured records the cache
    read is larger than the input in 5971 of 6015 cached steps."""
    path = agy_brain() / conversation / ".system_generated" / "logs" / "transcript_full.jsonl"
    calls = []
    for line in json_lines(path, AGY_STEP.encode()):
        at = parse_time(line.get("created_at"))
        if line.get("type") != AGY_STEP or at is None:
            continue
        calls.append(
            Call(
                start=at,
                end=at,
                model=str(line.get("model") or ""),
                usage=Usage(
                    input=count(line, "input_tokens"),
                    output=count(line, "output_tokens"),
                    cache_read=count(line, "cache_read_tokens"),
                ),
            )
        )
    return calls


def agy_workers(base: Path) -> list[Worker]:
    try:
        parent = (base / "run" / "agy-session").read_text(encoding="utf-8").strip()
    except FileNotFoundError:
        return []
    if not ID_RE.fullmatch(parent):
        return []
    workers = []
    for path in sorted((agy_brain() / parent / ".system_generated" / "subagents").glob("*.json")):
        try:
            data = json.loads(path.read_text(encoding="utf-8"))
        except (OSError, ValueError):
            continue
        if not isinstance(data, dict):
            continue
        child = data.get("conversationId")
        if not isinstance(child, str) or not ID_RE.fullmatch(child):
            continue
        descriptor = member(data, "subagentDescriptor")
        workers.append(
            Worker(
                harness=ANTIGRAVITY,
                ident=child,
                role=str(descriptor.get("typeName") or "unknown"),
                calls=agy_calls(child),
            )
        )
    return workers


def run_workers(base: Path) -> list[Worker]:
    return [*claude_workers(base), *opencode_workers(base), *agy_workers(base)]


def call_provider(harness: str, call: Call, prices: Prices) -> str:
    if harness == CLAUDE:
        return "anthropic"
    if harness == OPENCODE and "/" in call.model:
        return call.model.partition("/")[0]
    return prices.provider_of(call.model)


def rewrite_usd(worker: Worker, prices: Prices, windows: Windows) -> float:
    """The extra cost of each call that follows a gap longer than the cache lives (`Usage.cold_usd`)."""
    total = 0.0
    calls = sorted(worker.calls, key=lambda c: c.start)
    for prev, cur in itertools.pairwise(calls):
        window = windows.window(worker.harness, call_provider(worker.harness, cur, prices))
        if window is not None and (cur.start - prev.end).total_seconds() > window.ttl_seconds:
            total += cur.usage.cold_usd(prices.price_for(cur.model))
    return total


def sections(text: str) -> dict[str, str]:
    found: dict[str, str] = {}
    heads = list(SECTION_RE.finditer(text))
    for head, after in zip(heads, [*heads[1:], None]):
        found.setdefault(head.group(1), text[head.end() : after.start() if after else len(text)])
    return found


def reports(base: Path, role: str) -> list[dict[str, str]]:
    return [
        sections(path.read_text(encoding="utf-8"))
        for path in sorted((base / "run").glob(f"{role}-*.md"))
        if re.fullmatch(rf"{role}-\d+\.md", path.name)
    ]


def fix_rounds(base: Path) -> int:
    return sum(1 for report in reports(base, "builder") if FIX_ITEM_RE.search(report.get("Failures", "")))


def rejections(base: Path) -> int:
    return sum(
        1
        for report in reports(base, "reviewer")
        if report.get("Verdict", "").strip().upper().startswith("FAIL")
    )


def arm(base: Path) -> str:
    try:
        found = ARM_RE.search((base / "run" / "run-log.md").read_text(encoding="utf-8"))
    except FileNotFoundError:
        return BEFORE_PILOT
    return found.group(1) if found else BEFORE_PILOT


def run_report(base: Path, prices: Prices, windows: Windows) -> Json:
    roles = {role: {"spend": 0.0, "rewrite": 0.0, "workers": 0} for role in ROLES}
    for worker in run_workers(base):
        if worker.role not in roles:
            continue
        stats = roles[worker.role]
        stats["workers"] += 1
        stats["spend"] += sum(call.usage.usd(prices.price_for(call.model)) for call in worker.calls)
        stats["rewrite"] += rewrite_usd(worker, prices, windows)
    return {
        "run": base.name,
        "base": str(base),
        "arm": arm(base),
        "fix_rounds": fix_rounds(base),
        "rejections": rejections(base),
        "spend": sum(stats["spend"] for stats in roles.values()),
        "roles": roles,
    }


def run_reports(bases: Iterable[str]) -> list[Json]:
    prices, windows = Prices.load(), Windows.load()
    return [run_report(Path(base).resolve(), prices, windows) for base in bases]


def parse_now(value: str) -> datetime:
    parsed = parse_time(value)
    if parsed is None:
        raise argparse.ArgumentTypeError(f"not an ISO 8601 time: {value!r}")
    return parsed


def worker_id(value: str) -> str:
    if not ID_RE.fullmatch(value):
        raise argparse.ArgumentTypeError(f"not a worker id: {value!r}")
    return value


def worker_calls(harness: str, worker: str) -> list[Call]:
    if harness == CLAUDE:
        return claude_worker_calls(worker)
    if harness == OPENCODE:
        return opencode_worker_calls(worker)
    return agy_calls(worker)


def cmd_warm(harness: str, worker: str, now: datetime | None) -> int:
    calls = worker_calls(harness, worker)
    if not calls:
        print(f"cold {worker} no record")
        return 0
    prices = Prices.load()
    last = max(calls, key=lambda c: c.end)
    provider = call_provider(harness, last, prices)
    window = Windows.load().window(harness, provider)
    if window is None:
        print(f"cold {worker} no window for {harness}/{provider}")
        return 0
    idle = max(int(((now or datetime.now(tz=UTC)) - last.end).total_seconds()), 0)
    state = "warm" if idle < window.warm_seconds else "cold"
    print(f"{state} {worker} idle {idle}s window {window.warm_seconds}s")
    return 0


def usd_text(value: float) -> str:
    return f"${value:.2f}"


def cmd_runs(bases: Sequence[str], as_json: bool) -> int:
    runs = run_reports(bases)
    if as_json:
        print(json.dumps(runs, indent=1))
        return 0
    print(
        f"{'run':<12} {'arm':<13} {'builder':>9} {'qa':>9} {'reviewer':>9} {'re-writes':>9} "
        f"{'workers':>7} {'fixes':>5} {'rejects':>7}"
    )
    for run in runs:
        roles = run["roles"]
        workers = "/".join(str(roles[role]["workers"]) for role in ROLES)
        rewrites = sum(roles[role]["rewrite"] for role in ROLES)
        print(
            f"{run['run']:<12} {run['arm']:<13} "
            + " ".join(f"{usd_text(roles[role]['spend']):>9}" for role in ROLES)
            + f" {usd_text(rewrites):>9} {workers:>7} {run['fix_rounds']:>5} {run['rejections']:>7}"
        )
    return 0


def arm_stats(runs: Sequence[Json]) -> Json:
    spends = [run["spend"] for run in runs]
    return {
        "runs": len(runs),
        "spend_mean": statistics.fmean(spends) if spends else 0.0,
        "spend_median": statistics.median(spends) if spends else 0.0,
        "fix_rounds": statistics.fmean(run["fix_rounds"] for run in runs) if runs else 0.0,
        "rejections": statistics.fmean(run["rejections"] for run in runs) if runs else 0.0,
    }


def verdict(arms: Mapping[str, Json]) -> tuple[str, str]:
    old, new = arms[ALWAYS], arms[CACHE_AWARE]
    if old["runs"] < MIN_RUNS or new["runs"] < MIN_RUNS:
        return (
            "not enough runs",
            f"{old['runs']} always and {new['runs']} cache-aware runs; {MIN_RUNS} per arm needed",
        )
    change = new["spend_mean"] / old["spend_mean"] - 1 if old["spend_mean"] else 0.0
    detail = (
        f"spend {change:+.1%} (target -{TARGET_SAVING:.0%}), fix rounds {old['fix_rounds']:.2f} -> "
        f"{new['fix_rounds']:.2f}, rejections {old['rejections']:.2f} -> {new['rejections']:.2f}"
    )
    failed = [
        name
        for name, bad in (
            ("spend", -change < TARGET_SAVING - 1e-9),
            ("fix rounds", new["fix_rounds"] > old["fix_rounds"]),
            ("rejections", new["rejections"] > old["rejections"]),
        )
        if bad
    ]
    if failed:
        return "fail", f"{', '.join(failed)} missed: {detail}"
    return "success", detail


def cmd_ab(bases: Sequence[str], as_json: bool) -> int:
    runs = run_reports(bases)
    arms = {name: arm_stats([run for run in runs if run["arm"] == name]) for name in ARMS}
    outcome, reason = verdict(arms)
    left_out = sum(1 for run in runs if run["arm"] == BEFORE_PILOT)
    if as_json:
        print(
            json.dumps(
                {"verdict": outcome, "reason": reason, "arms": arms, "before_pilot": left_out}, indent=1
            )
        )
        return 0
    print(
        f"{'arm':<12} {'runs':>5} {'spend mean':>11} {'spend median':>13} {'fix rounds':>11} {'rejections':>11}"
    )
    for name, stats in arms.items():
        print(
            f"{name:<12} {stats['runs']:>5} {usd_text(stats['spend_mean']):>11} "
            f"{usd_text(stats['spend_median']):>13} {stats['fix_rounds']:>11.2f} {stats['rejections']:>11.2f}"
        )
    if left_out:
        print(f"left out: {left_out} runs from before the pilot")
    print(f"verdict: {outcome} — {reason}")
    return 0


def bucket(gap: float) -> str:
    return next(name for name, limit in BUCKETS if limit is None or gap < limit)


def idle_calls(bases: Sequence[str]) -> list[tuple[str, str, float, float]]:
    """(harness, model, idle seconds before the call, hit share) of every subagent call after its first."""
    found = []
    for base in bases:
        for worker in run_workers(Path(base).resolve()):
            calls = sorted(worker.calls, key=lambda c: c.start)
            for prev, cur in itertools.pairwise(calls):
                idle = max((cur.start - prev.end).total_seconds(), 0.0)
                found.append((worker.harness, cur.model, idle, cur.hit_share))
    return found


def window_seconds(rows: Sequence[tuple[int, int, list[float]]]) -> int:
    """The end of the last gap bucket before the first one in which fewer than WINDOW_HITS of the calls
    still hit. A bucket with fewer than WINDOW_MIN_CALLS calls neither ends nor cuts the window."""
    end = 0
    for _low, high, shares in rows:
        if len(shares) < WINDOW_MIN_CALLS:
            continue
        if sum(share > HIT_SHARE for share in shares) < WINDOW_HITS * len(shares):
            return end
        end = high * 60
    return end


def print_windows(found: Sequence[tuple[str, str, float, float]]) -> None:
    shares: dict[tuple[str, str], dict[int, list[float]]] = {}
    for harness, model, idle, share in found:
        minutes = idle / 60
        if minutes >= WINDOW_EDGES[0]:
            low = max(edge for edge in WINDOW_EDGES if edge <= minutes)
            shares.setdefault((harness, model), {}).setdefault(low, []).append(share)
    for (harness, model), by_low in sorted(shares.items()):
        rows = []
        for low in sorted(by_low):
            later = [edge for edge in WINDOW_EDGES if edge > low]
            high = later[0] if later else low
            label = f"{low}-{high}m" if later else f">{low}m"
            hits = sum(share > HIT_SHARE for share in by_low[low])
            print(
                f"gap {harness} {model} {label} {len(by_low[low])} calls {hits * 100 / len(by_low[low]):.0f}% hit"
            )
            rows.append((low, high, by_low[low]))
        print(f"window {harness} {model} ttl {window_seconds(rows)}s")


def cmd_cache(bases: Sequence[str], windows: bool) -> int:
    found = idle_calls(bases)
    shares: dict[tuple[str, str, str], list[float]] = {}
    for harness, model, idle, share in found:
        shares.setdefault((harness, model, bucket(idle)), []).append(share)
    order = [name for name, _ in BUCKETS]
    print("harness model gap calls median-hit-share")
    for harness, model, gap in sorted(shares, key=lambda k: (k[0], k[1], order.index(k[2]))):
        found_shares = shares[(harness, model, gap)]
        print(f"{harness} {model} {gap} {len(found_shares)} {statistics.median(found_shares) * 100:.1f}%")
    if windows:
        print_windows(found)
    return 0


def extract_outcome(
    base: Path,
    *,
    harness: str,
    worker: str | None = None,
    role: str | None = None,
    decision_id: str = "",
    run_id: str = "",
    task_domain: str = "",
    phase: str = "",
    retries: int = 0,
    review_rejected: bool = False,
    succeeded: bool = True,
    workspace_base: str = "",
) -> Json:
    prices = Prices.load()
    calls: list[Call] = []
    if worker:
        calls = worker_calls(harness, worker)
    else:
        for w in run_workers(base):
            if w.harness != harness:
                continue
            if role and w.role != role:
                continue
            calls.extend(w.calls)
    tokens_in = sum(c.usage.input for c in calls)
    tokens_out = sum(c.usage.output + c.usage.reasoning for c in calls)
    cache_read = sum(c.usage.cache_read for c in calls)
    cache_write = sum(c.usage.cache_write + c.usage.cache_write_1h for c in calls)
    cost_usd = round(sum(c.usage.usd(prices.price_for(c.model)) for c in calls), 6)
    if calls:
        starts = [c.start for c in calls]
        ends = [c.end for c in calls]
        duration_s = max(0, int((max(ends) - min(starts)).total_seconds()))
        last = max(calls, key=lambda c: c.end)
        model = last.model
        provider = call_provider(harness, last, prices)
    else:
        duration_s = 0
        model = ""
        provider = "anthropic" if harness == CLAUDE else ("google" if harness == ANTIGRAVITY else "")
    return {
        "decision_id": decision_id,
        "workspace_base": workspace_base,
        "run_id": run_id or base.name,
        "harness": harness,
        "provider": provider,
        "model": model,
        "task_domain": task_domain,
        "phase": phase,
        "tokens_in": tokens_in,
        "tokens_out": tokens_out,
        "cache_read": cache_read,
        "cache_write": cache_write,
        "cost_usd": cost_usd,
        "duration_s": duration_s,
        "retries": max(0, retries),
        "review_rejected": review_rejected,
        "succeeded": succeeded,
    }


def cmd_outcome(args: argparse.Namespace) -> int:
    payload = extract_outcome(
        Path(args.base).resolve(),
        harness=args.harness,
        worker=args.worker,
        role=args.role,
        decision_id=args.decision_id,
        run_id=args.run_id,
        task_domain=args.task_domain,
        phase=args.phase,
        retries=args.retries,
        review_rejected=args.review_rejected,
        succeeded=not args.failed,
        workspace_base=args.workspace_base,
    )
    if args.record:
        sys.path.insert(0, str(REPO / "harness"))
        import model_eval

        row = model_eval.record_outcome(payload, path=args.ledger)
        print(json.dumps(row, indent=2))
        return 0
    print(json.dumps(payload, indent=2))
    return 0


def parser() -> argparse.ArgumentParser:
    root = argparse.ArgumentParser(
        prog="run_cost.py", description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    commands = root.add_subparsers(dest="command", required=True)

    warm = commands.add_parser("warm", help="whether a worker's prompt cache is still warm")
    warm.add_argument("--harness", required=True, choices=HARNESSES)
    warm.add_argument("--worker", required=True, type=worker_id)
    warm.add_argument("--now", type=parse_now, help="the current time, ISO 8601 (default: now)")

    for name, text in (
        ("runs", "the cost report of each run"),
        ("ab", "the A/B comparison of the pilot arms"),
    ):
        command = commands.add_parser(name, help=text)
        command.add_argument("bases", nargs="+", metavar="RUN_BASE")
        command.add_argument("--json", action="store_true")

    cache = commands.add_parser("cache", help="the cache hit share by idle gap")
    cache.add_argument("bases", nargs="+", metavar="RUN_BASE")
    cache.add_argument(
        "--windows",
        action="store_true",
        help="add the share of calls that still hit per finer gap, and the window of each model",
    )

    outcome = commands.add_parser("outcome", help="extract per-mission tokens and cost for model-eval ledger")
    outcome.add_argument("--base", required=True, help="run base directory")
    outcome.add_argument("--harness", required=True, choices=HARNESSES)
    outcome.add_argument("--worker", default=None, type=worker_id)
    outcome.add_argument("--role", default=None)
    outcome.add_argument("--decision-id", default="")
    outcome.add_argument("--run-id", default="")
    outcome.add_argument("--task-domain", default="")
    outcome.add_argument("--phase", default="")
    outcome.add_argument("--workspace-base", default="")
    outcome.add_argument("--retries", type=int, default=0)
    outcome.add_argument("--review-rejected", action="store_true")
    outcome.add_argument("--failed", action="store_true")
    outcome.add_argument("--record", action="store_true", help="append outcome row to decisions.jsonl")
    outcome.add_argument("--ledger", type=Path, default=None)
    return root


def main(argv: Sequence[str] | None = None) -> int:
    args = parser().parse_args(argv)
    try:
        if args.command == "warm":
            return cmd_warm(args.harness, args.worker, args.now)
        if args.command == "runs":
            return cmd_runs(args.bases, args.json)
        if args.command == "ab":
            return cmd_ab(args.bases, args.json)
        if args.command == "outcome":
            return cmd_outcome(args)
        return cmd_cache(args.bases, args.windows)
    except RecordError as exc:
        print(f"run_cost.py: {exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
