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
            ("claude-code", "anthropic", "plan", "high", "medium", "claude-opus-5-5", "high"),
            ("claude-code", "anthropic", "critique", "high", "high", "claude-opus-5-5", "high"),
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
            runner=make_runner("claude-opus-5-5", "high"),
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
            runner=make_runner("claude-sonnet-5-5", "low"),
        )
        self.assertEqual(pair_rev["effective"]["model"], "claude-opus-5-5")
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
                    "current_model": "claude-opus-5-5",
                    "warm": True,
                    "context_tokens": 120_000,
                    "expected_turns": 1,
                },
            }
        )
        self.assertEqual(keep["cache_action"], "keep-warm")
        self.assertEqual(keep["effective"]["model"], "claude-opus-5-5")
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
                    "current_model": "claude-opus-5-5",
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
        self.assertEqual(esc1["effective"]["model"], "claude-sonnet-5-5")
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
        self.assertEqual(esc2["effective"]["model"], "claude-opus-5-5")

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
        self.assertEqual(protected["effective"]["model"], "claude-opus-5-5")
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
                "baseline": {"model": "claude-opus-5-5", "effort": "medium"},
            },
            runner=make_runner(
                "claude-sonnet-5-5",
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
        self.assertEqual(row["raw_pick"], "claude-sonnet-5-5#medium")
        self.assertEqual(row["selected"], "claude-opus-5-5#high")
        self.assertEqual(row["effective"], "claude-opus-5-5#medium")

    def test_provider_models_json_stays_in_sync_with_model_policy(self) -> None:
        self.assertEqual(model_policy_sync.main(["--check"]), 0)


if __name__ == "__main__":
    unittest.main()
