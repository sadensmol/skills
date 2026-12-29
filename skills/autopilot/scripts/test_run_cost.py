"""Tests for the run cost script. Run: python3 -m unittest -v skills/autopilot/scripts/test_run_cost.py"""
import contextlib
import io
import json
import os
import re
import shutil
import sqlite3
import sys
import tempfile
import unittest
import unittest.mock
import uuid
from collections.abc import Sequence
from dataclasses import dataclass
from datetime import UTC, datetime, timedelta
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import run_cost  # noqa: E402

REPO = HERE.parents[2]
PRICES_FILE = REPO / "harness" / "model-prices.json"
WINDOWS_FILE = REPO / "harness" / "prompt-cache.json"
PER_MTOK = 1_000_000
NOW = datetime(2026, 12, 22, 12, 0, tzinfo=UTC)
CLAUDE_MODEL = "claude-sonnet-5-5"
OPENCODE_PROVIDER = "openai"
OPENCODE_MODEL = "gpt-6.1-sol"
AGY_MODEL = "gemini-4-neon-high"
AGY_PROVIDER = "google"
BUILDER, QA, REVIEWER = "autopilot-builder", "autopilot-qa", "autopilot-reviewer"
USD = 0.005
SHARE = 0.5
WARM_LINE = r"^(warm|cold) {worker} idle (\d+)s window (\d+)s$"
CACHE_LINE = re.compile(
    r"^(?P<harness>\S+)\s+(?P<model>\S+)\s+(?P<bucket><1m|1-3m|3-5m|5-10m|10-30m|30-60m|>60m)"
    r"\s+(?P<calls>\d+)\s+(?P<share>\d+(?:\.\d+)?)%\s*$")
VERDICT_LINE = re.compile(r"^verdict: (success|fail|not enough runs)\b(.*)$", re.MULTILINE)


@dataclass(frozen=True, slots=True, kw_only=True)
class Call:
    at: datetime
    took: int = 0
    input: int = 0
    output: int = 0
    cache_read: int = 0
    cache_write: int = 0


def iso(when: datetime) -> str:
    return when.isoformat().replace("+00:00", "Z")


def millis(when: datetime) -> int:
    return int(when.timestamp() * 1000)


def price(model: str) -> dict:
    models = json.loads(PRICES_FILE.read_text(encoding="utf-8"))["models"]
    entry = models[model]
    while "price_of" in entry:
        entry = models[entry["price_of"]]
    return entry


def usd(model: str, *calls: Call) -> float:
    rate = price(model)
    return sum(call.input * rate["input"] + call.output * rate["output"]
               + call.cache_read * rate["cache_read"] + call.cache_write * rate["cache_write"]
               for call in calls) / PER_MTOK


def run_cli(*argv: str) -> tuple[int, str]:
    out = io.StringIO()
    with contextlib.redirect_stdout(out), contextlib.redirect_stderr(io.StringIO()):
        try:
            code = run_cost.main(list(argv))
        except SystemExit as exc:
            code = exc.code if isinstance(exc.code, int) else 1
    return code, out.getvalue()


