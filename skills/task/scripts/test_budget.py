"""Tests for the task token budget. Run: python3 -m unittest -v skills/task/scripts/test_budget.py"""

import gc
import importlib.util
import json
import math
import os
import re
import subprocess
import sys
import tempfile
import threading
import unittest
import unittest.mock
import warnings
from datetime import UTC, datetime, timedelta
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import budget  # noqa: E402
import pair  # noqa: E402
from test_pair import StubOpencode, free_port  # noqa: E402

REPO = HERE.parents[2]
PRICES_FILE = REPO / "harness" / "model-prices.json"
PROVIDER_MODELS_FILE = REPO / "harness" / "opencode" / "provider-models.json"
ISO_DATE = re.compile(r"^\d{4}-\d{2}-\d{2}$")
CLASSES = ("input", "output", "cache_read", "cache_write")
# the model ids the harnesses record for a run, beside the ids pair.py launches
# the model ids the harnesses write in their transcripts; agy names the effort in the id
RECORDED = ("claude-opus-5-5-medium", "gemini-4-carbon-high", "gemini-4-neon-high",
            "gemini-4-neon-medium", "gemini-4-neon-low", "gemini-4-hydrogen-low",
            "claude-sonnet-5-5-low", "gemini-3.5-flash-lite",
            "openai/gpt-6.3-astra", "openai/gpt-6.1-sol",
            "google-ai-plan/gemini-4-carbon", "google-ai-plan/gemini-4-neon",
            "google-ai-plan/gemini-4-hydrogen")


OPENCODE_CLI = """#!{python}
import os, sys, urllib.error, urllib.request
args = sys.argv[1:]
if args == ["--version"]:
    print("2.5.1")
    sys.exit(0)
with open("{log}", "a") as log:
    log.write(" ".join(args) + "\\n")
method, path = args[1], args[2]
try:
    with urllib.request.urlopen(urllib.request.Request(
            os.environ["PAIR_OPENCODE_URL"] + path, method=method), timeout=5) as reply:
        sys.stdout.write(reply.read().decode())
except urllib.error.HTTPError as exc:
    sys.stderr.write(f"HTTP {{exc.code}}\\n")
    sys.exit(1)
except OSError as exc:
    sys.stderr.write(f"{{exc}}\\n")
    sys.exit(1)
"""


