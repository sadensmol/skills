"""Tests for model_eval.py and model_policy_sync.py. Run: python3 -m unittest -v harness/test_model_eval.py"""

from __future__ import annotations

import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from typing import Any
from unittest import mock

REPO = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(REPO / "harness"))

import model_eval  # noqa: E402
import model_policy_sync  # noqa: E402


def make_runner(
    model: str,
    effort: str,
    *,
    status: model_eval.EvalStatus = model_eval.EvalStatus.OK,
    latency_ms: int = 900,
    tokens_in: int = 600,
    tokens_out: int = 50,
    rule_id: str = "llm.pick",
    reason: str = "chosen by cheap evaluator",
) -> model_eval.RunnerFn:
    def _run(
        eval_cfg: dict[str, Any], prompt: str, req: dict[str, Any], timeout_s: float
    ) -> model_eval.RunnerResult:
        raw = (
            model_eval.ModelPick(model=model, effort=effort)
            if status == model_eval.EvalStatus.OK
            else None
        )
        return model_eval.RunnerResult(
            status=status,
            raw_pick=raw,
            rule_id=rule_id,
            reason=reason,
            latency_ms=latency_ms,
            tokens_in=tokens_in,
            tokens_out=tokens_out,
        )

    return _run


class ModelEvalTest(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        self.state = Path(self._tmp.name) / "xdg_state"
        self._env = mock.patch.dict(
            os.environ,
            {"XDG_STATE_HOME": str(self.state)},
            clear=False,
        )
        self._env.start()
        os.environ.pop("MODEL_EVAL_MODE", None)
        os.environ.pop("MODEL_EVAL_ENGINE", None)

    def tearDown(self) -> None:
        self._env.stop()
        self._tmp.cleanup()

    def test_per_harness_cheap_cli_runner_parses_and_strips_agy_env(self) -> None:
        cases = [
            (
                "claude-code",
                "anthropic",
                {
                    "structured_output": {
                        "selected_model": "claude-haiku-5-5",
                        "effort": "low",
                        "rule_id": "execute.low",
                        "reason": "simple script run",
                        "confidence": 0.92,
                    },
                    "usage": {"input_tokens": 500, "output_tokens": 45},
                },
                "--json-schema",
            ),
            (
                "opencode",
                "openai",
                {
                    "part": {
                        "text": json.dumps(
                            {
                                "selected_model": "openai/gpt-6-luna",
                                "effort": "low",
                                "rule_id": "execute.low",
                                "reason": "simple script run",
                                "confidence": 0.9,
                            }
                        ),
                        "tokens": {"input": 420, "output": 40},
                    }
                },
                "--standalone",
            ),
            (
                "antigravity",
                "google",
                {
                    "structured_output": {
                        "selected_model": "google-ai-plan/gemini-3.5-flash-lite",
                        "effort": "low",
                        "rule_id": "execute.low",
                        "reason": "simple script run",
                        "confidence": 0.88,
                    },
                    "response": "{\"selected_model\":\"google-ai-plan/gemini-3.5-flash-lite\"}\n{\"selected_model\":\"google-ai-plan/gemini-3.5-flash-lite\"}",
                    "usage": {"input_tokens": 380, "output_tokens": 35},
                },
                "--json-schema",
            ),
        ]
        for harness, provider, stdout_obj, expected_cmd_token in cases:
            with self.subTest(harness=harness):
                captured: dict[str, Any] = {}

                def fake_run(cmd: list[str], **kwargs: Any) -> subprocess.CompletedProcess[str]:
                    captured["cmd"] = cmd
                    captured["env"] = kwargs.get("env")
                    return subprocess.CompletedProcess(
                        cmd, 0, stdout=json.dumps(stdout_obj), stderr=""
                    )

                with (
                    mock.patch.dict(
                        os.environ,
                        {"PAIR_ROLE": "writer", "ANTIGRAVITY_CONVERSATION_ID": "conv-1"},
                    ),
                    mock.patch.object(model_eval.subprocess, "run", side_effect=fake_run),
                ):
                    res = model_eval.evaluate(
                        {
                            "caller": "task.runner",
                            "scope": "subagent",
                            "harness": harness,
                            "provider": provider,
                            "capability": "execute",
                            "complexity": "low",
                            "risk": "low",
                            "mode": "enforce",
                        }
                    )
                self.assertIn(expected_cmd_token, captured["cmd"])
                if harness == "opencode":
                    self.assertIn("--archived", captured["cmd"])
                if harness == "antigravity":
                    self.assertNotIn("PAIR_ROLE", captured["env"])
                    self.assertNotIn("ANTIGRAVITY_CONVERSATION_ID", captured["env"])
                self.assertEqual(res["evaluator_status"], "ok")
                self.assertGreater(res["evaluator_tokens_in"], 0)
                self.assertGreater(res["evaluator_cost_usd"], 0)

    def test_cheap_model_failures_fall_back_to_rules(self) -> None:
        cases: list[tuple[str | int, str, str]] = [
            ("timeout", "", "timeout"),
            (1, "", "error"),
            (0, '{"response":"not-valid-schema"}', "invalid_json"),
        ]
        for exc_or_rc, stdout, expected_status in cases:
            with self.subTest(expected_status=expected_status):

                def fake_run(cmd: list[str], **kwargs: Any) -> subprocess.CompletedProcess[str]:
                    if exc_or_rc == "timeout":
                        raise subprocess.TimeoutExpired(cmd, 8.0)
                    return subprocess.CompletedProcess(
                        cmd, int(exc_or_rc), stdout=stdout, stderr="boom"
                    )

                with mock.patch.object(model_eval.subprocess, "run", side_effect=fake_run):
                    res = model_eval.evaluate(
                        {
                            "caller": "task.runner",
                            "scope": "subagent",
                            "harness": "antigravity",
                            "provider": "google",
                            "capability": "execute",
                            "complexity": "low",
                            "risk": "low",
                            "mode": "enforce",
                        }
                    )
                self.assertEqual(res["evaluator_status"], expected_status)
                self.assertEqual(res["effective"]["agy_model"], "flash_lite")

    def test_capability_routing_per_provider(self) -> None:
        cases = [
            ("claude-code", "anthropic", "execute", "low", "low", "claude-haiku-5-5", "low"),
            ("claude-code", "anthropic", "plan", "high", "medium", "claude-opus-5-6", "high"),
            ("claude-code", "anthropic", "critique", "high", "high", "claude-opus-5-6", "high"),
            ("opencode", "openai", "execute", "low", "low", "openai/gpt-6-luna", "low"),
            ("opencode", "openai", "plan", "high", "medium", "openai/gpt-6.3-astra", "high"),
            ("opencode", "openai", "critique", "high", "high", "openai/gpt-6.3-astra", "high"),
            (
                "opencode",
                "google-ai-plan",
                "execute",
                "low",
                "low",
                "google-ai-plan/gemini-3.5-flash-lite",
                "low",
            ),
            (
                "opencode",
                "google-ai-plan",
                "plan",
                "high",
                "medium",
                "google-ai-plan/gemini-4-carbon",
                "high",
            ),
            (
                "opencode",
                "google-ai-plan",
                "critique",
                "high",
                "high",
                "google-ai-plan/gemini-4-carbon",
                "high",
            ),
        ]
        for harness, provider, cap, comp, risk, want_model, want_effort in cases:
            with self.subTest(harness=harness, provider=provider, cap=cap):
                res = model_eval.evaluate(
                    {
                        "caller": "test",
                        "scope": "subagent",
                        "harness": harness,
                        "provider": provider,
                        "capability": cap,
                        "complexity": comp,
                        "risk": risk,
                        "mode": "enforce",
                        "engine": "rules",
                    }
                )
                self.assertEqual(res["effective"]["model"], want_model)
                self.assertEqual(res["effective"]["effort"], want_effort)

    def test_guardrails_reject_cross_provider_and_hold_pair_reviewer_floor(self) -> None:
        with self.assertRaises(model_eval.EvalError):
            model_eval.evaluate(
                {
                    "caller": "test",
                    "scope": "subagent",
                    "harness": "claude-code",
                    "provider": "openai",
                    "capability": "code",
                }
            )

        cross = model_eval.evaluate(
            {
                "caller": "code-review",
                "scope": "subagent",
                "harness": "opencode",
                "provider": "openai",
                "capability": "code",
                "mode": "enforce",
            },
            runner=make_runner("claude-opus-5-6", "high"),
        )
        self.assertTrue(cross["effective"]["model"].startswith("openai/"))
        self.assertIn("provider_lock", cross["guardrail_overrides"])
        self.assertEqual(cross["evaluator_status"], "guardrail_overridden")

        pair_rev = model_eval.evaluate(
            {
                "caller": "task.reviewer",
                "scope": "main",
                "harness": "claude-code",
                "provider": "anthropic",
                "capability": "critique",
                "complexity": "low",
                "risk": "low",
                "mode": "enforce",
                "quota": {"five_hour_left_pct": 5, "week_left_pct": 5, "stale": False},
            },
            runner=make_runner("claude-sonnet-5-6", "low"),
        )
        self.assertEqual(pair_rev["effective"]["model"], "claude-opus-5-6")
        self.assertEqual(pair_rev["effective"]["effort"], "high")
        self.assertIn("pair_floor", pair_rev["guardrail_overrides"])
        self.assertFalse(pair_rev["quota_adjusted"])

    def test_warm_cache_break_even_keeps_or_switches_worker(self) -> None:
        keep = model_eval.evaluate(
            {
                "caller": "autopilot.builder",
                "scope": "subagent",
                "harness": "claude-code",
                "provider": "anthropic",
                "capability": "execute",
                "complexity": "low",
                "risk": "low",
                "mode": "enforce",
                "engine": "rules",
                "worker": {
                    "id": "w-1",
                    "current_model": "claude-opus-5-6",
                    "warm": True,
                    "context_tokens": 120_000,
                    "expected_turns": 1,
                },
            }
        )
        self.assertEqual(keep["cache_action"], "keep-warm")
        self.assertEqual(keep["effective"]["model"], "claude-opus-5-6")
        self.assertIn("warm_cache", keep["guardrail_overrides"])

        switch = model_eval.evaluate(
            {
                "caller": "autopilot.builder",
                "scope": "subagent",
                "harness": "claude-code",
                "provider": "anthropic",
                "capability": "execute",
                "complexity": "low",
                "risk": "low",
                "mode": "enforce",
                "engine": "rules",
                "worker": {
                    "id": "w-2",
                    "current_model": "claude-opus-5-6",
                    "warm": True,
                    "context_tokens": 2_000,
                    "expected_turns": 8,
                },
            }
        )
        self.assertEqual(switch["cache_action"], "switch-cold")
        self.assertEqual(switch["effective"]["model"], "claude-haiku-5-5")

    def test_failure_escalation_and_cached_quota_softening(self) -> None:
        esc1 = model_eval.evaluate(
            {
                "caller": "autopilot.builder",
                "scope": "subagent",
                "harness": "claude-code",
                "provider": "anthropic",
                "capability": "code",
                "complexity": "low",
                "risk": "low",
                "failed_attempts": 1,
                "mode": "enforce",
                "engine": "rules",
            }
        )
        self.assertEqual(esc1["effective"]["model"], "claude-sonnet-5-6")
        self.assertEqual(esc1["effective"]["effort"], "medium")
        self.assertIn("failure_escalation", esc1["guardrail_overrides"])

        esc2 = model_eval.evaluate(
            {
                "caller": "autopilot.builder",
                "scope": "subagent",
                "harness": "claude-code",
                "provider": "anthropic",
                "capability": "code",
                "complexity": "low",
                "risk": "low",
                "failed_attempts": 2,
                "mode": "enforce",
                "engine": "rules",
            }
        )
        self.assertEqual(esc2["effective"]["model"], "claude-opus-5-6")

        cache_file = model_eval.quota_cache_path()
        cache_file.parent.mkdir(parents=True, exist_ok=True)
        cache_file.write_text(
            json.dumps(
                {
                    "fetched_at": 1000.0,
                    "providers": {"claude": {"five_hour_left_pct": 10.0, "week_left_pct": 60.0}},
                }
            ),
            encoding="utf-8",
        )

        softened = model_eval.evaluate(
            {
                "caller": "task.runner",
                "scope": "subagent",
                "harness": "claude-code",
                "provider": "anthropic",
                "capability": "summarize",
                "complexity": "medium",
                "risk": "low",
                "mode": "enforce",
                "engine": "rules",
            },
            now_ts=1100.0,
        )
        self.assertTrue(softened["quota_adjusted"])
        self.assertEqual(softened["effective"]["effort"], "low")

        stale = model_eval.evaluate(
            {
                "caller": "task.runner",
                "scope": "subagent",
                "harness": "claude-code",
                "provider": "anthropic",
                "capability": "summarize",
                "complexity": "medium",
                "risk": "low",
                "mode": "enforce",
                "engine": "rules",
            },
            now_ts=2000.0,
        )
        self.assertFalse(stale["quota_adjusted"])
        self.assertEqual(stale["effective"]["effort"], "medium")

        protected = model_eval.evaluate(
            {
                "caller": "code-review",
                "scope": "subagent",
                "harness": "claude-code",
                "provider": "anthropic",
                "capability": "critique",
                "complexity": "high",
                "risk": "high",
                "mode": "enforce",
                "engine": "rules",
            },
            now_ts=1100.0,
        )
        self.assertFalse(protected["quota_adjusted"])
        self.assertEqual(protected["effective"]["model"], "claude-opus-5-6")
        self.assertEqual(protected["effective"]["effort"], "high")

    def test_antigravity_subagent_aliases_vs_main_slugs(self) -> None:
        sub_exec = model_eval.evaluate(
            {
                "caller": "task.runner",
                "scope": "subagent",
                "harness": "antigravity",
                "provider": "google",
                "capability": "execute",
                "complexity": "low",
                "risk": "low",
                "mode": "enforce",
                "engine": "rules",
            }
        )
        self.assertEqual(sub_exec["effective"]["agy_model"], "flash_lite")

        sub_doc = model_eval.evaluate(
            {
                "caller": "code-review",
                "scope": "subagent",
                "harness": "antigravity",
                "provider": "google",
                "capability": "summarize",
                "complexity": "medium",
                "risk": "low",
                "mode": "enforce",
                "engine": "rules",
            }
        )
        self.assertEqual(sub_doc["effective"]["agy_model"], "flash")

        sub_crit = model_eval.evaluate(
            {
                "caller": "code-review",
                "scope": "subagent",
                "harness": "antigravity",
                "provider": "google",
                "capability": "critique",
                "complexity": "high",
                "risk": "high",
                "mode": "enforce",
                "engine": "rules",
            }
        )
        self.assertEqual(sub_crit["effective"]["agy_model"], "pro")

        main_plan = model_eval.evaluate(
            {
                "caller": "task.writer",
                "scope": "main",
                "harness": "antigravity",
                "provider": "google",
                "capability": "plan",
                "complexity": "high",
                "risk": "medium",
                "mode": "enforce",
                "engine": "rules",
            }
        )
        self.assertEqual(main_plan["effective"]["agy_model"], "gemini-4-carbon-high")

    def test_shadow_mode_keeps_baseline_and_logs_metadata_without_secrets(self) -> None:
        fake_sk = "sk-" + "1234567890" + "abcdefghijklmnop"
        fake_ghp = "ghp_" + "abcdefghijklmnopqrstuvwxyz123456"
        res = model_eval.evaluate(
            {
                "workspace_base": "/tmp/ws-alpha",
                "session_id": "sess-9",
                "run_id": "ACM-7",
                "caller": "code-review",
                "scope": "subagent",
                "harness": "claude-code",
                "provider": "anthropic",
                "capability": "critique",
                "complexity": "high",
                "risk": "high",
                "task_summary": f"inspect {fake_sk} secret leak",
                "baseline": {"model": "claude-opus-5-6", "effort": "medium"},
            },
            runner=make_runner(
                "claude-sonnet-5-6",
                "medium",
                reason=f"reviewed {fake_ghp} token path",
            ),
        )
        self.assertEqual(res["mode"], "shadow")
        self.assertEqual(res["selected"]["effort"], "high")
        self.assertEqual(res["effective"]["effort"], "medium")
        self.assertIn("critique_high_risk_floor", res["guardrail_overrides"])

        ledger = model_eval.ledger_path()
        self.assertTrue(ledger.is_file())
        self.assertEqual(os.stat(ledger).st_mode & 0o777, 0o600)
        raw = ledger.read_text(encoding="utf-8")
        self.assertNotIn(fake_sk, raw)
        self.assertNotIn(fake_ghp, raw)
        row = json.loads(raw.strip())
        self.assertEqual(row["workspace_base"], "/tmp/ws-alpha")
        self.assertEqual(row["session_id"], "sess-9")
        self.assertEqual(row["run_id"], "ACM-7")
        self.assertEqual(row["evaluator_model"], "claude-haiku-5-5")
        self.assertEqual(row["raw_pick"], "claude-sonnet-5-6#medium")
        self.assertEqual(row["selected"], "claude-opus-5-6#high")
        self.assertEqual(row["effective"], "claude-opus-5-6#medium")

    def test_provider_models_json_stays_in_sync_with_model_policy(self) -> None:
        self.assertEqual(model_policy_sync.main(["--check"]), 0)

    def test_refresh_quota_parses_status_window_lists_and_separates_buckets(self) -> None:
        status_payload = {
            "claude": {"windows": [{"window": "5h", "left": 62, "used": 38.0, "reset": 2000}, {"window": "week", "left": 48, "used": 52.0, "reset": 9000}]},
            "openai": {"windows": [{"window": "5h", "left": 85, "used": 15.0, "reset": 2000}, {"window": "week", "left": 71, "used": 29.0, "reset": 9000}]},
            "google": {
                "windows": [{"window": "5h", "left": 9, "used": 91.0, "reset": 2000}, {"window": "week", "left": 47, "used": 53.0, "reset": 9000}],
                "buckets": {
                    "gemini": [{"window": "5h", "left": 9, "used": 91.0, "reset": 2000}],
                    "3p": [{"window": "5h", "left": 0, "used": 100.0, "reset": 2000}, {"window": "week", "left": 5, "used": 95.0, "reset": 9000}],
                },
            },
        }
        fake_proc = subprocess.CompletedProcess(["status.py"], 0, stdout=json.dumps(status_payload), stderr="")
        with mock.patch.object(model_eval.subprocess, "run", return_value=fake_proc):
            snap = model_eval.refresh_quota(now_ts=1000.0)
        provs = snap["providers"]
        self.assertEqual(provs["claude-code/anthropic"]["five_hour_left_pct"], 62.0)
        self.assertEqual(provs["claude-code/anthropic"]["week_left_pct"], 48.0)
        self.assertEqual(provs["opencode/openai"]["five_hour_left_pct"], 85.0)
        self.assertEqual(provs["antigravity/google"]["five_hour_left_pct"], 9.0)
        self.assertEqual(provs["antigravity/3p"]["five_hour_left_pct"], 0.0)
        self.assertTrue(provs["opencode/google-ai-plan"]["stale"])
        self.assertEqual(provs["opencode/google-ai-plan"]["source"], "screen-only")

        pol = model_eval.load_json(model_eval.POLICY_FILE, "policy")
        oc_q = model_eval.read_cached_quota(pol, "opencode", "google-ai-plan", None, now_ts=1050.0)
        self.assertTrue(oc_q["stale"])
        self.assertIsNone(model_eval.min_quota_left(oc_q))

        model_eval.mark_quota_exhausted("opencode/google-ai-plan", reset_at=5000.0, now_ts=1060.0)
        exh_q = model_eval.read_cached_quota(pol, "opencode", "google-ai-plan", None, now_ts=1070.0)
        self.assertFalse(exh_q["stale"])
        self.assertEqual(model_eval.min_quota_left(exh_q), 0.0)

    def test_cross_harness_auto_evaluates_all_harnesses_and_scores_quota_cost_spread(self) -> None:
        res = model_eval.evaluate(
            {
                "caller": "autopilot.run",
                "scope": "phase",
                "harness": "auto",
                "provider": "auto",
                "task_domain": "ui",
                "phase": "implementing",
                "capability": "code",
                "complexity": "medium",
                "risk": "medium",
                "mode": "enforce",
                "quotas": {
                    "claude-code/anthropic": {"five_hour_left_pct": 80.0, "week_left_pct": 80.0, "stale": False},
                    "opencode/openai": {"five_hour_left_pct": 85.0, "week_left_pct": 75.0, "stale": False},
                    "opencode/google-ai-plan": {"five_hour_left_pct": 0.0, "week_left_pct": 0.0, "stale": False},
                    "antigravity/google": {"five_hour_left_pct": 9.0, "week_left_pct": 40.0, "stale": False},
                },
            },
            now_ts=1000.0,
        )
        self.assertIn(res["selected_harness"], ("claude-code", "opencode", "antigravity"))
        self.assertNotEqual(res["selected_harness"], "antigravity")
        self.assertEqual(len(res["candidate_scores"]), 4)
        by_lane = {c["lane"]: c for c in res["candidate_scores"]}
        self.assertFalse(by_lane["opencode/google-ai-plan"]["eligible"])
        self.assertEqual(by_lane["opencode/google-ai-plan"]["ineligible_reason"], "hard_quota_floor")
        self.assertTrue(by_lane["antigravity/google"]["eligible"])
        self.assertLess(by_lane["antigravity/google"]["total_score"], by_lane["opencode/openai"]["total_score"])

        stats_file = model_eval.harness_stats_path()
        stats_file.parent.mkdir(parents=True, exist_ok=True)
        stats_file.write_text(
            json.dumps(
                {
                    "domain_lanes": {
                        "ui": {
                            "opencode/openai": {"token_multiplier": 2.5, "reliability": 1.0, "samples": 8},
                            "claude-code/anthropic": {"token_multiplier": 1.0, "reliability": 1.0, "samples": 8},
                        }
                    }
                }
            ),
            encoding="utf-8",
        )
        penalized = model_eval.evaluate(
            {
                "caller": "autopilot.run",
                "scope": "phase",
                "harness": "auto",
                "provider": "auto",
                "task_domain": "ui",
                "capability": "code",
                "complexity": "medium",
                "risk": "medium",
                "mode": "enforce",
                "available_harnesses": ["claude-code", "opencode"],
                "quotas": {
                    "claude-code/anthropic": {"five_hour_left_pct": 70.0, "week_left_pct": 70.0, "stale": False},
                    "opencode/openai": {"five_hour_left_pct": 70.0, "week_left_pct": 70.0, "stale": False},
                    "opencode/google-ai-plan": {"five_hour_left_pct": 0.0, "week_left_pct": 0.0, "stale": False},
                },
            },
            now_ts=1010.0,
        )
        p_by_lane = {c["lane"]: c for c in penalized["candidate_scores"]}
        self.assertEqual(p_by_lane["opencode/openai"]["token_mult"], 2.5)
        self.assertGreater(p_by_lane["opencode/openai"]["est_task_usd"], p_by_lane["claude-code/anthropic"]["est_task_usd"])

        all_low = model_eval.evaluate(
            {
                "caller": "autopilot.run",
                "scope": "phase",
                "harness": "auto",
                "provider": "auto",
                "capability": "code",
                "complexity": "medium",
                "risk": "medium",
                "mode": "enforce",
                "available_harnesses": ["claude-code", "antigravity"],
                "quotas": {
                    "claude-code/anthropic": {"five_hour_left_pct": 4.0, "week_left_pct": 4.0, "stale": False},
                    "antigravity/google": {"five_hour_left_pct": 8.0, "week_left_pct": 8.0, "stale": False},
                },
            },
            now_ts=1020.0,
        )
        self.assertEqual(all_low["selected_harness"], "antigravity")
        self.assertIn("low_quota_fallback", all_low["guardrail_overrides"])

    def test_cross_harness_domain_bonus_google_tiebreaker_and_lineage_lock(self) -> None:
        pol = model_eval.load_json(model_eval.POLICY_FILE, "policy")
        pol["domains"]["ui"]["model_bonus"] = {"claude-opus-5-6": 45}
        res_bonus = model_eval.evaluate(
            {
                "caller": "autopilot.run",
                "scope": "phase",
                "harness": "auto",
                "provider": "auto",
                "task_domain": "ui",
                "capability": "code",
                "complexity": "medium",
                "risk": "medium",
                "mode": "enforce",
                "available_harnesses": ["claude-code", "opencode"],
                "quotas": {
                    "claude-code/anthropic": {"five_hour_left_pct": 80.0, "week_left_pct": 80.0, "stale": False},
                    "opencode/openai": {"five_hour_left_pct": 80.0, "week_left_pct": 80.0, "stale": False},
                    "opencode/google-ai-plan": {"five_hour_left_pct": 0.0, "week_left_pct": 0.0, "stale": False},
                },
            },
            policy=pol,
            now_ts=1000.0,
        )
        self.assertEqual(res_bonus["selected_harness"], "claude-code")

        tie = model_eval.evaluate(
            {
                "caller": "autopilot.run",
                "scope": "phase",
                "harness": "auto",
                "provider": "google",
                "task_domain": "logic",
                "capability": "code",
                "complexity": "medium",
                "risk": "medium",
                "mode": "enforce",
                "available_harnesses": ["opencode", "antigravity"],
                "quotas": {
                    "antigravity/google": {"five_hour_left_pct": 55.0, "week_left_pct": 55.0, "stale": False},
                    "opencode/google-ai-plan": {"five_hour_left_pct": None, "week_left_pct": None, "stale": True},
                },
            },
            now_ts=1010.0,
        )
        self.assertEqual(tie["selected_harness"], "antigravity")

        locked = model_eval.evaluate(
            {
                "caller": "autopilot.run",
                "scope": "phase",
                "harness": "auto",
                "provider": "auto",
                "capability": "code",
                "complexity": "medium",
                "risk": "medium",
                "mode": "enforce",
                "current_run": {
                    "harness": "antigravity",
                    "provider": "google",
                    "context_tokens": 50_000,
                    "lineage_locked": True,
                },
                "quotas": {
                    "claude-code/anthropic": {"five_hour_left_pct": 95.0, "week_left_pct": 95.0, "stale": False},
                    "antigravity/google": {"five_hour_left_pct": 5.0, "week_left_pct": 5.0, "stale": False},
                },
            },
            now_ts=1020.0,
        )
        self.assertEqual(locked["effective_harness"], "antigravity")
        self.assertFalse(locked["switch_recommended"])
        self.assertIn("lineage_locked", locked["guardrail_overrides"])

    def test_ledger_records_eval_outcome_and_switch_with_secret_redaction(self) -> None:
        fake_sk = "sk-" + "1234567890" + "abcdefghijklmnop"
        res = model_eval.evaluate(
            {
                "workspace_base": "/tmp/ws-eval",
                "run_id": "ACM-42",
                "caller": "autopilot.run",
                "scope": "phase",
                "harness": "auto",
                "provider": "auto",
                "task_domain": "ui",
                "phase": "implementing",
                "capability": "code",
                "complexity": "medium",
                "risk": "medium",
                "mode": "shadow",
                "baseline": {"harness": "antigravity", "provider": "google"},
            },
            now_ts=2000.0,
        )
        did = res["decision_id"]
        model_eval.record_switch(
            {
                "decision_id": did,
                "workspace_base": "/tmp/ws-eval",
                "run_id": "ACM-42",
                "from_harness": "antigravity",
                "to_harness": "opencode",
                "from_provider": "google",
                "to_provider": "openai",
                "phase": "implementing",
                "trigger": "quota",
                "reason": f"quota low {fake_sk}",
                "ok": True,
            },
            now_ts=2010.0,
        )
        model_eval.record_outcome(
            {
                "decision_id": did,
                "workspace_base": "/tmp/ws-eval",
                "run_id": "ACM-42",
                "harness": "opencode",
                "provider": "openai",
                "model": "openai/gpt-6.2-sol",
                "task_domain": "ui",
                "phase": "implementing",
                "tokens_in": 180_000,
                "tokens_out": 9_500,
                "cache_read": 140_000,
                "cost_usd": 0.94,
                "duration_s": 1320,
                "retries": 0,
                "review_rejected": False,
                "succeeded": True,
            },
            now_ts=2020.0,
        )
        raw = model_eval.ledger_path().read_text(encoding="utf-8")
        self.assertNotIn(fake_sk, raw)
        rows = model_eval.load_ledger()
        self.assertEqual([r["event_type"] for r in rows], ["eval", "switch", "outcome"])
        self.assertEqual(rows[0]["decision_id"], did)
        self.assertEqual(rows[1]["decision_id"], did)
        self.assertEqual(rows[2]["decision_id"], did)


if __name__ == "__main__":
    unittest.main()