class Records:
    """The harness records and run folders of one test, in a temp folder."""

    def __init__(self, root: Path) -> None:
        self.root = root
        self.projects = root / "claude" / "projects"
        self.store = root / "data" / "opencode" / "opencode.db"
        self.brain = root / "agy" / "brain"
        self.runs = root / ".autopilot-runs"
        self.seq: dict[str, int] = {}
        self.projects.mkdir(parents=True)
        self.brain.mkdir(parents=True)
        self.store.parent.mkdir(parents=True)
        with contextlib.closing(sqlite3.connect(self.store)) as con:
            con.executescript("""
                CREATE TABLE session (id text PRIMARY KEY, project_id text NOT NULL,
                  workspace_id text, parent_id text, slug text NOT NULL, directory text NOT NULL,
                  path text, title text NOT NULL, version text NOT NULL, share_url text,
                  summary_additions integer, summary_deletions integer, summary_files integer,
                  summary_diffs text, metadata text, cost real DEFAULT 0 NOT NULL,
                  tokens_input integer DEFAULT 0 NOT NULL, tokens_output integer DEFAULT 0 NOT NULL,
                  tokens_reasoning integer DEFAULT 0 NOT NULL,
                  tokens_cache_read integer DEFAULT 0 NOT NULL,
                  tokens_cache_write integer DEFAULT 0 NOT NULL, revert text, permission text,
                  agent text, model text, time_created integer NOT NULL,
                  time_updated integer NOT NULL, time_compacting integer, time_archived integer);
                CREATE TABLE session_message (id text PRIMARY KEY, session_id text NOT NULL,
                  type text NOT NULL, seq integer NOT NULL, time_created integer NOT NULL,
                  time_updated integer NOT NULL, data text NOT NULL);
                CREATE TABLE message (id text PRIMARY KEY, session_id text NOT NULL,
                  time_created integer NOT NULL, time_updated integer NOT NULL, data text NOT NULL);
            """)
            con.commit()

    def env(self) -> dict[str, str]:
        return {"CLAUDE_CONFIG_DIR": str(self.root / "claude"),
                "XDG_DATA_HOME": str(self.root / "data"),
                "AGY_DATA_DIR": str(self.root / "agy")}

    def run_base(self, key: str, arm: str | None = None) -> Path:
        base = self.runs / key
        (base / "run").mkdir(parents=True)
        lines = ["# Run log", "- setup: repo skills (default main), manual-QA: no, HEAD 48050c4"]
        if arm is not None:
            parity = "even" if arm == "cache-aware" else "odd"
            lines.append(f"- continuation: {arm} (pilot arm by issue number 190: {parity})")
        lines.append("- mission started: builder plan")
        (base / "run" / "run-log.md").write_text("\n".join(lines) + "\n", encoding="utf-8")
        return base

    def claude_folder(self, base: Path) -> Path:
        return self.projects / re.sub(r"[/.]", "-", str(base))

    def claude_lines(self, model: str, ident: str, calls: Sequence[Call], repeat: int) -> list[str]:
        lines = []
        for n, call in enumerate(calls):
            line = json.dumps({
                "type": "assistant", "timestamp": iso(call.at),
                "message": {"id": f"msg_{ident}_{n}", "model": model, "role": "assistant",
                            "usage": {"input_tokens": call.input,
                                      "cache_creation_input_tokens": call.cache_write,
                                      "cache_read_input_tokens": call.cache_read,
                                      "output_tokens": call.output,
                                      "cache_creation": {
                                          "ephemeral_5m_input_tokens": call.cache_write,
                                          "ephemeral_1h_input_tokens": 0}}}})
            lines += [line] * repeat
        lines.append(json.dumps({"type": "user", "timestamp": iso(calls[-1].at + timedelta(seconds=20)),
                                 "message": {"role": "user", "content": "tool result"}}))
        return lines

    def claude_main(self, base: Path, session: str, calls: Sequence[Call]) -> None:
        folder = self.claude_folder(base)
        folder.mkdir(parents=True, exist_ok=True)
        (folder / f"{session}.jsonl").write_text(
            "\n".join(self.claude_lines(CLAUDE_MODEL, session, calls, 1)) + "\n", encoding="utf-8")

    def claude_worker(self, base: Path, session: str, agent: str, role: str,
                      calls: Sequence[Call], repeat: int = 1) -> None:
        folder = self.claude_folder(base) / session / "subagents"
        folder.mkdir(parents=True, exist_ok=True)
        (folder / f"agent-{agent}.meta.json").write_text(
            json.dumps({"agentType": role, "model": CLAUDE_MODEL}), encoding="utf-8")
        (folder / f"agent-{agent}.jsonl").write_text(
            "\n".join(self.claude_lines(CLAUDE_MODEL, agent, calls, repeat)) + "\n", encoding="utf-8")

    def opencode_session(self, sid: str, directory: Path, agent: str, parent: str | None = None) -> None:
        with contextlib.closing(sqlite3.connect(self.store)) as con:
            con.execute(
                "INSERT INTO session (id, project_id, parent_id, slug, directory, title, version, "
                "agent, model, time_created, time_updated) VALUES (?, 'p1', ?, ?, ?, ?, '1.0', ?, ?, ?, ?)",
                (sid, parent, sid, str(directory), sid, agent,
                 json.dumps({"id": OPENCODE_MODEL, "providerID": OPENCODE_PROVIDER}),
                 millis(NOW - timedelta(days=1)), millis(NOW)))
            con.commit()

    def opencode_calls(self, sid: str, calls: Sequence[Call], provider: str = OPENCODE_PROVIDER) -> None:
        with contextlib.closing(sqlite3.connect(self.store)) as con:
            for call in calls:
                seq = self.seq.get(sid, 0)
                self.seq[sid] = seq + 1
                done = call.at + timedelta(seconds=call.took)
                data = {"role": "assistant", "time": {"created": millis(call.at), "completed": millis(done)},
                        "model": {"providerID": provider, "id": OPENCODE_MODEL},
                        "tokens": {"input": call.input, "output": call.output, "reasoning": 0,
                                   "cache": {"read": call.cache_read, "write": call.cache_write}}}
                con.execute("INSERT INTO session_message VALUES (?, ?, 'assistant', ?, ?, ?, ?)",
                            (f"{sid}-m{seq}", sid, seq, millis(call.at), millis(done), json.dumps(data)))
            seq = self.seq.get(sid, 0)
            self.seq[sid] = seq + 1
            after = calls[-1].at + timedelta(seconds=calls[-1].took + 20)
            con.execute("INSERT INTO session_message VALUES (?, ?, 'user', ?, ?, ?, ?)",
                        (f"{sid}-m{seq}", sid, seq, millis(after), millis(after),
                         json.dumps({"role": "user", "time": {"created": millis(after)}})))
            con.commit()

    def agy_conversation(self, conversation: str, calls: Sequence[Call]) -> None:
        logs = self.brain / conversation / ".system_generated" / "logs"
        logs.mkdir(parents=True, exist_ok=True)
        lines = [json.dumps({"step_index": 0, "source": "SYSTEM", "type": "SYSTEM_MESSAGE",
                             "status": "DONE", "created_at": iso(calls[0].at - timedelta(seconds=5)),
                             "content": "Workflow: autopilot. Mission: implement"})]
        for n, call in enumerate(calls, start=1):
            lines.append(json.dumps({"step_index": n, "source": "MODEL", "type": "PLANNER_RESPONSE",
                                     "status": "DONE", "created_at": iso(call.at), "model": AGY_MODEL,
                                     "input_tokens": call.input, "cache_read_tokens": call.cache_read,
                                     "output_tokens": call.output}))
        lines.append(json.dumps({"step_index": len(calls) + 1, "source": "MODEL", "type": "GENERIC",
                                 "status": "DONE",
                                 "created_at": iso(calls[-1].at + timedelta(seconds=20)),
                                 "content": "Created file."}))
        (logs / "transcript_full.jsonl").write_text("\n".join(lines) + "\n", encoding="utf-8")

    def agy_child(self, parent: str, child: str, role: str) -> None:
        folder = self.brain / parent / ".system_generated" / "subagents"
        folder.mkdir(parents=True, exist_ok=True)
        (folder / f"{child}.json").write_text(json.dumps({
            "conversationId": child, "subagentDescriptor": {"typeName": role, "role": "Run worker"},
            "state": "SUBAGENT_STATE_ALIVE", "spawnStepIndex": 3}), encoding="utf-8")