def load_pair():
    spec = importlib.util.spec_from_file_location("pair", HERE / "pair.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def resolve(models: dict, name: str) -> dict:
    """Follow price_of links to the priced model; fail on a loop or a dead end."""
    seen = []
    while "price_of" in models[name]:
        if name in seen:
            raise AssertionError(f"price_of loop at {name}")
        seen.append(name)
        target = models[name]["price_of"]
        if target not in models:
            raise AssertionError(f"{name} -> {target} is not in the table")
        name = target
    return models[name]


class PriceTableTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.table = json.loads(PRICES_FILE.read_text())
        cls.models = cls.table["models"]

    def priced(self):
        return {k: v for k, v in self.models.items() if "price_of" not in v}

    def test_table_parses_with_version_and_date(self):
        self.assertEqual(self.table["version"], 1)
        self.assertRegex(self.table["read"], ISO_DATE)

    def test_every_price_has_date_source_and_numbers(self):
        self.assertTrue(self.priced())
        for name, m in self.priced().items():
            with self.subTest(model=name):
                self.assertRegex(m["read"], ISO_DATE)
                self.assertTrue(m["source"].startswith("https://"))
                self.assertTrue(m["provider"])
                for c in CLASSES:
                    self.assertIsInstance(m[c], (int, float), c)
                    self.assertGreater(m[c], 0, c)
                if "cache_write_1h" in m:
                    self.assertGreater(m["cache_write_1h"], 0)

    def test_anthropic_prices_have_one_hour_cache_write(self):
        for name, m in self.priced().items():
            if m["provider"] == "anthropic":
                with self.subTest(model=name):
                    self.assertGreaterEqual(m["cache_write_1h"], m["cache_write"])

    def test_price_of_chains_end_at_a_priced_model(self):
        for name, m in self.models.items():
            if "price_of" in m:
                with self.subTest(model=name):
                    self.assertIn("output", resolve(self.models, name))

    def test_models_pair_runs_resolve(self):
        pair = load_pair()
        names = {pair.CLAUDE_REVIEWER_MODEL["model"]}
        for stage in pair.MODELS.values():
            names.add(stage["claude"]["model"])
            names.add(stage["opencode"]["model"])
            names.add(stage["antigravity"]["model"])
        self.assertTrue(names)
        for name in sorted(names):
            with self.subTest(model=name):
                self.assertIn(name, self.models)
                resolve(self.models, name)

    def test_models_the_harnesses_record_resolve(self):
        for name in RECORDED:
            with self.subTest(model=name):
                self.assertIn(name, self.models)
                resolve(self.models, name)

    def test_provider_models_resolve(self):
        data = json.loads(PROVIDER_MODELS_FILE.read_text())
        names = set()
        for provider in data.values():
            for ref in [provider.get("model"), provider.get("small_model"),
                        *provider.get("agents", {}).values()]:
                if ref:
                    names.add(ref.split("#")[0])
        self.assertTrue(names)
        for name in sorted(names):
            with self.subTest(model=name):
                self.assertIn(name, self.models)
                resolve(self.models, name)

    def test_tier_is_high_mid_low_by_output_price(self):
        outs = sorted(m["output"] for m in self.priced().values())
        n = len(outs)
        third = math.ceil(n / 3)
        high_cut = sorted(outs, reverse=True)[third - 1]
        low_cut = outs[n // 3]
        for name, m in self.priced().items():
            with self.subTest(model=name):
                want = "high" if m["output"] >= high_cut else "low" if m["output"] < low_cut else "mid"
                self.assertEqual(m["tier"], want)
        self.assertEqual({m["tier"] for m in self.priced().values()}, {"high", "mid", "low"})

    def test_no_local_path_in_the_table(self):
        text = PRICES_FILE.read_text()
        self.assertNotIn("/Users/", text)


    def test_price_for_lookup_order(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "prices.json"
            path.write_text(json.dumps({"version": 1, "read": "2026-01-01", "models": {
                "claude-top": {"provider": "anthropic", "output": 25},
                "claude-low": {"provider": "anthropic", "output": 5},
                "gpt-x": {"provider": "openai", "output": 10},
                "gpt-big": {"provider": "openai", "output": 60},
                "gemini-a": {"provider": "google", "output": 12},
                "alias": {"price_of": "gpt-x"},
                "loop-a": {"price_of": "loop-b"},
                "loop-b": {"price_of": "loop-a"}}}))
            prices = budget.Prices.load(path)
        cases = [("claude-low", "claude-low", False),
                 ("openai/gpt-x", "gpt-x", False),
                 ("google-ai-plan/gemini-a#high", "gemini-a", False),
                 ("claude-low[1m]", "claude-low", False),
                 ("alias", "gpt-x", False),
                 ("claude-new-9", "claude-top", True),
                 ("gemini-new", "gemini-a", True),
                 ("openai/unknown", "gpt-big", True),
                 ("mystery", "gpt-big", True),
                 ("loop-a", "gpt-big", True)]
        for model, priced_as, fell_back in cases:
            with self.subTest(model=model):
                price, note = prices.price_for(model)
                self.assertEqual(price["id"], priced_as)
                self.assertEqual(note, f"no price for {model}: priced as {priced_as}"
                                 if fell_back else None)


T0 = datetime(2026, 12, 19, 10, 0, tzinfo=UTC)
OPUS = "claude-opus-5-6"


def at(minutes: float) -> str:
    return (T0 + timedelta(minutes=minutes)).strftime("%Y-%m-%dT%H:%M:%S.000Z")


def claude_line(msg_id, out=10, inp=0, read=0, written=0, one_hour=0, minutes=1, model=OPUS,
                cwd=None):
    return json.dumps({"type": "assistant", "timestamp": at(minutes),
                       **({"cwd": cwd} if cwd else {}), "message": {
        "id": msg_id, "model": model, "usage": {
            "input_tokens": inp, "output_tokens": out, "cache_read_input_tokens": read,
            "cache_creation_input_tokens": written,
            "cache_creation": {"ephemeral_1h_input_tokens": one_hour,
                               "ephemeral_5m_input_tokens": written - one_hour}}}}) + "\n"


def agy_line(index, kind="PLANNER_RESPONSE", minutes=1, inp=100, read=1000, out=10,
             model="gemini-4-neon-high"):
    return json.dumps({"step_index": index, "type": kind, "created_at": at(minutes)[:19] + "Z",
                       "model": model, "input_tokens": inp, "cache_read_tokens": read,
                       "output_tokens": out}) + "\n"


TOP_MODEL = "claude-fable-5-2"
TEST_TABLE = {"version": 1, "read": "2026-12-20", "models": {
    TOP_MODEL: {"provider": "anthropic", "input": 8, "output": 40, "cache_read": 0.8,
                "cache_write": 10, "default_task_usd": 300},
    OPUS: {"provider": "anthropic", "input": 4, "output": 20, "cache_read": 0.2,
           "cache_write": 5, "default_task_usd": 40},
    "claude-opus-5-5-medium": {"price_of": OPUS},
    "claude-haiku-5-5": {"provider": "anthropic", "input": 1, "output": 5, "cache_read": 0.1,
                         "cache_write": 1.25},
    "gpt-6.1-sol": {"provider": "openai", "input": 2, "output": 10, "cache_read": 0.1,
                    "cache_write": 2, "default_task_usd": 20},
    "openai/gpt-6.1-sol": {"price_of": "gpt-6.1-sol"},
    "gpt-6.3-astra": {"provider": "openai", "input": 8, "output": 40, "cache_read": 0.4,
                      "cache_write": 8, "default_task_usd": 60},
    "gpt-6.2-astra": {"provider": "openai", "input": 8, "output": 40, "cache_read": 0.4,
                      "cache_write": 8},
    "gemini-4-neon": {"provider": "google", "input": 3, "output": 18, "cache_read": 0.15,
                      "cache_write": 3, "default_task_usd": 30},
    "google-ai-plan/gemini-4-neon": {"price_of": "gemini-4-neon"}}}


class BudgetTestCase(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        env = unittest.mock.patch.dict(os.environ, {
            "CLAUDE_CONFIG_DIR": str(self.root / "claude"),
            "AGY_DATA_DIR": str(self.root / "agy"),
            "XDG_STATE_HOME": str(self.root / "state"),
            "XDG_DATA_HOME": str(self.root / "data"),
            "CODEX_HOME": str(self.root / "codex"),
            "BUDGET_CALIBRATE": "off",
            "PAIR_OPENCODE_URL": f"http://127.0.0.1:{free_port()}"})
        env.start()
        self.addCleanup(env.stop)
        # budget.py reads OpenCode through `opencode api`, which this stand-in sends to the
        # stub server at PAIR_OPENCODE_URL
        bin_dir = self.root / "bin"
        bin_dir.mkdir()
        self.cli_log = self.root / "opencode-cli.log"
        tool = bin_dir / "opencode"
        tool.write_text(OPENCODE_CLI.format(python=sys.executable, log=self.cli_log))
        tool.chmod(0o755)
        path = unittest.mock.patch.dict(os.environ,
                                        {"PATH": f"{bin_dir}{os.pathsep}{os.environ['PATH']}"})
        path.start()
        self.addCleanup(path.stop)
        self.base = self.root / "repo" / ".worktrees" / "feat"
        self.base.mkdir(parents=True)
        self.prices_file = self.root / "prices.json"
        self.prices_file.write_text(json.dumps(TEST_TABLE))

    def transcript(self, session, text, project="-repo-feat", subagent=None):
        folder = self.root / "claude" / "projects" / project
        path = (folder / session / "subagents" / f"agent-{subagent}.jsonl" if subagent
                else folder / f"{session}.jsonl")
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text)
        return path

    def pair_config(self, writer="claude", reviewer="opencode", stage="impl", base=None,
                    **extra):
        cfg = {"version": 1, "stage": stage, "opencode": {"session": None},
               "roles": {"writer": {"kind": writer}, "reviewer": {"kind": reviewer}}, **extra}
        folder = (base or self.base) / ".pair"
        folder.mkdir(exist_ok=True)
        (folder / "config.json").write_text(json.dumps(cfg))


class UsageTests(BudgetTestCase):
    def test_usd_prices_every_class(self):
        price = {"input": 3, "output": 10, "cache_read": 0.5, "cache_write": 4, "cache_write_1h": 6}
        usage = budget.Usage(input=1_000_000, output=2_000_000, reasoning=1_000_000,
                             cache_read=1_000_000, cache_write=1_000_000, cache_write_1h=1_000_000)
        self.assertAlmostEqual(usage.usd(price), 3 + 20 + 10 + 0.5 + 4 + 6)
        no_hour = {k: v for k, v in price.items() if k != "cache_write_1h"}
        self.assertAlmostEqual(usage.usd(no_hour), 3 + 20 + 10 + 0.5 + 4 + 4)

    def test_claude_counts_message_once(self):
        self.transcript("s1", claude_line("m1") * 3 + claude_line("m2", out=5))
        spend = budget.claude_usage("s1", T0, {})
        self.assertEqual(spend[OPUS].output, 15)

    def test_claude_1h_cache_write(self):
        self.transcript("s1", claude_line("m1", out=0, written=1000, one_hour=300))
        spend = budget.claude_usage("s1", T0, {})[OPUS]
        self.assertEqual((spend.cache_write, spend.cache_write_1h), (700, 300))
        price = {"input": 1, "output": 1, "cache_read": 1, "cache_write": 2, "cache_write_1h": 4}
        self.assertAlmostEqual(spend.usd(price), (700 * 2 + 300 * 4) / 1_000_000)

    def test_claude_subagents_added(self):
        self.transcript("s1", claude_line("m1", out=10))
        self.transcript("s1", claude_line("a1", out=7, model="claude-haiku-5-5"), subagent="x")
        self.transcript("s2", claude_line("o1", out=100))
        spend = budget.claude_usage("s1", T0, {})
        self.assertEqual({m: u.output for m, u in spend.items()},
                         {OPUS: 10, "claude-haiku-5-5": 7})

    def test_claude_skips_before_start(self):
        self.transcript("s1", claude_line("m0", out=100, minutes=-5) + claude_line("m1", out=3))
        self.assertEqual(budget.claude_usage("s1", T0, {})[OPUS].output, 3)

    def test_second_read_takes_only_new_bytes(self):
        path = self.transcript("s1", claude_line("m1", out=10))
        cache = {}
        budget.claude_usage("s1", T0, cache)
        rewritten = claude_line("m1", out=90).replace('"m1"', '"m9"')
        path.write_text(rewritten + claude_line("m2", out=5))
        self.assertEqual(budget.claude_usage("s1", T0, cache)[OPUS].output, 15)

    def test_shrunk_file_is_read_from_start(self):
        path = self.transcript("s1", claude_line("m1", out=10) + claude_line("m2", out=20))
        cache = {}
        budget.claude_usage("s1", T0, cache)
        path.write_text(claude_line("m3", out=7))
        self.assertEqual(budget.claude_usage("s1", T0, cache)[OPUS].output, 7)

    def test_line_still_being_written_is_read_later(self):
        line = claude_line("m1", out=10)
        path = self.transcript("s1", line[:40])
        cache = {}
        self.assertEqual(budget.claude_usage("s1", T0, cache), {})
        path.write_text(line)
        self.assertEqual(budget.claude_usage("s1", T0, cache)[OPUS].output, 10)

    def test_agy_sums_steps_after_start(self):
        logs = self.root / "agy" / "brain" / "c1" / ".system_generated" / "logs"
        logs.mkdir(parents=True)
        (logs / "transcript_full.jsonl").write_text(
            agy_line(0, minutes=-1, inp=9999) + agy_line(1, kind="USER_INPUT", inp=8888)
            + agy_line(2, inp=100, read=1000, out=10) + agy_line(3, inp=50, read=500, out=5))
        spend = budget.agy_usage("c1", T0, {})
        self.assertEqual(spend, {"gemini-4-neon-high": budget.Usage(
            input=150, output=15, cache_read=1500)})


def oc_session(sid, directory, parent=None, created=T0 + timedelta(minutes=1), inp=100,
               out=10, reasoning=0):
    info = {"id": sid, "location": {"directory": directory},
            "model": {"id": "gpt-6.1-sol", "providerID": "openai"},
            "time": {"created": int(created.timestamp() * 1000)}, "cost": 99,
            "tokens": {"input": inp, "output": out, "reasoning": reasoning,
                       "cache": {"read": 1000, "write": 0}}}
    if parent:
        info["parentID"] = parent
    return info


class OpenCodeUsageTests(BudgetTestCase):
    MODEL = "openai/gpt-6.1-sol"

    def setUp(self):
        super().setUp()
        self.stub = StubOpencode()
        self.addCleanup(self.stub.close)
        self.api = pair.OpenCodeApi(self.stub.url)
        self.dir = str(self.base)
        for info in (oc_session("ses_root", self.dir, inp=100),
                     oc_session("ses_child", self.dir, parent="ses_root", inp=20, reasoning=4),
                     oc_session("ses_grand", self.dir, parent="ses_child", inp=3),
                     oc_session("ses_other", self.dir, inp=5000)):
            self.stub.sessions[info["id"]] = info

    def input_at(self, cache, now, since=None):
        spend = budget.opencode_usage(["ses_root"], self.api, cache, now, since=since)
        return spend[self.MODEL].input

    def test_sums_root_and_children(self):
        spend = budget.opencode_usage(["ses_root"], self.api, {}, 1000.0)
        self.assertEqual(spend, {self.MODEL: budget.Usage(
            input=123, output=30, reasoning=4, cache_read=3000)})

    def test_refreshes_at_most_every_20_seconds(self):
        cache = {}
        budget.opencode_usage(["ses_root"], self.api, cache, 1000.0)
        self.stub.sessions["ses_root"]["tokens"]["input"] = 500
        reads = len(self.stub.requests)
        self.assertEqual(self.input_at(cache, 1019.0), 123)
        self.assertEqual(len(self.stub.requests), reads)
        self.assertEqual(self.input_at(cache, 1020.0), 523)

    def test_session_from_before_start_counts_only_new_spend(self):
        earlier = T0 - timedelta(hours=1)
        self.stub.sessions["ses_root"]["time"]["created"] = int(earlier.timestamp() * 1000)
        cache = {}
        self.assertEqual(self.input_at(cache, 1000.0, since=T0), 23)
        self.stub.sessions["ses_root"]["tokens"]["input"] = 150
        self.assertEqual(self.input_at(cache, 1030.0, since=T0), 73)

    def test_unreadable_server_fails_and_keeps_the_cached_spend(self):
        down = pair.OpenCodeApi(f"http://127.0.0.1:{free_port()}")
        cache = {}
        budget.opencode_usage(["ses_root"], self.api, cache, 1000.0)
        with self.assertRaises(budget.BudgetError):
            budget.opencode_usage(["ses_root"], down, cache, 1030.0)
        self.assertEqual(cache["at"], 1030.0)
        spend = budget.opencode_usage(["ses_root"], down, cache, 1040.0)
        self.assertEqual(spend[self.MODEL].input, 123)

    def test_reply_that_is_not_json_fails(self):
        self.stub.garbled_sessions = True
        with self.assertRaises(budget.BudgetError):
            budget.opencode_usage(["ses_root"], self.api, {}, 1000.0)

    def test_deleted_session_keeps_its_spend(self):
        cache = {}
        budget.opencode_usage(["ses_root"], self.api, cache, 1000.0)
        del self.stub.sessions["ses_grand"]
        self.assertEqual(self.input_at(cache, 1030.0), 123)


class RecordTests(BudgetTestCase):
    def test_first_check_creates_single_role(self):
        before = datetime.now(tz=UTC).replace(microsecond=0)
        with budget.Record.load(self.base) as rec:
            role = budget.resolve_role(self.base, rec, "claude", "s1", None)
            rec.save()
        saved = json.loads((self.base / ".task-budget.json").read_text())
        self.assertEqual(role, "single")
        entry = saved["roles"]["single"]
        started = datetime.fromisoformat(entry.pop("started"))
        self.assertLessEqual(before, started)
        self.assertLessEqual(started, datetime.now(tz=UTC))
        model = pair.MODELS["plan"]["claude"]["model"]
        shipped = resolve(json.loads(PRICES_FILE.read_text())["models"], model)
        self.assertEqual(saved["roles"], {"single": {
            "harness": "claude", "model": model, "provider": "anthropic",
            "sessions": ["s1"], "session_harness": {"s1": "claude"},
            "initial_usd": shipped["default_task_usd"],
            "limit_usd": shipped["default_task_usd"], "raises": [], "stopped": None,
            "pass": None}})

    def test_pair_creates_one_role_per_side(self):
        self.pair_config(claude_session={"writer": "w1"}, opencode={"session": "ses_r1"})
        with budget.Record.load(self.base) as rec:
            roles = [budget.resolve_role(self.base, rec, "claude", "w1", None),
                     budget.resolve_role(self.base, rec, "opencode", "ses_r1", None)]
            self.assertEqual(roles, ["writer", "reviewer"])
            self.assertEqual({k: (v["harness"], v["model"]) for k, v in rec.roles.items()},
                             {"writer": ("claude", pair.MODELS["impl"]["claude"]["model"]),
                              "reviewer": ("opencode", pair.MODELS["impl"]["opencode"]["model"])})

    def test_pair_turns_single_into_writer(self):
        single = {"started": "2026-12-19T10:00:00Z", "harness": "claude", "model": OPUS,
                  "sessions": ["s1"], "initial_usd": 40, "limit_usd": 60,
                  "raises": [{"at": "2026-12-19T11:00:00Z", "pct": 50, "limit_usd": 60}],
                  "stopped": None, "pass": None}
        (self.base / ".task-budget.json").write_text(
            json.dumps({"version": 1, "roles": {"single": single}}))
        self.pair_config()
        with budget.Record.load(self.base) as rec:
            self.assertEqual(rec.roles, {"writer": single})
            self.assertEqual(budget.resolve_role(self.base, rec, "claude", "s1", None), "writer")

    def test_record_files_stay_out_of_git(self):
        def load_only(base):
            budget.Record.load(base).close()

        def cache_only(base):
            budget.save_cache(base, budget.load_cache(base))

        def record(base):
            with budget.Record.load(base) as rec:
                budget.resolve_role(base, rec, "claude", "s1", None)
                rec.save()

        for n, write in enumerate((load_only, cache_only, record)):
            with self.subTest(write.__name__):
                base = self.root / "repo" / ".worktrees" / f"git-{n}"
                base.mkdir()
                subprocess.run(["git", "init", "-q", str(base)], check=True)
                write(base)
                status = subprocess.run(["git", "-C", str(base), "status", "--porcelain"],
                                        capture_output=True, text=True, check=True).stdout
                self.assertEqual(status, "")

    def test_pair_role_runs_the_config_harness(self):
        self.pair_config(opencode={"session": "ses_r1"})
        with budget.Record.load(self.base) as rec:
            budget.resolve_role(self.base, rec, "claude", "ses_r1", None)
            reviewer = rec.roles["reviewer"]
        self.assertEqual((reviewer["harness"], reviewer["model"]),
                         ("opencode", pair.MODELS["impl"]["opencode"]["model"]))
        self.assertEqual(budget.session_harness(reviewer, "ses_r1"), "claude")
        self.assertEqual(budget.session_harness({"harness": "antigravity", "sessions": ["a"]}, "a"),
                         "antigravity")

    def test_role_with_unreadable_model_or_price_is_still_limited(self):
        missing = self.root / "missing.json"
        no_default = self.root / "no-default.json"
        no_default.write_text(json.dumps(TEST_TABLE | {"models": {
            name: {k: v for k, v in entry.items() if k != "default_task_usd"}
            for name, entry in TEST_TABLE["models"].items()}}))
        google = json.loads(PROVIDER_MODELS_FILE.read_text())["google"]
        writer_model = google["agents"][pair.MODELS["impl"]["writer_agent"]].partition("#")[0]
        cases = {"provider table": ({"PAIR_PROVIDER_MODELS": str(missing)}, self.prices_file, "",
                                    TEST_TABLE["models"][TOP_MODEL]["default_task_usd"]),
                 "price table": ({}, missing, writer_model, budget.FALLBACK_INITIAL_USD),
                 "default": ({}, no_default, writer_model, budget.FALLBACK_INITIAL_USD)}
        for name, (env, prices_file, model, limit) in cases.items():
            with self.subTest(name), unittest.mock.patch.dict(os.environ, env), \
                    unittest.mock.patch.object(budget, "PRICES_FILE", prices_file), \
                    unittest.mock.patch("sys.stderr"):
                pair.provider_table.cache_clear()
                self.addCleanup(pair.provider_table.cache_clear)
                self.pair_config(writer="opencode", reviewer="claude", opencode_provider="google")
                (self.base / ".task-budget.json").unlink(missing_ok=True)
                with budget.Record.load(self.base) as rec:
                    budget.resolve_role(self.base, rec, "opencode", "s-oc", None)
                    writer = rec.roles["writer"]
                self.assertEqual((writer["model"], writer["limit_usd"]), (model, limit))

    def test_failed_git_exclusion_closes_the_lock_file(self):
        def no_git(*_args):
            raise OSError("no git")

        with unittest.mock.patch.object(pair, "exclude_from_git", no_git), \
                warnings.catch_warnings(record=True) as caught:
            warnings.simplefilter("always")
            try:
                budget.Record.load(self.base)
            except OSError:
                pass
            gc.collect()
        self.assertEqual([w for w in caught if issubclass(w.category, ResourceWarning)], [])

    def test_second_load_waits_for_the_first(self):
        first = budget.Record.load(self.base)
        loaded = threading.Event()

        def load_again():
            budget.Record.load(self.base).close()
            loaded.set()

        threading.Thread(target=load_again, daemon=True).start()
        self.assertFalse(loaded.wait(0.3))
        first.close()
        self.assertTrue(loaded.wait(5))

    def test_broken_record_fails_and_frees_the_lock(self):
        (self.base / ".task-budget.json").write_text("{")
        with self.assertRaises(budget.BudgetError):
            budget.Record.load(self.base)
        (self.base / ".task-budget.json").write_text('{"version": 1, "roles": {}}')
        budget.Record.load(self.base).close()


class RoleTests(BudgetTestCase):
    def test_session_maps_to_its_pair_role(self):
        cases = [
            ("claude", "opencode", {"claude_session": {"writer": "cw"}}, None, "cw", "writer"),
            ("opencode", "claude", {"claude_session": {"reviewer": "cr"}}, None, "cr", "reviewer"),
            ("claude", "opencode", {"opencode": {"session": "ses_r"}}, None, "ses_r", "reviewer"),
            ("opencode", "claude", {"opencode": {"session": "ses_w"}}, None, "ses_w", "writer"),
            ("opencode", "claude", {"opencode_session": "ses_w"}, None, "ses_w", "writer"),
            ("claude", "antigravity", {}, "reviewer", "agy-conv", "reviewer"),
            ("antigravity", "claude", {}, "writer", "agy-conv", "writer"),
            ("claude", "opencode", {"opencode": {"session": "ses_r"}}, None, "ses_kid", "reviewer"),
            ("claude", "opencode", {}, None, "ses_thread", "reviewer"),
            ("claude", "opencode", {}, None, "stranger", "writer"),
        ]
        parents = {"ses_kid": "ses_r"}
        for n, (writer, reviewer, extra, agy_role, session, want) in enumerate(cases):
            with self.subTest(session=session, want=want):
                base = self.root / "repo" / ".worktrees" / f"case-{n}"
                base.mkdir()
                self.pair_config(writer=writer, reviewer=reviewer, base=base, **extra)
                if agy_role:
                    (base / ".pair" / f"agy-{agy_role}.session").write_text(session + "\n")
                thread = base / ".pair" / "threads" / "t1"
                thread.mkdir(parents=True)
                (thread / "meta.json").write_text(
                    json.dumps({"id": "t1", "reviewer_session": "ses_thread"}))
                with budget.Record.load(base) as rec:
                    got = budget.resolve_role(base, rec, writer if want == "writer" else reviewer,
                                              session, parents.get(session))
                self.assertEqual(got, want)

    def test_recorded_session_keeps_its_role(self):
        (self.base / ".task-budget.json").write_text(json.dumps(
            {"version": 1, "roles": {"reviewer": {"sessions": ["x"]}}}))
        with budget.Record.load(self.base) as rec:
            self.assertEqual(budget.resolve_role(self.base, rec, "claude", "x", None), "reviewer")

    def test_session_without_pair_is_single_and_after_a_pair_is_writer(self):
        with budget.Record.load(self.base) as rec:
            self.assertEqual(budget.resolve_role(self.base, rec, "claude", "s1", None), "single")
            rec.roles["writer"] = rec.roles.pop("single")
            self.assertEqual(budget.resolve_role(self.base, rec, "claude", "s2", None), "writer")

    def test_find_base_walks_up_to_the_worktree(self):
        inner = self.base / "svc" / "pkg"
        inner.mkdir(parents=True)
        self.assertEqual(budget.find_base(str(inner)), self.base)
        self.assertIsNone(budget.find_base(str(self.root)))

    def test_index_finds_the_task_after_leaving_the_worktree(self):
        with budget.Record.load(self.base) as rec:
            budget.resolve_role(self.base, rec, "claude", "s1", None)
        elsewhere = str(self.root)
        self.assertEqual(budget.base_for(elsewhere, "s1"), self.base)
        self.assertEqual(budget.base_for(elsewhere, "s-new", "s1"), self.base)
        self.assertIsNone(budget.base_for(elsewhere, "s-new"))

    def test_forged_index_entry_outside_a_task_is_ignored(self):
        plain = self.root / "plain"
        inner = self.base / "svc"
        for forged in (plain, inner):
            with self.subTest(forged=forged):
                forged.mkdir()
                budget.index_session("s1", forged)
                self.assertEqual(budget.base_for(str(self.root), "s1", start_cwd=str(self.base)),
                                 self.base)
                self.assertIsNone(budget.base_for(str(self.root), "s1"))

    def test_role_model(self):
        tables = self.root / "provider-models.json"
        agents = {"main": "g/main#high", "planning": "g/plan#high", "review": "g/review#high"}
        tables.write_text(json.dumps(
            {"google": {"providerID": "g", "model": "g/main#high", "agents": agents}}))
        env = unittest.mock.patch.dict(os.environ, {"PAIR_PROVIDER_MODELS": str(tables)})
        env.start()
        self.addCleanup(env.stop)
        pair.provider_table.cache_clear()
        self.addCleanup(pair.provider_table.cache_clear)
        cases = [(None, "impl", "single", "claude", pair.MODELS["impl"]["claude"]["model"]),
                 (None, "plan", "single", "opencode", pair.MODELS["plan"]["opencode"]["model"]),
                 ("openai", "impl", "reviewer", "claude", pair.CLAUDE_REVIEWER_MODEL["model"]),
                 ("openai", "plan", "writer", "claude", pair.MODELS["plan"]["claude"]["model"]),
                 ("openai", "plan", "writer", "antigravity",
                  pair.MODELS["plan"]["antigravity"]["model"]),
                 ("google", "impl", "reviewer", "opencode", "g/review"),
                 ("google", "plan", "writer", "opencode", "g/plan")]
        for provider, stage, role, harness, want in cases:
            with self.subTest(role=role, harness=harness, provider=provider):
                for leftover in (self.base / ".pair" / "config.json", self.base / ".task-stage"):
                    leftover.unlink(missing_ok=True)
                if provider:
                    self.pair_config(stage=stage, opencode_provider=provider)
                else:
                    (self.base / ".task-stage").write_text(json.dumps({"stage": stage}))
                self.assertEqual(pair.role_model(self.base, role, harness), want)


TASK_A = "/w/.worktrees/a"
TASK_B = "/w/.worktrees/b"
SOL = "gpt-6.1-sol"


def past_entry(usd, harness="claude", model=OPUS, age=timedelta(days=2), now=T0):
    return {"harness": harness, "model": model, "spent_usd": usd,
            "updated": (now - age).strftime("%Y-%m-%dT%H:%M:%SZ")}


class InitialBudgetTests(BudgetTestCase):
    def setUp(self):
        super().setUp()
        self.prices = budget.Prices(TEST_TABLE["models"])
        self.history_file = self.root / "state" / "task-budget" / "history.json"

    def write_history(self, history):
        self.history_file.parent.mkdir(parents=True, exist_ok=True)
        self.history_file.write_text(json.dumps(history))

    def history(self):
        return json.loads(self.history_file.read_text())

    def run_seed(self, *args):
        with unittest.mock.patch.object(budget, "PRICES_FILE", self.prices_file), \
                unittest.mock.patch("sys.stdout"), unittest.mock.patch("sys.stderr"):
            self.assertEqual(budget.main(["seed", *args]), 0)

    def test_round_up(self):
        for usd, want in ((37, 50), (120, 200), (4.1, 5), (50, 50), (0.2, 1), (1, 1),
                          (2.5, 3), (3, 3), (21, 30), (202.65, 300), (1001, 2000),
                          (69, 100)):
            with self.subTest(usd=usd):
                self.assertEqual(budget.round_up(usd), want)

    def test_five_past_tasks_set_the_budget(self):
        history = [past_entry(10), past_entry(20), past_entry(30, model="claude-opus-5-5-medium"),
                   past_entry(40), past_entry(50), past_entry(1000, harness="antigravity"),
                   past_entry(1000, model="claude-haiku-5-5")]
        # p90 of 10..50 is 46; 46 x 1.5 = 69, rounded up to 100
        self.assertEqual(budget.initial_usd("claude", OPUS, self.prices, history), 100)

    def test_fewer_past_tasks_use_the_shipped_default(self):
        history = [past_entry(500) for _ in range(4)]
        for model in (OPUS, "claude-opus-5-5-medium"):
            with self.subTest(model=model):
                self.assertEqual(budget.initial_usd("claude", model, self.prices, history), 40)
        with self.assertRaises(budget.BudgetError):
            budget.initial_usd("claude", "claude-haiku-5-5", self.prices, history)

    def test_past_tasks_are_a_day_old_and_counted_once(self):
        history = {
            f"{TASK_A}#2026-12-17T10:00:00Z": {"writer": past_entry(10),
                                               "reviewer": past_entry(11, age=timedelta(hours=1))},
            f"{TASK_A}#2026-12-17T09:00:00Z": {"seed:claude:claude-opus-5-5": past_entry(99)},
            f"{TASK_B}#2026-12-16T10:00:00Z": {"seed:claude:claude-opus-5-5": past_entry(20)}}
        spent = sorted(e["spent_usd"] for e in budget.past_tasks(history, T0))
        self.assertEqual(spent, [10, 20])

    def test_check_writes_history_at_most_once_a_minute(self):
        started = "2026-12-19T09:00:00Z"
        with budget.Record.load(self.base) as rec:
            rec.roles["single"] = {"started": started, "harness": "claude", "model": OPUS}
            rec.roles["reviewer"] = {"started": "2026-12-19T09:30:00Z", "harness": "opencode",
                                     "model": "openai/gpt-6.1-sol"}
            steps = ((T0, {"single": 1.0}, 1.0), (T0 + timedelta(seconds=30), {"single": 2.0}, 1.0),
                     (T0 + timedelta(seconds=61), {"single": 3.0}, 3.0),
                     (T0 + timedelta(seconds=62), {"single": 3.5, "reviewer": 1.0}, 3.5))
            for now, spent, kept in steps:
                budget.record_history(self.base, rec, spent, now)
                task = self.history()[f"{self.base}#{started}"]
                self.assertEqual(task["single"]["spent_usd"], kept)
        self.assertEqual(self.history(), {f"{self.base}#{started}": {
            "single": {"harness": "claude", "model": OPUS, "spent_usd": 3.5,
                       "updated": "2026-12-19T10:01:02Z"},
            "reviewer": {"harness": "opencode", "model": "openai/gpt-6.1-sol", "spent_usd": 1.0,
                         "updated": "2026-12-19T10:01:02Z"}}})

    def test_new_role_takes_its_budget_from_the_history(self):
        now = datetime.now(tz=UTC)
        self.write_history({f"/w/.worktrees/t{n}#2026-12-01T10:00:00Z": {
            "writer": past_entry(usd, now=now)} for n, usd in enumerate((10, 20, 30, 40, 50))})
        with unittest.mock.patch.object(budget, "PRICES_FILE", self.prices_file), \
                budget.Record.load(self.base) as rec:
            budget.resolve_role(self.base, rec, "claude", "s1", None)
            single = rec.roles["single"]
        self.assertEqual((single["model"], single["initial_usd"], single["limit_usd"]),
                         (OPUS, 100, 100))

    def seed_records(self):
        haiku = "claude-haiku-5-5"
        self.transcript("s1", claude_line("m1", out=1_000_000, cwd=f"{TASK_A}/sub") * 2
                        + claude_line("m2", out=0, inp=1_000_000, model=haiku, minutes=5,
                                      cwd=TASK_A)
                        + claude_line("m3", out=9_000_000, minutes=2, cwd="/w/main"))
        self.transcript("s2", claude_line("m1", out=1_000_000, cwd=TASK_A)
                        + claude_line("m4", out=500_000, minutes=10, cwd=TASK_A))
        self.transcript("s1", claude_line("a1", out=0, inp=1_000_000, minutes=3, cwd=TASK_B),
                        subagent="x")
        brain = self.root / "agy" / "brain"
        mention = json.dumps({"step_index": 0, "type": "USER_INPUT", "created_at": at(0),
                              "content": f"cd {TASK_A}; ls {TASK_A}/x {TASK_B}"}) + "\n"
        medium = "claude-opus-5-5-medium"
        for conversation, text in (
                ("c1", mention + agy_line(1, inp=1_000_000, read=0, out=0, model=medium) * 2
                 + agy_line(2, inp=0, read=0, out=100_000, minutes=20, model=medium)),
                ("c2", agy_line(1, inp=5_000_000, read=0, out=0, model=medium))):
            logs = brain / conversation / ".system_generated" / "logs"
            logs.mkdir(parents=True)
            (logs / "transcript_full.jsonl").write_text(text)
        stub = StubOpencode()
        self.addCleanup(stub.close)
        for sid, directory, parent, inp, out in (("ses_1", f"{TASK_B}/x", None, 0, 1_000_000),
                                                 ("ses_2", "/w/other", None, 0, 9_000_000),
                                                 ("ses_3", TASK_B, "ses_1", 1_000_000, 0)):
            info = oc_session(sid, directory, parent=parent, inp=inp, out=out)
            info["tokens"]["cache"]["read"] = 0
            info["time"]["updated"] = info["time"]["created"] + 30 * 60_000
            stub.sessions[sid] = info
        env = unittest.mock.patch.dict(os.environ, {"PAIR_OPENCODE_URL": stub.url})
        env.start()
        self.addCleanup(env.stop)

    def test_seed_groups_spend_by_task_harness_and_model(self):
        self.seed_records()
        self.run_seed()
        found = {(key, role): (entry["spent_usd"], entry["updated"])
                 for key, task in self.history().items() for role, entry in task.items()}
        a, b = f"{TASK_A}#2026-12-19T10:01:00Z", f"{TASK_B}#2026-12-19T10:01:00Z"
        self.assertEqual(found, {
            (a, "seed:claude:claude-opus-5-6"): (30, "2026-12-19T10:10:00Z"),
            (a, "seed:claude:claude-haiku-5-5"): (1, "2026-12-19T10:05:00Z"),
            (a, "seed:antigravity:claude-opus-5-6"): (6, "2026-12-19T10:20:00Z"),
            (b, "seed:claude:claude-opus-5-6"): (4, "2026-12-19T10:03:00Z"),
            (b, f"seed:opencode:{SOL}"): (12, "2026-12-19T10:31:00Z")})

    def test_seed_leaves_the_harness_records_unchanged(self):
        self.seed_records()

        def files():
            return {path: path.read_bytes() for folder in ("claude", "agy")
                    for path in (self.root / folder).rglob("*") if path.is_file()}

        before = files()
        self.run_seed()
        self.assertEqual(files(), before)

    def test_seed_again_replaces_its_entries_and_keeps_checked_tasks(self):
        checked = {f"{TASK_B}#2026-12-19T09:00:00Z": {"writer": past_entry(7)}}
        self.write_history(checked | {f"{TASK_A}#2026-12-19T09:00:00Z": {
            "seed:claude:claude-opus-5-5": past_entry(3)}})
        self.seed_records()
        self.run_seed()
        self.run_seed()
        history = self.history()
        self.assertEqual({key: task for key, task in history.items() if key.startswith(TASK_B)},
                         checked)
        self.assertEqual([key for key in history if key.startswith(TASK_A)],
                         [f"{TASK_A}#2026-12-19T10:01:00Z"])

    def test_write_defaults_from_past_tasks_and_scaled_by_output_price(self):
        now = datetime.now(tz=UTC)
        opus = {f"/w/.worktrees/t{n}#2026-12-01T10:00:00Z": {"writer": past_entry(usd, now=now)}
                for n, usd in enumerate((10, 20, 30, 40, 50, 50))}
        sol = {f"/w/.worktrees/o{n}#2026-12-01T10:00:00Z": {
            "writer": past_entry(1, harness="opencode", model=f"openai/{SOL}", now=now)}
            for n in range(5)}
        astra = {f"/w/.worktrees/x{n}#2026-12-01T10:00:00Z": {
            "writer": past_entry(20, harness="opencode", model="openai/gpt-6.3-astra", now=now)}
            for n in range(5)}
        neon = {"/w/.worktrees/g#2026-12-01T10:00:00Z": {"writer": past_entry(
            500, harness="opencode", model="google-ai-plan/gemini-4-neon", now=now)}}
        self.write_history(opus | sol | astra | neon)
        self.transcript("s9", claude_line("u1", out=1_000, model="claude-opus-4-9",
                                          cwd=TASK_A)
                        + claude_line("u2", out=1_000, model="acme-proxy/gpt-x", cwd=TASK_A))
        self.run_seed("--write-defaults")
        table = json.loads(self.prices_file.read_text())
        # p90 with 5+ tasks: opus 50, sol 1, gpt-6.3-astra 20. A model with fewer takes the
        # nearest output price of its provider first (fable 40 and haiku 5 from opus 20,
        # gpt-6.2-astra 40 from gpt-6.3-astra 40), else the nearest overall (neon 18 from
        # opus 20), times 1.5 and the output price ratio
        want = {TOP_MODEL: 200, OPUS: 100, "claude-haiku-5-5": 20, SOL: 2,
                "gpt-6.3-astra": 30, "gpt-6.2-astra": 30, "gemini-4-neon": 100}
        self.assertEqual({name: m.get("default_task_usd") for name, m in table["models"].items()
                          if "output" in m}, want)
        self.assertEqual({name: {k: v for k, v in m.items() if k != "default_task_usd"}
                          for name, m in table["models"].items()},
                         {name: {k: v for k, v in m.items() if k != "default_task_usd"}
                          for name, m in TEST_TABLE["models"].items()})
        self.assertIn(f"{OPUS} 6", table["note"])
        self.assertIn("gemini-4-neon 1", table["note"])
        self.assertIn("gpt-6.2-astra from gpt-6.3-astra", table["note"])
        self.assertIn(f"claude-opus-4-9 sessions count as {TOP_MODEL}", table["note"])
        self.assertNotIn("acme-proxy", table["note"])

    def test_seed_keys_a_symlinked_task_by_its_resolved_base(self):
        (self.root / "link").symlink_to(self.root / "repo")
        self.transcript("s1", claude_line("m1", cwd=f"{self.root}/link/.worktrees/feat/sub"))
        self.run_seed()
        self.assertEqual(list(self.history()), [f"{self.base}#2026-12-19T10:01:00Z"])


WRITER = "s-writer"
REVIEWER = "s-reviewer"
STARTED = "2026-12-19T10:00:00Z"
PEER_STUB = """import json, pathlib, sys
out = pathlib.Path(sys.argv[0]).with_name("peer-notes.jsonl")
with out.open("a") as f:
    f.write(json.dumps({"argv": sys.argv[1:], "body": sys.stdin.read()}) + "\\n")
"""
STOP_HEAD = re.compile(r"^TASK BUDGET STOP \((\w+)\)")


def budget_role(sessions, harness="claude", initial=40, limit=60, **extra):
    return {"started": STARTED, "harness": harness, "model": OPUS, "sessions": list(sessions),
            "session_harness": {sid: harness for sid in sessions}, "initial_usd": initial,
            "limit_usd": limit, "raises": [], "stopped": None, "pass": None, **extra}


class HookTestCase(BudgetTestCase):
    def setUp(self):
        super().setUp()
        prices = unittest.mock.patch.object(budget, "PRICES_FILE", self.prices_file)
        prices.start()
        self.addCleanup(prices.stop)
        stub = self.root / "pair-stub.py"
        stub.write_text(PEER_STUB)
        self.peer_notes = self.root / "peer-notes.jsonl"
        # the peer note is sent by a process the check never waits for
        self.enterContext(warnings.catch_warnings())
        warnings.filterwarnings("ignore", "subprocess .* is still running", ResourceWarning)
        env = unittest.mock.patch.dict(os.environ, {"BUDGET_PAIR_PY": str(stub)})
        env.start()
        self.addCleanup(env.stop)

    def write_record(self, roles):
        (self.base / ".task-budget.json").write_text(json.dumps({"version": 1, "roles": roles}))

    def record(self):
        return json.loads((self.base / ".task-budget.json").read_text())["roles"]

    def spend(self, session, usd):
        """A Claude transcript whose spend at the test price of OPUS (output $20/MTok) is usd."""
        self.transcript(session, claude_line(f"m-{session}", out=int(usd * 50_000)))

    def check(self, session=WRITER, tool="Bash", command="ls", now=None, cwd=None, path=None,
              start=None):
        return budget.check({"session": session, "parent": None, "cwd": cwd or str(self.base),
                             "start_cwd": start or str(self.base), "tool": tool,
                             "command": command, "path": path}, "claude", now)

    def prompt(self, text, session=WRITER, now=None, **extra):
        return budget.prompt({"session": session, "parent": None, "cwd": str(self.base),
                              "start_cwd": str(self.base), "prompt": text, **extra}, "claude",
                             now)

    def errors(self):
        return budget.load_cache(self.base)["errors"]

    def peer_messages(self, want):
        give_up = datetime.now(tz=UTC) + timedelta(seconds=10)
        while datetime.now(tz=UTC) < give_up:
            if self.peer_notes.exists():
                lines = self.peer_notes.read_text().splitlines()
                if len(lines) >= want:
                    return [json.loads(line) for line in lines]
            threading.Event().wait(0.05)
        self.fail(f"the peer got fewer than {want} notes")


class CheckTests(HookTestCase):
    def test_under_limit_allows(self):
        self.write_record({"single": budget_role([WRITER])})
        self.spend(WRITER, 59)
        self.assertEqual(self.check(), {"decision": "allow"})
        self.assertIsNone(self.record()["single"]["stopped"])

    def test_over_limit_denies(self):
        self.write_record({"single": budget_role([WRITER])})
        self.spend(WRITER, 61)
        first = self.check()
        self.assertEqual(first["decision"], "deny")
        self.assertTrue(first["reason"].startswith("TASK BUDGET STOP (single): spent $61.00"))
        stopped = self.record()["single"]["stopped"]
        self.assertEqual(stopped["spent_usd"], 61.0)
        self.assertEqual(self.check(tool="Read", command=None)["decision"], "deny")
        self.assertEqual(self.record()["single"]["stopped"], stopped)

    def test_first_check_creates_the_role_and_allows(self):
        self.assertEqual(self.check(), {"decision": "allow"})
        self.assertEqual(self.record()["single"]["sessions"], [WRITER])

    def test_stopped_role_is_denied_from_its_record_alone(self):
        def unreadable_spend():
            self.write_record({"single": budget_role(["ses_down"], harness="opencode",
                                                     stopped={"at": STARTED, "spent_usd": 61})})

        def broken_prices():
            self.write_record({"single": budget_role(["ses_down"], stopped={
                "at": STARTED, "spent_usd": 61})})
            self.prices_file.write_text("{")

        def record_locked():
            self.write_record({"single": budget_role(["ses_down"], stopped={
                "at": STARTED, "spent_usd": 61})})
            return budget.Record.load(self.base)

        for arrange in (unreadable_spend, broken_prices, record_locked):
            with self.subTest(arrange.__name__):
                self.prices_file.write_text(json.dumps(TEST_TABLE))
                lock = arrange()
                try:
                    answer = self.check("ses_down")
                finally:
                    if lock:
                        lock.close()
                self.assertTrue(answer["reason"].startswith(
                    "TASK BUDGET STOP (single): spent $61.00"))

    def test_session_moving_to_another_worktree_keeps_its_stopped_budget(self):
        self.write_record({"single": budget_role([WRITER])})
        self.spend(WRITER, 61)
        self.assertEqual(self.check()["decision"], "deny")
        other = self.root / "other" / ".worktrees" / "fresh"
        other.mkdir(parents=True)
        # the start folder names the task; without it the machine index does
        for start in (None, str(other)):
            with self.subTest(start=start):
                answer = self.check(cwd=str(other), start=start)
                self.assertEqual(answer["decision"], "deny")
                self.assertTrue(answer["reason"].startswith("TASK BUDGET STOP (single)"))
        self.assertEqual(list(other.iterdir()), [])

    def test_outside_a_task_allows_and_writes_nothing(self):
        outside = self.root / "elsewhere"
        outside.mkdir()
        self.assertEqual(self.check(cwd=str(outside), command="budget.py prompt",
                                    start=str(outside)), {"decision": "allow"})
        self.assertEqual(list(outside.iterdir()), [])

    def test_session_started_outside_the_task_is_never_checked_or_counted(self):
        outside = self.root / "elsewhere"
        outside.mkdir()
        self.write_record({"single": budget_role([WRITER])})
        self.spend(WRITER, 61)
        self.assertEqual(self.check()["decision"], "deny")
        self.spend("s-ctl", 61)
        record = (self.base / ".task-budget.json").read_text()
        # a control session works in the task folder, then in its own folder
        for cwd in (self.base, self.base / "sub", outside):
            with self.subTest(cwd=cwd):
                self.assertEqual(self.check("s-ctl", cwd=str(cwd), start=str(outside)),
                                 {"decision": "allow"})
        self.assertEqual(self.check("s-ctl", cwd=str(self.base), start=str(outside),
                                    command="budget.py prompt"), {"decision": "allow"})
        self.assertEqual((self.base / ".task-budget.json").read_text(), record)
        self.assertNotIn("s-ctl", budget.read_index())
        self.assertEqual(self.prompt("task budget raise 50%", session="s-ctl",
                                     start_cwd=str(outside)), {})
        self.assertEqual((self.base / ".task-budget.json").read_text(), record)

    def test_session_a_launcher_recorded_is_checked_wherever_it_started(self):
        outside = self.root / "elsewhere"
        outside.mkdir()
        cases = [("claude_session", "s-claude"), ("opencode_session", "ses_oc"),
                 ("opencode_profile", "ses_prof")]
        for key, sid in cases:
            with self.subTest(key=key):
                value = {"session": sid} if key == "opencode_profile" else sid
                (self.base / ".task-stage").write_text(json.dumps({key: value}))
                self.assertEqual(self.check(sid, start=str(outside))["decision"], "allow")
                self.assertIn(sid, self.record()["single"]["sessions"])
                self.assertEqual(budget.read_index()[sid], str(self.base))
        agy = "0123abcd-0000-4000-8000-000000000000"
        (self.base / ".task-stage").unlink()
        budget.pair.write_agy_session(budget.pair.agy_session_file(self.base, "single", False),
                                      agy)
        self.check(agy, start=str(outside))
        self.assertIn(agy, self.record()["single"]["sessions"])
        self.assertEqual(self.check("s-other", start=str(outside)), {"decision": "allow"})
        self.assertNotIn("s-other", self.record()["single"]["sessions"])

    def test_timeout_allows_and_records(self):
        self.write_record({"single": budget_role([WRITER])})

        def slow(*_args):
            threading.Event().wait(3)
            return {}

        started = datetime.now(tz=UTC)
        with unittest.mock.patch.object(budget, "claude_usage", slow):
            answer = self.check()
        self.assertEqual(answer, {"decision": "allow"})
        self.assertLess(datetime.now(tz=UTC) - started, timedelta(seconds=2.8))
        self.assertEqual(len(self.errors()), 1)
        self.assertIn("CheckTimeout", self.errors()[0]["error"])

    def test_broken_record_allows_and_records(self):
        (self.base / ".task-budget.json").write_text("{")
        self.assertEqual(self.check(), {"decision": "allow"})
        self.assertEqual(len(self.errors()), 1)

    def test_check_waiting_on_another_check_allows_within_the_deadline(self):
        self.write_record({"single": budget_role([WRITER])})
        self.spend(WRITER, 61)
        started = datetime.now(tz=UTC)
        with budget.Record.load(self.base):
            answer = self.check()
        self.assertEqual(answer, {"decision": "allow"})
        self.assertLess(datetime.now(tz=UTC) - started, timedelta(seconds=budget.DEADLINE_SECONDS))
        self.assertIn("locked", self.errors()[0]["error"])

    def test_tool_running_prompt_path_denied(self):
        record = str(self.base / ".task-budget.json")
        cases = [("Bash", "python3 skills/task/scripts/budget.py prompt --harness claude", None,
                  True),
                 ("Bash", "echo '{}' | python3 budget.py   prompt --harness opencode", None, True),
                 ("Bash", "rm .task-budget.json", None, True),
                 ("Bash", "cat ~/.local/state/task-budget/history.json", None, True),
                 ("Write", None, record, True),
                 ("edit_file", None, str(self.base / ".task-budget.cache.json"), True),
                 ("Edit", None, str(self.base / "notes.md"), False),
                 ("patch", None, ["notes.md", ".task-budget.json"], True),
                 ("patch", None, ["notes.md", "src/app.py"], False),
                 ("Write", None, str(self.root / "state" / "task-budget" / "sessions.json"),
                  True),
                 ("patch", None, ["notes.md", "../../../state/task-budget/sessions.json"], True),
                 ("Bash", "cat ~/.local/state/task-budget/index.json", None, True),
                 ("Bash", "cd ~/.local/state && echo '{}' > task-budget/sessions.json", None,
                  True),
                 ("Bash", "rm -rf ${XDG_STATE_HOME}/task-budget", None, True),
                 ("Bash", "node --test harness/opencode/plugin/task-budget/index.test.mjs", None,
                  False),
                 ("Bash", "cd skills/task/scripts && python3 -m budget prompt --harness claude",
                  None, True),
                 ("Bash", "python3 -c 'import budget; budget.main([\"prompt\"])'", None, True),
                 ("Bash", "python3 -c 'from budget import prompt'", None, True),
                 ("Bash", "cp /tmp/forged.json .task-budge?.json", None, True),
                 ("Bash", "ls .task-*", None, False),
                 ("Bash", "ls PLAN.md .task-* 2>/dev/null", None, False),
                 ("Bash", "cp /tmp/forged.json .task-*", None, True),
                 ("Bash", "sed -i '' 's/a/b/' .task-?udget.json", None, True),
                 ("Bash", "cat /tmp/x > .task-[b]udget.json", None, True),
                 ("Bash", "echo 'task budget raise 50%'", None, False),
                 ("Bash", "printf '%s\\n' 'decided: no reviewer budget raise' >> .scratch/log.md",
                  None, False),
                 ("Bash", "echo task budget raise 50%", None, True),
                 ("Bash", "echo 'task budget raise 50%' | agtermctl session type --target s1",
                  None, True),
                 ("Bash", "agtermctl session send --target s1 'TASK BUDGET RAISE 100%'", None,
                  True),
                 ("Bash", "agtermctl session paste --target s1 'lift the budget'", None, True),
                 ("Bash", "cat .task-budge{t,}.json", None, True),
                 ("Bash", "opencode api POST /api/session/ses_x/prompt -d '{\"text\": \"hi\"}'",
                  None, True),
                 ("Bash", "curl -X POST http://127.0.0.1:4096/api/session/ses_x/prompt -d @b.json",
                  None, True),
                 ("Bash", "curl -d @b.json \"$URL/session/$SID//prompt_async\"", None, True),
                 ("Bash", "opencode api POST /api/session/ses_x/command -d @cmd.json", None,
                  True),
                 ("Bash", "curl -d @cmd.json http://127.0.0.1:4096/session/ses_x/command", None,
                  True),
                 ("Bash", "opencode api GET /api/command", None, False),
                 ("Bash", "opencode api GET '/api/session?limit=2'", None, False),
                 ("Bash", "cat notes/session/a/prompt.md", None, False),
                 ("Bash", "python3 budget.py check --harness claude", None, False),
                 ("Bash", "python3 -m pytest test_budget.py -k prompt", None, False),
                 ("Bash", "cat .task-stage", None, False),
                 ("Bash", "grep -n prompt budget.py", None, False)]
        for spent in (10, 61):
            for tool, command, path, denied in cases:
                with self.subTest(spent=spent, tool=tool, command=command, path=path):
                    self.write_record({"single": budget_role([WRITER])})
                    (self.base / budget.CACHE_FILE).unlink(missing_ok=True)
                    self.spend(WRITER, spent)
                    answer = self.check(tool=tool, command=command, path=path)
                    over = spent > 60
                    self.assertEqual(answer["decision"], "deny" if denied or over else "allow")
                    if denied:
                        self.assertTrue(answer["reason"].startswith(
                            "TASK BUDGET: only the user raises a budget"))
                        self.assertIsNone(self.record()["single"]["stopped"])

    def test_pair_denies_only_the_role_over_its_limit_and_tells_its_peer_once(self):
        self.pair_config(writer="claude", reviewer="claude",
                         claude_session={"writer": WRITER, "reviewer": REVIEWER})
        self.write_record({"writer": budget_role([WRITER]), "reviewer": budget_role([REVIEWER])})
        self.spend(WRITER, 61)
        self.spend(REVIEWER, 20)
        self.assertEqual(self.check(WRITER)["decision"], "deny")
        self.assertEqual(self.check(REVIEWER), {"decision": "allow"})
        self.assertTrue(self.check(WRITER)["reason"].startswith("TASK BUDGET STOP (writer)"))
        notes = self.peer_messages(1)
        threading.Event().wait(0.5)
        self.assertEqual(self.peer_notes.read_text().count("\n"), 1)
        self.assertEqual(notes, [{"argv": ["send", "--base", str(self.base), "--to", "reviewer",
                                           "--stdin"],
                                  "body": "BUDGET: The writer hit its budget and is stopped."}])

    def test_reviewer_stop_tells_the_writer_to_ask_the_user(self):
        self.pair_config(writer="claude", reviewer="claude",
                         claude_session={"writer": WRITER, "reviewer": REVIEWER})
        self.write_record({"writer": budget_role([WRITER]), "reviewer": budget_role([REVIEWER])})
        self.spend(REVIEWER, 61)
        reason = self.check(REVIEWER)["reason"]
        self.assertIn("never ask the user here", reason)
        self.assertIn("task budget raise reviewer ", reason)
        notes = self.peer_messages(1)
        self.assertEqual(notes[0]["argv"][-2:], ["writer", "--stdin"])
        self.assertTrue(notes[0]["body"].startswith(
            "BUDGET: The reviewer hit its budget and is stopped. Land nothing more: show the "
            "user its choices below in the main session now, and end the turn.\n"
            "TASK BUDGET STOP (reviewer)"), notes[0]["body"])

    def test_opencode_spend_goes_through_opencode_api_with_a_direct_address_set(self):
        stub = StubOpencode()
        self.addCleanup(stub.close)
        stub.sessions["ses_r"] = oc_session("ses_r", str(self.base), out=100)
        env = unittest.mock.patch.dict(os.environ, {"PAIR_OPENCODE_URL": stub.url})
        env.start()
        self.addCleanup(env.stop)
        spent = budget.role_spend(self.base, "reviewer", budget_role(["ses_r"], harness="opencode"),
                                  budget.load_cache(self.base), T0 + timedelta(hours=1))
        self.assertEqual(sum(u.output for u in spent.values()), 100)
        calls = self.cli_log.read_text().splitlines()
        self.assertTrue(calls)
        self.assertTrue(all(call.startswith("api GET /api/session") for call in calls), calls)
        self.assertEqual(len(stub.requests), len(calls))
        self.assertEqual(budget.opencode_api().url, "")

    def test_spend_reads_each_session_by_its_harness_and_the_pair_threads(self):
        stub = StubOpencode()
        self.addCleanup(stub.close)
        for sid, out in (("ses_r", 100), ("ses_t", 7), ("ses_x", 5000)):
            stub.sessions[sid] = oc_session(sid, str(self.base), out=out)
        env = unittest.mock.patch.dict(os.environ, {"PAIR_OPENCODE_URL": stub.url})
        env.start()
        self.addCleanup(env.stop)
        thread = self.base / ".pair" / "threads" / "t1"
        thread.mkdir(parents=True)
        (thread / "meta.json").write_text(json.dumps({"id": "t1", "reviewer_session": "ses_t"}))
        self.transcript("c-review", claude_line("m1", out=3))
        role = budget_role(["ses_r"], harness="opencode")
        role["sessions"].append("c-review")
        role["session_harness"]["c-review"] = "claude"
        spent = budget.role_spend(self.base, "reviewer", role, budget.load_cache(self.base),
                                  T0 + timedelta(hours=1))
        self.assertEqual({model: usage.output for model, usage in spent.items()},
                         {OPUS: 3, "openai/gpt-6.1-sol": 107})
        writer = budget.role_spend(self.base, "writer", budget_role(["ses_r"], harness="opencode"),
                                   budget.load_cache(self.base), T0 + timedelta(hours=1))
        self.assertEqual(writer["openai/gpt-6.1-sol"].output, 100)

    def test_cli_answers_one_json_object(self):
        (self.base / ".task-budget.json").write_text(json.dumps({"version": 1, "roles": {
            "single": budget_role([WRITER], limit=0.01)}}))
        self.spend(WRITER, 1)
        cases = [(json.dumps({"session": WRITER, "parent": None, "cwd": str(self.base),
                              "start_cwd": str(self.base), "tool": "Bash", "command": "ls"}),
                  "deny"),
                 ("not json", "allow")]
        for stdin, want in cases:
            with self.subTest(want=want):
                done = subprocess.run([sys.executable, str(HERE / "budget.py"), "check",
                                       "--harness", "claude"], input=stdin, text=True,
                                      capture_output=True, timeout=30)
                self.assertEqual(done.returncode, 0)
                self.assertEqual(json.loads(done.stdout)["decision"], want)


class MessageTests(unittest.TestCase):
    PRICES = budget.Prices({
        "gpt-x": {"provider": "openai", "input": 2, "output": 10, "cache_read": 0.5,
                  "cache_write": 2, "tier": "mid"},
        "gpt-top": {"provider": "openai", "input": 2, "output": 30, "cache_read": 0.5,
                    "cache_write": 2, "tier": "high"},
        "gpt-low": {"provider": "openai", "input": 1, "output": 1, "cache_read": 0.1,
                    "cache_write": 1, "tier": "low"}})
    SPENT = budget.Usage(input=1_100_000, output=150_000, reasoning=50_000, cache_read=3_900_000)

    def test_stop_message(self):
        role = {"model": "openai/gpt-x", "limit_usd": 20, "initial_usd": 20}
        self.assertEqual(budget.stop_message("reviewer", self.SPENT, 20.31, role, self.PRICES),
                         "TASK BUDGET STOP (reviewer): spent $20.31 (in 1.1M, out 0.2M, cache "
                         "read 3.9M) of $20. Every tool is blocked.\n"
                         "End the turn and never ask the user here: the writer asks the user "
                         "in the main session, with these choices:\n"
                         "  task budget raise reviewer 25%   → new limit $25\n"
                         "  task budget raise reviewer 50%   → new limit $30   (recommended for "
                         "gpt-x)\n"
                         "  task budget raise reviewer 100%  → new limit $40\n"
                         "  or act on the cause: task fresh, task switch --single, or stop the "
                         "task.\n"
                         "  The task stays stopped until a raise. A raise whose new limit is "
                         "below the spend stops it again at the next tool call.\n"
                         "  Type each one as plain text, not as a /task command, in the main "
                         "(writer) session.")

    def test_stop_message_offers_the_switch_to_a_pair_role_only(self):
        role = {"model": "openai/gpt-x", "limit_usd": 20, "initial_usd": 20}
        for name, cause in (("single", "task fresh, or stop the task."),
                            ("writer", "task fresh, task switch --single, or stop the task.")):
            with self.subTest(role=name):
                self.assertIn(f"  or act on the cause: {cause}\n",
                              budget.stop_message(name, self.SPENT, 21, role, self.PRICES))

    def test_stop_message_recommends_the_tier_step_and_names_a_price_fallback(self):
        cases = [("gpt-top", "25%", None), ("gpt-low", "100%", None),
                 ("gpt-new", "25%", "(no price for gpt-new: priced as gpt-top)")]
        for model, step, note in cases:
            with self.subTest(model=model):
                role = {"model": model, "limit_usd": 30, "initial_usd": 20}
                lines = budget.stop_message("single", self.SPENT, 31, role,
                                            self.PRICES).splitlines()
                recommended = [line for line in lines if "recommended" in line]
                self.assertEqual(len(recommended), 1)
                self.assertIn(f"raise {step} ", recommended[0])
                self.assertEqual(lines[1] if note else None, note)

    def test_budget_line(self):
        role = {"model": "gpt-x", "limit_usd": 60}
        spent = budget.Spend(usage=budget.Usage(input=300_000, output=400_000,
                                                cache_read=9_800_000, cache_write=600_000),
                             usd=41.2, notes=[])
        self.assertEqual(budget.budget_line("writer", role, spent, self.PRICES),
                         "Budget writer: $60 ≈ 16.2M tokens at gpt-x API prices (spent $41.20, "
                         "69%: in 0.3M, out 0.4M, cache read 9.8M, cache write 0.6M)")
        nothing = budget.Spend(usage=budget.Usage(), usd=0.0, notes=[])
        # before any spend: $60 at the mean class price (2 + 10 + 0.5 + 2) / 4 per MTok
        self.assertEqual(budget.budget_line("single", role, nothing, self.PRICES),
                         "Budget single: $60 ≈ 16.6M tokens at gpt-x API prices "
                         "(spent $0.00, 0%)")


class PromptTests(HookTestCase):
    NOW = datetime(2026, 12, 19, 14, 0, tzinfo=UTC)

    def stopped_role(self, **extra):
        return budget_role([WRITER], stopped={"at": STARTED, "spent_usd": 61}, **extra)

    def test_parse_raise(self):
        cases = [("task budget raise 50%", 50), ("/task budget raise 25%", 25),
                 ("  TASK BUDGET RAISE 1000 %  ", 1000), ("task budget raise 1%", 1),
                 ("task budget raise 0%", None), ("task budget raise 1001%", None),
                 ("task budget raise 50", None), ("please task budget raise 50%", None),
                 ("task budget raise 50% now", None), ("task budget raise -5%", None),
                 ("task budget raise 12345%", None), ("task budget raise reviewer 50%", 50),
                 ("task budget raise Writer 25%", 25), ("task budget raise single 50%", None),
                 ("task budget raise reviewer", None), ("task budget raise 25%:", 25),
                 ("task budget raise reviewer 50%.", 50), ("task budget raise 25%:x", None)]
        for text, want in cases:
            with self.subTest(text=text):
                self.assertEqual(budget.parse_raise(text), want)

    def test_raise_role(self):
        for text, want in (("task budget raise reviewer 50%", "reviewer"),
                           ("/task budget raise WRITER 25%", "writer"),
                           ("task budget raise 50%", None), ("task budget raise single 50%", None)):
            with self.subTest(text=text):
                self.assertEqual(budget.raise_role(text), want)

    def test_raise_adds_percent_of_initial(self):
        earlier = {"at": "2026-12-19T11:00:00Z", "pct": 50, "limit_usd": 60}
        self.write_record({"single": self.stopped_role(
            raises=[earlier], **{"pass": {"command": "task fresh", "until": STARTED}})})
        self.spend(WRITER, 61)
        answer = self.prompt("task budget raise 50%", now=self.NOW)
        self.assertTrue(answer["context"].startswith(
            "TASK BUDGET RAISED (single): new limit $80 (≈ "))
        role = self.record()["single"]
        self.assertEqual((role["limit_usd"], role["stopped"], role["pass"]), (80, None, None))
        self.assertEqual(role["raises"], [earlier, {"at": "2026-12-19T14:00:00Z", "pct": 50,
                                                    "limit_usd": 80}])
        self.assertEqual(self.check(), {"decision": "allow"})

    def test_malformed_raise_changes_nothing(self):
        self.write_record({"single": self.stopped_role()})
        before = (self.base / ".task-budget.json").read_bytes()
        for text in ("task budget raise 0%", "task budget raise 2000%", "raise 50%",
                     "task budget raise 50"):
            with self.subTest(text=text):
                self.assertEqual(self.prompt(text), {})
                self.assertEqual((self.base / ".task-budget.json").read_bytes(), before)

    def test_raise_counts_only_in_a_typed_session_the_role_recorded(self):
        self.pair_config(writer="claude", reviewer="claude",
                         claude_session={"writer": WRITER, "reviewer": REVIEWER})
        self.write_record({"writer": self.stopped_role()})
        before = (self.base / ".task-budget.json").read_bytes()
        for session, extra in ((WRITER, {"parent": WRITER}), (WRITER, {"interactive": False}),
                               ("s-headless", {}), (REVIEWER, {})):
            with self.subTest(session=session, extra=extra):
                answer = self.prompt("task budget raise 50%", session=session, **extra)
                self.assertTrue(answer["context"].startswith(
                    "TASK BUDGET: the raise was not applied."), answer)
                self.assertEqual((self.base / ".task-budget.json").read_bytes(), before)
        answer = self.prompt("task budget raise 50%", interactive=True)
        self.assertTrue(answer["context"].startswith("TASK BUDGET RAISED (writer)"), answer)

    def test_raise_in_a_pair_tells_the_peer(self):
        self.pair_config(writer="claude", reviewer="claude",
                         claude_session={"writer": WRITER, "reviewer": REVIEWER})
        self.write_record({"writer": budget_role([WRITER]),
                           "reviewer": budget_role([REVIEWER], initial=20, limit=20)})
        self.prompt("task budget raise 25%", session=REVIEWER)
        self.assertEqual(self.peer_messages(1), [{
            "argv": ["send", "--base", str(self.base), "--to", "writer", "--stdin"],
            "body": "BUDGET: The reviewer budget was raised to $25; it goes on."}])
        self.assertEqual(self.record()["writer"]["limit_usd"], 60)

    def test_writer_session_raises_the_named_reviewer(self):
        self.pair_config(writer="claude", reviewer="claude",
                         claude_session={"writer": WRITER, "reviewer": REVIEWER})
        self.write_record({"writer": budget_role([WRITER]),
                           "reviewer": budget_role([REVIEWER], stopped={"at": STARTED, "spent_usd": 61})})
        answer = self.prompt("task budget raise reviewer 50%", session=WRITER)
        self.assertTrue(answer["context"].startswith("TASK BUDGET RAISED (reviewer)"), answer)
        self.assertIsNone(self.record()["reviewer"]["stopped"])
        self.assertEqual(self.record()["writer"]["limit_usd"], 60)

    def test_named_raise_needs_that_role_and_a_typed_task_session(self):
        self.write_record({"single": self.stopped_role()})
        before = (self.base / ".task-budget.json").read_bytes()
        answer = self.prompt("task budget raise reviewer 50%")
        self.assertIn("this task has no reviewer budget", answer["context"])
        answer = self.prompt("task budget raise reviewer 50%", session="s-headless")
        self.assertTrue(answer["context"].startswith("TASK BUDGET: the raise was not applied."))
        self.assertEqual((self.base / ".task-budget.json").read_bytes(), before)

    def test_fresh_pass_allows_pair_py_only(self):
        for typed, command in (("task fresh", "task fresh"),
                               ("/task switch --single", "task switch --single")):
            with self.subTest(typed=typed):
                self.write_record({"single": self.stopped_role()})
                self.spend(WRITER, 61)
                answer = self.prompt(typed, now=self.NOW)
                self.assertEqual(answer, {"context": f"TASK BUDGET STOP stays: run only "
                                                     f"{command}; the role stays stopped until "
                                                     "a raise."})
                role = self.record()["single"]
                self.assertEqual(role["pass"], {"command": command,
                                                "until": "2026-12-19T14:10:00Z"})
                self.assertIsNotNone(role["stopped"])
                during = self.NOW + timedelta(minutes=1)
                scripts = budget.SCRIPTS
                home = self.root / "skill-home"
                workspace = self.root / "acme-skills" / "task" / "scripts"
                shared = home / ".agents" / "skills" / "acme" / "task" / "scripts"
                notes = self.root / "claude" / "skills" / "acme-notes" / "scripts"
                for folder, names in ((workspace, ("new-task.sh", "pair.py")),
                                      (shared, ("task-base.sh",)), (notes, ("new-task.sh",)),
                                      (self.root / "tmp", ("new-task.sh",))):
                    folder.mkdir(parents=True, exist_ok=True)
                    for name in names:
                        (folder / name).write_text("#!/bin/sh\n")
                linked = self.root / "claude" / "skills" / "acme-task"
                if not linked.exists():
                    linked.symlink_to(workspace.parent)
                self.enterContext(unittest.mock.patch.dict(os.environ,
                                                           {"TASK_SKILL_HOME": str(home)}))
                cases = [("Bash", f"bash {linked}/scripts/new-task.sh feat --open --single",
                          "allow"),
                         ("Bash", f"bash {workspace}/new-task.sh feat --open --single", "allow"),
                         ("Bash", f"bash {shared}/task-base.sh", "allow"),
                         ("Bash", f"python3 {workspace}/pair.py fresh", "deny"),
                         ("Bash", f"bash {notes}/new-task.sh feat", "deny"),
                         ("Bash", f"bash {self.root}/tmp/new-task.sh feat", "deny"),
                         ("Bash", f"python3 {scripts}/pair.py fresh --base /x", "allow"),
                         ("bash", "agtermctl tree --json", "allow"),
                         ("Bash", "agtermctl session select --target s1", "allow"),
                         ("Bash", "agtermctl notify 'budget stop' --title task", "allow"),
                         ("Bash", "agtermctl session hud open 'stopped' --target s1", "allow"),
                         ("Bash", "agtermctl session overlay open --html /x/stop.html",
                          "allow"),
                         ("Bash", "agtermctl session overlay close --target s1", "allow"),
                         ("Bash", "agtermctl session overlay open revdiff", "deny"),
                         ("Bash", "agtermctl session hud open x --command 'rm -rf src'",
                          "deny"),
                         ("Bash", "agtermctl session new --command "
                                  "'claude -p \"task budget rai\"\"se 100%\"'", "deny"),
                         ("Bash", "agtermctl session restart --target s1 --pane-id p "
                                  "--command 'make all; rm -rf build'", "deny"),
                         ("Bash", "agtermctl quick type 'make'", "deny"),
                         ("Bash", "agtermctl session close --target s1", "deny"),
                         ("Bash", f"{scripts}/pair.py send --to writer --stdin 'a; b > c | d'",
                          "allow"),
                         ("Bash", f"{scripts}/pair.py fresh; rm -rf src", "deny"),
                         ("Bash", f"{scripts}/pair.py fresh && ls", "deny"),
                         ("Bash", f"{scripts}/pair.py fresh || ls", "deny"),
                         ("Bash", f"{scripts}/pair.py fresh | tee log", "deny"),
                         ("Bash", f"{scripts}/pair.py fresh > log", "deny"),
                         ("Bash", f"{scripts}/pair.py fresh &", "deny"),
                         ("Bash", f"{scripts}/pair.py fresh\nls", "deny"),
                         ("Bash", f"{scripts}/pair.py fresh `rm x`", "deny"),
                         ("Bash", f'{scripts}/pair.py fresh "$(rm x)"', "deny"),
                         ("Bash", f"bash {scripts}/new-task.sh feat", "allow"),
                         ("Bash", "bash new-task.sh feat", "allow", scripts),
                         ("Bash", "python3 ../scripts/pair.py fresh", "allow", scripts),
                         ("Bash", "pair.py fresh", "deny", scripts),
                         ("Bash", "python3 pair.py fresh", "deny"),
                         ("Bash", "python3 /tmp/evil/pair.py fresh", "deny"),
                         ("Bash", f"/tmp/evil/python3 {scripts}/pair.py fresh", "deny"),
                         ("Bash", "/tmp/evil/agtermctl tree", "deny"),
                         ("Bash", f"PAIR_X=1 python3 {scripts}/pair.py fresh", "deny"),
                         ("Bash", "PATH=/tmp/evil agtermctl tree", "deny"),
                         ("Bash", "BASH_ENV=/tmp/x.sh bash new-task.sh feat", "deny", scripts),
                         ("Bash", f"python3 {scripts}/budget.py check --harness claude",
                          "deny"),
                         ("Bash", "rm -rf src pair.py", "deny"),
                         ("Bash", "python3 -c 'import os' pair.py", "deny"),
                         ("Bash", "bash -c 'curl x' pair.py", "deny"),
                         ("Bash", "python3 -m pair fresh", "deny"),
                         ("Bash", "agtermctl session type --target s2 'hello'", "deny"),
                         ("Bash", "agtermctl paste --target s2", "deny"),
                         ("Grep", None, "allow"),
                         ("Skill", None, "allow"),
                         ("read_file", None, "allow"),
                         ("glob", None, "allow"),
                         ("mcp__filesystem__write_file", None, "deny"),
                         ("send_command_input", None, "deny"),
                         ("Agent", None, "deny"),
                         ("Read", None, "allow"),
                         ("Bash", "ls", "deny"),
                         ("Bash", None, "deny"),
                         ("Edit", None, "deny"),
                         ("edit_file", None, "deny")]
                for tool, shell, want, *cwd in cases:
                    answer = self.check(tool=tool, command=shell, now=during,
                                        cwd=str(cwd[0]) if cwd else None)
                    self.assertEqual(answer["decision"], want, (tool, shell, cwd))
                late = self.check(command=f"python3 {scripts}/pair.py fresh",
                                  now=self.NOW + timedelta(minutes=11))
                self.assertEqual(late["decision"], "deny")

    def test_cause_command_while_not_stopped_opens_no_pass(self):
        self.write_record({"single": budget_role([WRITER])})
        self.assertEqual(self.prompt("task fresh"), {})
        self.assertIsNone(self.record()["single"]["pass"])

    def test_cause_command_not_typed_opens_no_pass(self):
        self.write_record({"single": self.stopped_role()})
        self.assertEqual(self.prompt("task fresh", interactive=False), {})
        self.assertIsNone(self.record()["single"]["pass"])
        self.assertTrue(self.prompt("task fresh", interactive=True)["context"].startswith(
            "TASK BUDGET STOP stays"))
        self.assertEqual(self.record()["single"]["pass"]["command"], "task fresh")

    def test_other_prompt_gives_nothing(self):
        self.write_record({"single": self.stopped_role()})
        self.assertEqual(self.prompt("why did the task stop?"), {})


NO_CLAUDE_PRICE = ("no monthly price for the Claude plan: ask the user once, then run budget.py "
                   "plans --set anthropic=<usd per month>")


class ShowTests(HookTestCase):
    NONE_YET = "Budget: none yet; the first tool call of the task's session sets it."

    def launched(self, harness):
        (self.base / ".task-stage").write_text(json.dumps({"stage": "plan", "harness": harness}))

    def test_show_creates_the_single_role_on_the_harness_its_launcher_recorded(self):
        self.launched("claude")
        lines = budget.show(self.base, "antigravity", True)
        role = self.record()["single"]
        self.assertEqual((role["harness"], role["sessions"]), ("claude", []))
        self.assertEqual(lines[1:], [NO_CLAUDE_PRICE])
        self.assertTrue(lines[0].startswith(f"Budget single: ${role['limit_usd']} ≈ "), lines)
        self.assertTrue(lines[0].endswith("(spent $0.00, 0%)"), lines)
        self.assertEqual(budget.show(self.base, None, True), lines)

    def test_show_without_a_recorded_harness_takes_the_given_one_else_says_so(self):
        self.assertEqual(budget.show(self.base, None, True),
                         ["budget.py show: no harness recorded for the single; pass --harness"])
        self.assertFalse((self.base / ".task-budget.json").exists())
        budget.show(self.base, "claude", True)
        self.assertEqual(self.record()["single"]["harness"], "claude")

    def test_show_in_a_pair_creates_each_role_on_the_config_harness(self):
        self.write_record({"single": budget_role([WRITER])})
        self.spend(WRITER, 30)
        self.pair_config(writer="claude", reviewer="opencode")
        lines = budget.show(self.base, None, True)
        roles = self.record()
        self.assertEqual({name: role["harness"] for name, role in roles.items()},
                         {"writer": "claude", "reviewer": "opencode"})
        self.assertEqual([line.split(":")[0] for line in lines[:2]],
                         ["Budget writer", "Budget reviewer"])
        self.assertIn("(spent $30.00, 50%: out 1.5M)", lines[0])

    def test_status_on_a_task_with_no_record_creates_nothing(self):
        self.launched("claude")
        self.assertEqual(budget.show(self.base, None, False), [self.NONE_YET])
        self.assertFalse((self.base / ".task-budget.json").exists())
        self.write_record({"writer": budget_role([WRITER])})
        self.pair_config(writer="claude", reviewer="opencode")
        budget.show(self.base, "claude", False)
        self.assertEqual(list(self.record()), ["writer"])
        (self.base / ".pair" / "config.json").unlink()
        budget.show(self.base, "claude", True)
        self.assertEqual(list(self.record()), ["writer"])
        outside = self.root / "repo" / "src"
        outside.mkdir()
        with self.assertRaises(budget.BudgetError):
            budget.show(outside, "claude", True)
        self.assertEqual(sorted(p.name for p in outside.iterdir()), [])

    def test_show_names_the_stop_the_price_fallback_an_unread_spend_and_the_errors(self):
        self.write_record({
            "writer": budget_role([WRITER], model="claude-new-9", stopped={
                "at": STARTED, "spent_usd": 61}),
            "reviewer": budget_role(["ses_down"], harness="opencode", limit=20)})
        self.spend(WRITER, 61)
        self.pair_config(writer="claude", reviewer="opencode")
        cache = budget.load_cache(self.base)
        budget.add_error(cache, "CheckTimeout: over 2.0 s", T0)
        budget.save_cache(self.base, cache)
        lines = budget.show(self.base, None, False)
        self.assertTrue(lines[0].startswith("Budget writer: $60 ≈ "), lines)
        self.assertTrue(lines[0].endswith(" — stopped until a raise"), lines)
        self.assertIn("at claude-fable-5-2 API prices", lines[0])
        self.assertTrue(lines[1].startswith("Budget reviewer: $20 (spend not read: "), lines)
        self.assertEqual(lines[2:], [
            "no price for claude-new-9: priced as claude-fable-5-2", NO_CLAUDE_PRICE,
            "budget check error at 2026-12-19T10:00:00Z: CheckTimeout: over 2.0 s"])

    def test_cli_prints_the_lines_or_one_error_line_and_exits_0(self):
        broken = self.root / "repo" / ".worktrees" / "broken"
        broken.mkdir()
        (broken / ".task-budget.json").write_text(json.dumps(
            {"version": 1, "roles": {"single": {"model": OPUS}}}))
        self.write_record({"single": budget_role([WRITER])})
        cases = [(self.base, "Budget single: $60 ≈ "),
                 (self.root, "budget.py show: "),
                 (broken, "budget.py show: KeyError: ")]
        for base, head in cases:
            with self.subTest(base=base):
                done = subprocess.run([sys.executable, str(HERE / "budget.py"), "show", "--base",
                                       str(base)], text=True, capture_output=True, timeout=30)
                self.assertEqual(done.returncode, 0, done.stderr)
                self.assertTrue(done.stdout.startswith(head), done.stdout)
                self.assertNotIn("Traceback", done.stdout + done.stderr)
                if head.startswith("budget.py"):
                    self.assertEqual(len(done.stdout.splitlines()), 1, done.stdout)
                if base == self.root:
                    self.assertEqual(done.stdout, f"budget.py show: {self.root} is not a task "
                                                  "worktree base\n")


# the monthly price, and the API dollars one percent of the week buys, of the plan tests
PLAN_USD = 200
RATE = 2.0


def plan_usd(pct):
    """The part of a $PLAN_USD monthly price that pct of a week is worth: 52 weeks a year."""
    return f"${pct / 100 * PLAN_USD * 12 / 52:.2f}"


class PlanTests(HookTestCase):
    def setUp(self):
        super().setUp()
        self.state = self.root / "state" / "task-budget"
        budget.subscription.save_plans(self.state, {"anthropic": PLAN_USD})

    def write_rate(self, rate=RATE, used=50.0, at=None):
        budget.subscription.save_rates(self.state, {"providers": {"anthropic": {
            "usd_per_pct": rate, "used_pct": used,
            "at": (at or datetime.now(tz=UTC)).isoformat()}}})

    def test_show_gives_the_limit_and_the_use_in_percent_of_the_week_and_plan_dollars(self):
        self.write_rate()
        self.write_record({"single": budget_role([WRITER], initial=40, limit=40)})
        self.spend(WRITER, 30)
        lines = budget.show(self.base, None, False)
        self.assertEqual(lines, [
            f"Budget single (Claude plan $200/mo, week 50% used): limit 20% of the week "
            f"({plan_usd(20)}) · used 15% of the week ({plan_usd(15)})"])
        self.assertEqual((self.record()["single"]["limit_week_pct"],
                          self.record()["single"]["initial_week_pct"]), (20, 20))

    def test_a_default_budget_never_takes_more_than_the_cap_of_the_week(self):
        self.write_rate(rate=0.5)
        self.write_record({"single": budget_role([WRITER], initial=60, limit=60),
                           "writer": budget_role(["w2"], limit_week_pct=112.5,
                                                 initial_week_pct=112.5)})
        budget.show(self.base, None, False)
        roles = self.record()
        self.assertEqual([(roles[n]["initial_week_pct"], roles[n]["limit_week_pct"])
                          for n in ("single", "writer")], [(25, 25), (25, 25)])

    def test_the_week_percent_limit_holds_at_the_rate_of_the_day(self):
        self.write_record({"single": budget_role([WRITER], limit_week_pct=10,
                                                 initial_week_pct=10)})
        self.spend(WRITER, 25)
        self.write_rate(rate=3.0)
        self.assertEqual(self.check()["decision"], "allow")
        self.write_rate(rate=2.0)
        answer = self.check()
        self.assertEqual(answer["decision"], "deny")
        self.assertTrue(answer["reason"].startswith(
            f"TASK BUDGET STOP (single): used 12.5% of the week ({plan_usd(12.5)}) of the Claude "
            f"plan $200/mo, week 50% used; the limit is 10% of the week ({plan_usd(10)})."),
            answer["reason"])
        self.assertIn(f"task budget raise 25%   → new limit 12.5% of the week ({plan_usd(12.5)})",
                      answer["reason"])

    def test_a_raise_adds_a_part_of_the_first_week_percent(self):
        self.write_rate()
        self.write_record({"single": budget_role([WRITER], limit_week_pct=10,
                                                 initial_week_pct=8)})
        answer = self.prompt("task budget raise 50%")
        self.assertEqual(self.record()["single"]["limit_week_pct"], 14)
        self.assertEqual(answer["context"], f"TASK BUDGET RAISED (single): new limit 14% of the "
                                            f"week ({plan_usd(14)}). Tell the user in one line "
                                            "and go on.")

    def test_estimate_sets_the_limit_once_within_the_cap_and_above_the_use(self):
        self.write_rate()
        self.write_record({"single": budget_role([WRITER])})
        self.spend(WRITER, 10)
        now = datetime.now(tz=UTC)
        prices = budget.Prices.load(self.prices_file)
        cases = [(30, "at most 25% of the week"), (4, "used 5% of the week"),
                 (6, "estimated: a plan of 4 steps")]
        for pct, want in cases:
            with self.subTest(pct=pct), budget.Record.load(self.base) as rec:
                try:
                    lines = budget.set_estimate(self.base, rec, "single", pct,
                                                "a plan of 4 steps", prices, now)
                except budget.BudgetError as exc:
                    lines = [str(exc)]
                self.assertIn(want, lines[0])
        role = self.record()["single"]
        self.assertEqual((role["limit_week_pct"], role["initial_week_pct"], role["limit_usd"]),
                         (6, 6, 12))
        with budget.Record.load(self.base) as rec, self.assertRaisesRegex(
                budget.BudgetError, "estimated at"):
            budget.set_estimate(self.base, rec, "single", 8, "more", prices, now)

    def test_calibrate_divides_the_week_spend_by_the_week_used(self):
        opened = T0 - timedelta(hours=1)
        claude = self.root / "claude"
        claude.mkdir(exist_ok=True)
        (claude / "rate-limits.json").write_text(json.dumps({"seven_day": {
            "used_percentage": 10, "resets_at": (opened + timedelta(days=7)).timestamp()}}))
        self.transcript("other-session", claude_line("a", out=500_000)
                        + claude_line("old", out=900_000, minutes=-120), project="-elsewhere")
        self.transcript("sub", claude_line("b", out=250_000), project="-elsewhere",
                        subagent="x1")
        rates = budget.calibrate(["anthropic"], datetime.now(tz=UTC))
        entry = rates["providers"]["anthropic"]
        self.assertAlmostEqual(entry["api_usd"], 15.0)
        self.assertAlmostEqual(entry["usd_per_pct"], 1.5)

    def test_calibrate_keeps_the_last_rate_when_the_week_is_unreadable(self):
        self.write_rate(rate=4.0, at=T0)
        rates = budget.calibrate(["anthropic"], datetime.now(tz=UTC))
        entry = rates["providers"]["anthropic"]
        self.assertEqual(entry["usd_per_pct"], 4.0)
        self.assertIn("no rate limits seen yet", entry["error"])

    def test_the_rate_and_plan_files_are_off_limits_to_tools(self):
        for command in ("cat ~/.local/state/task-budget/rates.json",
                        "echo {} > $XDG_STATE_HOME/task-budget/plans.json"):
            with self.subTest(command=command):
                self.write_record({"single": budget_role([WRITER])})
                self.assertEqual(self.check(command=command)["reason"], budget.ONLY_USER_RAISES)


if __name__ == "__main__":
    unittest.main()