def report(base: Path, name: str, text: str) -> None:
    (base / "run" / name).write_text(text, encoding="utf-8")


def builder_report(failures: str, summary: str = "Changed the code.") -> str:
    return f"### Status\ndone\n\n### Summary\n{summary}\n\n### Failures\n\n{failures}\n\n### Risks\nnone\n"


def reviewer_report(verdict: str, summary: str = "Reviewed the change.") -> str:
    return f"### Status\ndone\n\n### Verdict\n\n{verdict}\n\n### Summary\n{summary}\n"


class RecordsCase(unittest.TestCase):
    def setUp(self) -> None:
        root = Path(tempfile.gettempdir()) / f"run-cost-{uuid.uuid4().hex}"
        root.mkdir()
        self.addCleanup(shutil.rmtree, root, ignore_errors=True)
        self.records = Records(root)
        patcher = unittest.mock.patch.dict(os.environ, self.records.env())
        patcher.start()
        self.addCleanup(patcher.stop)

    def warm_window(self, harness: str, provider: str | None = None) -> int:
        if not WINDOWS_FILE.is_file():
            self.fail(f"the warm window table {WINDOWS_FILE} is missing")
        entry = json.loads(WINDOWS_FILE.read_text(encoding="utf-8"))["harnesses"][harness]
        if provider is not None:
            entry = entry["providers"][provider]
        return int(entry["warm_seconds"])

    def runs_json(self, *bases: Path) -> list[dict]:
        code, out = run_cli("runs", *map(str, bases), "--json")
        self.assertEqual(code, 0)
        runs = json.loads(out or "[]")
        self.assertEqual(len(runs), len(bases), out)
        return runs

    def assert_usd(self, actual: object, expected: float) -> None:
        self.assertIsInstance(actual, (int, float))
        self.assertAlmostEqual(float(actual), expected, delta=USD)


class WarmCheckTest(RecordsCase):
    def assert_state(self, harness: str, worker: str, idle: int, window: int) -> None:
        code, out = run_cli("warm", "--harness", harness, "--worker", worker, "--now", iso(NOW))
        self.assertEqual(code, 0)
        found = re.match(WARM_LINE.format(worker=re.escape(worker)), out.strip())
        self.assertIsNotNone(found, f"no warm check line in {out!r}")
        assert found is not None
        self.assertEqual(found.group(1), "warm" if idle < window else "cold")
        self.assertEqual(int(found.group(2)), idle)
        self.assertEqual(int(found.group(3)), window)

    def claude_worker_idle(self, worker: str, idle: int) -> None:
        base = self.records.run_base("TECH-200")
        old = NOW - timedelta(seconds=idle + 7200)
        self.records.claude_worker(base, "5e5a0000-0000-4000-8000-000000000001", worker, BUILDER,
                                   [Call(at=old, output=10), Call(at=NOW - timedelta(seconds=idle), output=10)])

    def opencode_worker_idle(self, sid: str, idle: int, provider: str = OPENCODE_PROVIDER) -> None:
        base = self.records.run_base("TECH-201")
        self.records.opencode_session("ses_main", base, "main")
        self.records.opencode_session(sid, base, BUILDER, parent="ses_main")
        ended = NOW - timedelta(seconds=idle)
        self.records.opencode_calls(sid, [
            Call(at=ended - timedelta(seconds=7200), took=5, output=10),
            Call(at=ended - timedelta(seconds=90), took=90, output=10)], provider=provider)

    def agy_worker_idle(self, conversation: str, idle: int) -> None:
        self.records.agy_conversation(conversation, [
            Call(at=NOW - timedelta(seconds=idle + 7200), input=100),
            Call(at=NOW - timedelta(seconds=idle), input=100)])

    def test_warm_claude_code_worker_inside_window(self) -> None:
        window = self.warm_window("claude-code")
        idle = window // 2
        self.claude_worker_idle("a70b6a78a69f3ebd7", idle)
        self.assert_state("claude-code", "a70b6a78a69f3ebd7", idle, window)

    def test_warm_claude_code_worker_past_window(self) -> None:
        window = self.warm_window("claude-code")
        self.claude_worker_idle("a70b6a78a69f3ebd8", window + 60)
        self.assert_state("claude-code", "a70b6a78a69f3ebd8", window + 60, window)

    def test_warm_opencode_worker_inside_window_counts_from_completion(self) -> None:
        window = self.warm_window("opencode", OPENCODE_PROVIDER)
        idle = window // 2
        self.opencode_worker_idle("ses_builder1", idle)
        self.assert_state("opencode", "ses_builder1", idle, window)

    def test_warm_opencode_worker_past_window(self) -> None:
        window = self.warm_window("opencode", OPENCODE_PROVIDER)
        self.opencode_worker_idle("ses_builder2", window + 60)
        self.assert_state("opencode", "ses_builder2", window + 60, window)

    def test_warm_antigravity_worker_inside_window(self) -> None:
        window = self.warm_window("antigravity", AGY_PROVIDER)
        idle = window // 2
        self.agy_worker_idle("c0ffee00-0000-4000-8000-000000000011", idle)
        self.assert_state("antigravity", "c0ffee00-0000-4000-8000-000000000011", idle, window)

    def test_warm_antigravity_worker_past_window(self) -> None:
        window = self.warm_window("antigravity", AGY_PROVIDER)
        self.agy_worker_idle("c0ffee00-0000-4000-8000-000000000012", window + 60)
        self.assert_state("antigravity", "c0ffee00-0000-4000-8000-000000000012", window + 60, window)

    def assert_no_record(self, harness: str, worker: str) -> None:
        code, out = run_cli("warm", "--harness", harness, "--worker", worker, "--now", iso(NOW))
        self.assertEqual(code, 0)
        self.assertEqual(out.strip(), f"cold {worker} no record")

    def test_warm_claude_code_worker_without_record_is_cold(self) -> None:
        self.claude_worker_idle("a70b6a78a69f3ebd0", 10)
        self.assert_no_record("claude-code", "a0000000000000001")

    def test_warm_opencode_worker_without_record_is_cold(self) -> None:
        self.opencode_worker_idle("ses_other", 10)
        self.records.opencode_session("ses_silent", self.records.run_base("TECH-202"), BUILDER)
        self.assert_no_record("opencode", "ses_missing")
        self.assert_no_record("opencode", "ses_silent")

    def test_warm_antigravity_worker_without_record_is_cold(self) -> None:
        self.agy_worker_idle("c0ffee00-0000-4000-8000-000000000013", 10)
        self.assert_no_record("antigravity", "c0ffee00-0000-4000-8000-0000000000ff")

    def test_warm_opencode_worker_without_provider_window_is_cold(self) -> None:
        self.opencode_worker_idle("ses_acme", 10, provider="acme")
        code, out = run_cli("warm", "--harness", "opencode", "--worker", "ses_acme", "--now", iso(NOW))
        self.assertEqual(code, 0)
        self.assertEqual(out.strip(), "cold ses_acme no window for opencode/acme")

    def test_warm_rejects_unreadable_now(self) -> None:
        self.claude_worker_idle("a70b6a78a69f3ebd9", 10)
        code, _ = run_cli("warm", "--harness", "claude-code", "--worker", "a70b6a78a69f3ebd9",
                          "--now", "yesterday noon")
        self.assertEqual(code, 2)

    def test_warm_rejects_a_worker_id_that_is_a_pattern_or_a_path(self) -> None:
        self.claude_worker_idle("a70b6a78a69f3ebda", 10)
        for worker in ("*", "a70b6a78a69f3ebd?", "../a70b6a78a69f3ebda"):
            code, out = run_cli("warm", "--harness", "claude-code", "--worker", worker, "--now", iso(NOW))
            self.assertEqual((code, out), (2, ""), worker)


class RunReportTest(RecordsCase):
    def test_runs_prices_each_role_of_a_claude_code_run(self) -> None:
        base = self.records.run_base("TECH-210", "cache-aware")
        session = "5e5a0000-0000-4000-8000-000000000010"
        start = NOW - timedelta(hours=6)
        builder_a = [Call(at=start, output=100_000, cache_write=40_000),
                     Call(at=start + timedelta(seconds=5), output=50_000, cache_read=40_000)]
        builder_b = [Call(at=start + timedelta(hours=1), input=20_000, output=30_000)]
        qa = [Call(at=start + timedelta(minutes=30), output=70_000)]
        reviewer = [Call(at=start + timedelta(hours=2), output=20_000, cache_read=500_000)]
        lane = [Call(at=start + timedelta(hours=2), output=900_000)]
        self.records.claude_main(base, session, [Call(at=start, output=800_000)])
        self.records.claude_worker(base, session, "b0000000000000001", BUILDER, builder_a)
        self.records.claude_worker(base, session, "b0000000000000002", BUILDER, builder_b)
        self.records.claude_worker(base, session, "q0000000000000001", QA, qa)
        self.records.claude_worker(base, session, "r0000000000000001", REVIEWER, reviewer)
        self.records.claude_worker(base, session, "l0000000000000001", "general-purpose", lane)

        run = self.runs_json(base)[0]

        self.assertEqual(run["arm"], "cache-aware")
        roles = run["roles"]
        self.assert_usd(roles[BUILDER]["spend"], usd(CLAUDE_MODEL, *builder_a, *builder_b))
        self.assert_usd(roles[QA]["spend"], usd(CLAUDE_MODEL, *qa))
        self.assert_usd(roles[REVIEWER]["spend"], usd(CLAUDE_MODEL, *reviewer))
        self.assertEqual((roles[BUILDER]["workers"], roles[QA]["workers"], roles[REVIEWER]["workers"]),
                         (2, 1, 1))

    def test_runs_counts_a_repeated_claude_message_once(self) -> None:
        base = self.records.run_base("TECH-211", "always")
        calls = [Call(at=NOW - timedelta(hours=1), output=50_000, cache_write=100_000)]
        self.records.claude_worker(base, "5e5a0000-0000-4000-8000-000000000011", "b0000000000000003",
                                   BUILDER, calls, repeat=3)

        run = self.runs_json(base)[0]

        self.assert_usd(run["roles"][BUILDER]["spend"], usd(CLAUDE_MODEL, *calls))
        self.assertEqual(run["roles"][BUILDER]["workers"], 1)

    def test_runs_prices_cache_rewrite_after_idle_gap_only(self) -> None:
        base = self.records.run_base("TECH-212", "cache-aware")
        start = NOW - timedelta(hours=8)
        rewrite = Call(at=start + timedelta(hours=3), output=1_000, cache_write=200_000)
        calls = [Call(at=start, output=1_000, cache_write=100_000),
                 Call(at=start + timedelta(seconds=5), output=1_000, cache_read=100_000, cache_write=100_000),
                 rewrite,
                 Call(at=start + timedelta(hours=3, seconds=10), output=1_000, cache_read=300_000)]
        qa = [Call(at=start, output=1_000, cache_write=150_000),
              Call(at=start + timedelta(seconds=30), output=1_000, cache_read=150_000)]
        session = "5e5a0000-0000-4000-8000-000000000012"
        self.records.claude_worker(base, session, "b0000000000000004", BUILDER, calls)
        self.records.claude_worker(base, session, "q0000000000000004", QA, qa)

        roles = self.runs_json(base)[0]["roles"]

        self.assert_usd(roles[BUILDER]["rewrite"],
                        rewrite.cache_write * price(CLAUDE_MODEL)["cache_write"] / PER_MTOK)
        self.assert_usd(roles[QA]["rewrite"], 0.0)

    def test_runs_prices_each_role_of_an_opencode_run(self) -> None:
        base = self.records.run_base("TECH-213", "always")
        other = self.records.run_base("TECH-214", "always")
        start = NOW - timedelta(hours=4)
        builder = [Call(at=start, took=30, input=40_000, output=60_000),
                   Call(at=start + timedelta(minutes=1), took=10, input=3_000, output=40_000,
                        cache_read=400_000)]
        qa = [Call(at=start + timedelta(hours=1), took=20, input=10_000, output=50_000)]
        reviewer = [Call(at=start + timedelta(hours=2), took=20, input=5_000, output=30_000,
                         cache_read=100_000)]
        self.records.opencode_session("ses_m13", base, "main")
        self.records.opencode_calls("ses_m13", [Call(at=start, took=10, output=500_000)])
        for sid, role, calls in (("ses_b13a", BUILDER, builder[:1]), ("ses_b13b", BUILDER, builder[1:]),
                                 ("ses_q13", QA, qa), ("ses_r13", REVIEWER, reviewer)):
            self.records.opencode_session(sid, base, role, parent="ses_m13")
            self.records.opencode_calls(sid, calls)
        self.records.opencode_session("ses_m14", other, "main")
        self.records.opencode_session("ses_b14", other, BUILDER, parent="ses_m14")
        self.records.opencode_calls("ses_b14", [Call(at=start, took=10, output=900_000)])

        run = self.runs_json(base)[0]

        model = f"{OPENCODE_PROVIDER}/{OPENCODE_MODEL}"
        self.assert_usd(run["roles"][BUILDER]["spend"], usd(model, *builder))
        self.assert_usd(run["roles"][QA]["spend"], usd(model, *qa))
        self.assert_usd(run["roles"][REVIEWER]["spend"], usd(model, *reviewer))
        self.assertEqual(run["roles"][BUILDER]["workers"], 2)

    def test_runs_keeps_opencode_sessions_of_a_run_with_a_longer_key_out(self) -> None:
        base = self.records.run_base("TECH-24", "always")
        longer = self.records.run_base("TECH-240", "always")
        start = NOW - timedelta(hours=2)
        own = [Call(at=start, took=10, output=20_000)]
        self.records.opencode_session("ses_m24", base, "main")
        self.records.opencode_session("ses_b24", base / "skills", BUILDER, parent="ses_m24")
        self.records.opencode_calls("ses_b24", own)
        self.records.opencode_session("ses_m240", longer, "main")
        self.records.opencode_session("ses_b240", longer, BUILDER, parent="ses_m240")
        self.records.opencode_calls("ses_b240", [Call(at=start, took=10, output=900_000)])

        roles = self.runs_json(base)[0]["roles"]

        self.assert_usd(roles[BUILDER]["spend"], usd(f"{OPENCODE_PROVIDER}/{OPENCODE_MODEL}", *own))
        self.assertEqual(roles[BUILDER]["workers"], 1)

    def test_runs_prices_each_role_of_an_antigravity_run(self) -> None:
        base = self.records.run_base("TECH-215", "cache-aware")
        parent = "c0ffee00-0000-4000-8000-000000000020"
        (base / "run" / "agy-session").write_text(f"{parent}\n", encoding="utf-8")
        start = NOW - timedelta(hours=3)
        builder = [Call(at=start, input=50_000, output=40_000), Call(at=start + timedelta(seconds=30),
                                                                     input=60_000, output=20_000)]
        qa = [Call(at=start + timedelta(hours=1), input=30_000, output=10_000)]
        reviewer = [Call(at=start + timedelta(hours=2), input=20_000, output=50_000)]
        self.records.agy_conversation(parent, [Call(at=start, input=900_000, output=1_000)])
        for child, role, calls in (("c0ffee00-0000-4000-8000-000000000021", BUILDER, builder),
                                   ("c0ffee00-0000-4000-8000-000000000022", QA, qa),
                                   ("c0ffee00-0000-4000-8000-000000000023", REVIEWER, reviewer)):
            self.records.agy_child(parent, child, role)
            self.records.agy_conversation(child, calls)

        run = self.runs_json(base)[0]

        self.assert_usd(run["roles"][BUILDER]["spend"], usd(AGY_MODEL, *builder))
        self.assert_usd(run["roles"][QA]["spend"], usd(AGY_MODEL, *qa))
        self.assert_usd(run["roles"][REVIEWER]["spend"], usd(AGY_MODEL, *reviewer))
        self.assertEqual(run["roles"][BUILDER]["workers"], 1)

    def test_runs_prices_lost_cache_discount_of_an_antigravity_call_after_idle_gap(self) -> None:
        base = self.records.run_base("TECH-216", "cache-aware")
        parent = "c0ffee00-0000-4000-8000-000000000030"
        child = "c0ffee00-0000-4000-8000-000000000031"
        (base / "run" / "agy-session").write_text(f"{parent}\n", encoding="utf-8")
        start = NOW - timedelta(hours=4)
        cold = Call(at=start + timedelta(hours=2), input=200_000, output=1_000)
        builder = [Call(at=start, input=180_000, output=1_000),
                   Call(at=start + timedelta(seconds=30), input=5_000, cache_read=180_000, output=1_000),
                   cold]
        self.records.agy_conversation(parent, [Call(at=start, input=900_000, output=1_000)])
        self.records.agy_child(parent, child, BUILDER)
        self.records.agy_conversation(child, builder)

        rate = price(AGY_MODEL)
        self.assert_usd(self.runs_json(base)[0]["roles"][BUILDER]["rewrite"],
                        cold.input * (rate["input"] - rate["cache_read"]) / PER_MTOK)

    def test_runs_counts_fix_rounds_and_rejections_from_reports(self) -> None:
        base = self.records.run_base("TECH-216", "always")
        report(base, "builder-1.md", builder_report("none"))
        report(base, "builder-2.md", builder_report("- qa-1 line 4 (empty input): FIXED.\n  - Evidence: test passes."))
        report(base, "builder-3.md", builder_report("- rv1-b2-race: OPEN. Needs an owner answer."))
        report(base, "reviewer-1.md", reviewer_report("FAIL"))
        report(base, "reviewer-2.md", reviewer_report("PASS"))

        run = self.runs_json(base)[0]

        self.assertEqual((run["fix_rounds"], run["rejections"]), (2, 1))

    def test_runs_ignores_fix_and_fail_words_outside_their_sections(self) -> None:
        base = self.records.run_base("TECH-217", "always")
        report(base, "builder-1.md", builder_report("- qa-2 line 9: FIXED."))
        report(base, "builder-2.md",
               builder_report("none", summary="The earlier item stays FIXED; OPEN questions: none."))
        report(base, "reviewer-1.md", reviewer_report("PASS", summary="The earlier FAIL is resolved."))
        report(base, "reviewer-2.md", reviewer_report("FAIL"))

        run = self.runs_json(base)[0]

        self.assertEqual((run["fix_rounds"], run["rejections"]), (1, 1))

    def test_runs_reads_the_arm_from_the_run_log(self) -> None:
        bases = [self.records.run_base("TECH-218", "cache-aware"), self.records.run_base("TECH-219", "always"),
                 self.records.run_base("TECH-220")]

        runs = self.runs_json(*bases)

        self.assertEqual([run["arm"] for run in runs], ["cache-aware", "always", "before pilot"])

    def test_runs_text_shows_the_arm_and_role_spend(self) -> None:
        base = self.records.run_base("TECH-221", "cache-aware")
        calls = [Call(at=NOW - timedelta(hours=1), output=123_000)]
        self.records.claude_worker(base, "5e5a0000-0000-4000-8000-000000000021", "b0000000000000021",
                                   BUILDER, calls)

        code, out = run_cli("runs", str(base))

        self.assertEqual(code, 0)
        self.assertIn("TECH-221", out)
        self.assertIn("cache-aware", out)
        self.assertIn(f"${usd(CLAUDE_MODEL, *calls):.2f}", out)


class PilotVerdictTest(RecordsCase):
    ALWAYS = (0.5, 0.7, 0.9, 1.0, 1.0, 1.1, 1.2, 1.3, 1.4, 1.9)

    def pilot_run(self, key: int, arm: str | None, spend: float, fixed: bool, rejected: bool) -> Path:
        base = self.records.run_base(f"TECH-{key}", arm)
        output = round(spend * PER_MTOK / price(CLAUDE_MODEL)["output"])
        self.records.claude_worker(base, f"5e5a0000-0000-4000-8000-{key:012d}", f"b{key:016d}", BUILDER,
                                   [Call(at=NOW - timedelta(hours=2), output=output)])
        report(base, "builder-1.md", builder_report("- qa-1 line 2: FIXED." if fixed else "none"))
        report(base, "reviewer-1.md", reviewer_report("FAIL" if rejected else "PASS"))
        return base

    def pilot(self, aware: Sequence[float], aware_fixed: int = 5, aware_rejected: int = 3,
              before: int = 0) -> list[Path]:
        bases = [self.pilot_run(1000 + n, "always", spend, n < 5, n < 3)
                 for n, spend in enumerate(self.ALWAYS)]
        bases += [self.pilot_run(2000 + n, "cache-aware", spend, n < aware_fixed, n < aware_rejected)
                  for n, spend in enumerate(aware)]
        bases += [self.pilot_run(3000 + n, None, 0.01, True, True) for n in range(before)]
        return bases

    def verdict(self, bases: Sequence[Path]) -> tuple[str, str]:
        code, out = run_cli("ab", *map(str, bases))
        self.assertEqual(code, 0)
        found = VERDICT_LINE.search(out)
        self.assertIsNotNone(found, f"no verdict line in {out!r}")
        assert found is not None
        return found.group(1), found.group(2)

    def test_ab_success_at_lower_spend_without_more_fix_rounds_or_rejections(self) -> None:
        bases = self.pilot([spend * 0.8 for spend in self.ALWAYS])

        code, out = run_cli("ab", *map(str, bases), "--json")

        self.assertEqual(code, 0)
        result = json.loads(out or "{}")
        self.assertEqual(result.get("verdict"), "success")
        arms = result["arms"]
        self.assertEqual((arms["always"]["runs"], arms["cache-aware"]["runs"]), (10, 10))
        self.assert_usd(arms["always"]["spend_mean"], 1.10)
        self.assert_usd(arms["always"]["spend_median"], 1.05)
        self.assert_usd(arms["cache-aware"]["spend_mean"], 0.88)
        self.assert_usd(arms["cache-aware"]["spend_median"], 0.84)
        self.assertAlmostEqual(arms["always"]["fix_rounds"], 0.5)
        self.assertAlmostEqual(arms["cache-aware"]["rejections"], 0.3)
        self.assertEqual(self.verdict(bases)[0], "success")

    def test_ab_leaves_runs_before_the_pilot_out(self) -> None:
        bases = self.pilot([spend * 0.8 for spend in self.ALWAYS], before=3)

        code, out = run_cli("ab", *map(str, bases), "--json")

        self.assertEqual(code, 0)
        arms = json.loads(out or "{}").get("arms", {})
        self.assertEqual({arm: stats["runs"] for arm, stats in arms.items() if stats.get("runs")},
                         {"always": 10, "cache-aware": 10})
        self.assert_usd(arms["always"]["spend_mean"], 1.10)

    def test_ab_needs_ten_runs_per_arm(self) -> None:
        bases = self.pilot([spend * 0.5 for spend in self.ALWAYS[:9]], aware_fixed=0, aware_rejected=0)

        self.assertEqual(self.verdict(bases)[0], "not enough runs")

    def test_ab_fails_on_spend_saving_under_fifteen_percent(self) -> None:
        bases = self.pilot([spend * 0.86 for spend in self.ALWAYS])

        verdict, reason = self.verdict(bases)

        self.assertEqual(verdict, "fail")
        self.assertIn("spend", reason)

    def test_ab_fails_on_more_fix_rounds(self) -> None:
        bases = self.pilot([spend * 0.7 for spend in self.ALWAYS], aware_fixed=6)

        verdict, reason = self.verdict(bases)

        self.assertEqual(verdict, "fail")
        self.assertIn("fix rounds", reason)

    def test_ab_fails_on_more_rejections(self) -> None:
        bases = self.pilot([spend * 0.7 for spend in self.ALWAYS], aware_rejected=4)

        verdict, reason = self.verdict(bases)

        self.assertEqual(verdict, "fail")
        self.assertIn("rejections", reason)


class CacheReportTest(RecordsCase):
    def buckets(self, *bases: Path) -> dict[tuple[str, str, str], tuple[int, float]]:
        code, out = run_cli("cache", *map(str, bases))
        self.assertEqual(code, 0)
        found = {}
        for line in out.splitlines():
            match = CACHE_LINE.match(line.strip())
            if match:
                found[(match["harness"], match["model"], match["bucket"])] = (
                    int(match["calls"]), float(match["share"]))
        self.assertTrue(found, f"no bucket lines in {out!r}")
        return found

    def assert_bucket(self, found: dict, key: tuple[str, str, str], calls: int, share: float) -> None:
        self.assertIn(key, found)
        self.assertEqual(found[key][0], calls)
        self.assertAlmostEqual(found[key][1], share, delta=SHARE)

    def test_cache_buckets_claude_code_gaps_with_median_hit_share(self) -> None:
        base = self.records.run_base("TECH-230")
        start = NOW - timedelta(hours=5)
        session = "5e5a0000-0000-4000-8000-000000000030"
        self.records.claude_worker(base, session, "b0000000000000030", BUILDER, [
            Call(at=start, input=1_000, cache_write=9_000),
            Call(at=start + timedelta(seconds=30), input=100, cache_read=900),
            Call(at=start + timedelta(seconds=150), input=100, cache_read=500, cache_write=400),
            Call(at=start + timedelta(minutes=22, seconds=30), input=100, cache_write=900)])
        self.records.claude_worker(base, session, "q0000000000000030", QA, [
            Call(at=start, input=1_000, cache_write=9_000),
            Call(at=start + timedelta(seconds=20), input=200, cache_read=700, cache_write=100)])

        found = self.buckets(base)

        self.assert_bucket(found, ("claude-code", CLAUDE_MODEL, "<1m"), 2, 80.0)
        self.assert_bucket(found, ("claude-code", CLAUDE_MODEL, "1-3m"), 1, 50.0)
        self.assert_bucket(found, ("claude-code", CLAUDE_MODEL, "10-30m"), 1, 0.0)

    def test_cache_measures_opencode_gap_from_the_end_of_the_previous_call(self) -> None:
        base = self.records.run_base("TECH-231")
        start = NOW - timedelta(hours=5)
        self.records.opencode_session("ses_m31", base, "main")
        self.records.opencode_session("ses_b31", base, BUILDER, parent="ses_m31")
        self.records.opencode_calls("ses_b31", [
            Call(at=start, took=90, input=1_000),
            Call(at=start + timedelta(seconds=240), took=10, input=250, cache_read=750)])

        found = self.buckets(base)

        self.assert_bucket(found, ("opencode", f"{OPENCODE_PROVIDER}/{OPENCODE_MODEL}", "1-3m"), 1, 75.0)

    def test_cache_buckets_antigravity_gaps(self) -> None:
        base = self.records.run_base("TECH-232")
        parent = "c0ffee00-0000-4000-8000-000000000032"
        (base / "run" / "agy-session").write_text(f"{parent}\n", encoding="utf-8")
        start = NOW - timedelta(hours=5)
        self.records.agy_conversation(parent, [Call(at=start, input=1_000)])
        self.records.agy_child(parent, "c0ffee00-0000-4000-8000-000000000033", BUILDER)
        self.records.agy_conversation("c0ffee00-0000-4000-8000-000000000033", [
            Call(at=start, input=1_000), Call(at=start + timedelta(minutes=45), input=1_200),
            Call(at=start + timedelta(minutes=125), input=1_300)])

        found = self.buckets(base)

        self.assert_bucket(found, ("antigravity", AGY_MODEL, "30-60m"), 1, 0.0)
        self.assert_bucket(found, ("antigravity", AGY_MODEL, ">60m"), 1, 0.0)

    def test_cache_pairs_calls_of_one_worker_only(self) -> None:
        base = self.records.run_base("TECH-233")
        start = NOW - timedelta(hours=5)
        session = "5e5a0000-0000-4000-8000-000000000033"
        self.records.claude_worker(base, session, "b0000000000000033", BUILDER, [
            Call(at=start, input=1_000, cache_write=1_000),
            Call(at=start + timedelta(seconds=400), input=100, cache_read=1_900)])
        self.records.claude_worker(base, session, "q0000000000000033", QA, [
            Call(at=start + timedelta(seconds=430), input=1_000, cache_write=1_000)])

        found = self.buckets(base)

        self.assert_bucket(found, ("claude-code", CLAUDE_MODEL, "5-10m"), 1, 95.0)
        self.assertNotIn(("claude-code", CLAUDE_MODEL, "<1m"), found)

    def test_cache_window_ends_before_the_first_gap_with_too_few_hits(self) -> None:
        base = self.records.run_base("TECH-234")
        start = NOW - timedelta(days=1)
        hit = {"input": 100, "cache_read": 900}
        cold = {"input": 100, "cache_write": 900}
        gaps = [(150, hit)] * 3 + [(210, cold)] * 2 + [(270, hit)] * 3 + [(330, cold)] * 3 + [(1500, hit)] * 3
        session = "5e5a0000-0000-4000-8000-000000000034"
        for n, (gap, tokens) in enumerate(gaps):
            at = start + timedelta(hours=n)
            self.records.claude_worker(base, session, f"w{n:016d}", BUILDER, [
                Call(at=at, input=1_000, cache_write=1_000), Call(at=at + timedelta(seconds=gap), **tokens)])

        code, out = run_cli("cache", "--windows", str(base))

        self.assertEqual(code, 0)
        lines = out.splitlines()
        self.assertIn(f"gap claude-code {CLAUDE_MODEL} 5-6m 3 calls 0% hit", lines)
        self.assertIn(f"window claude-code {CLAUDE_MODEL} ttl 300s", lines)

    def test_outcome_extracts_tokens_cost_and_records_ledger_across_harnesses(self) -> None:
        base = self.records.run_base("TECH-235")
        start = NOW - timedelta(minutes=20)
        session = "5e5a0000-0000-4000-8000-000000000035"
        self.records.claude_worker(base, session, "b0000000000000035", BUILDER, [
            Call(at=start, input=50_000, output=3_000, cache_read=100_000, cache_write=20_000),
            Call(at=start + timedelta(minutes=5), input=10_000, output=2_000, cache_read=120_000)])
        self.records.opencode_session("ses_m35", base, "main")
        self.records.opencode_session("ses_b35", base, BUILDER, parent="ses_m35")
        self.records.opencode_calls("ses_b35", [
            Call(at=start, took=60, input=40_000, output=4_000, cache_read=80_000)])
        parent = "c0ffee00-0000-4000-8000-000000000035"
        (base / "run" / "agy-session").write_text(f"{parent}\n", encoding="utf-8")
        self.records.agy_child(parent, "c0ffee00-0000-4000-8000-000000000036", BUILDER)
        self.records.agy_conversation("c0ffee00-0000-4000-8000-000000000036", [
            Call(at=start, input=30_000, output=2_500, cache_read=60_000)])

        ledger = base / "decisions.jsonl"
        for harness, expected_in in (("claude-code", 60_000), ("opencode", 40_000), ("antigravity", 30_000)):
            code, out = run_cli(
                "outcome", "--base", str(base), "--harness", harness,
                "--decision-id", f"ev-{harness}", "--task-domain", "ui", "--phase", "implementing",
                "--record", "--ledger", str(ledger),
            )
            self.assertEqual(code, 0)
            row = json.loads(out)
            self.assertEqual(row["event_type"], "outcome")
            self.assertEqual(row["decision_id"], f"ev-{harness}")
            self.assertEqual(row["tokens_in"], expected_in)
            self.assertGreater(row["cost_usd"], 0.0)
        lines = [json.loads(ln) for ln in ledger.read_text(encoding="utf-8").splitlines()]
        self.assertEqual(len(lines), 3)


if __name__ == "__main__":
    unittest.main()
