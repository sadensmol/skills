#!/usr/bin/env python3
"""Tests for model-eval-scores.py. Run: python3 -I skills/retro/scripts/model-eval-scores.test.py"""

from __future__ import annotations

import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
SCRIPT = HERE / "model-eval-scores.py"


def row(
    *,
    ts: str,
    workspace_base: str,
    harness: str,
    evaluator_model: str,
    status: str = "ok",
    latency_ms: int = 1200,
    eval_usd: float = 0.001,
    est_delta_usd: float = -0.15,
    overrides: list[str] | None = None,
    session_id: str = "s1",
    run_id: str = "R-1",
    failed_attempts: int = 0,
) -> dict[str, object]:
    return {
        "ts": ts,
        "workspace_base": workspace_base,
        "session_id": session_id,
        "run_id": run_id,
        "harness": harness,
        "evaluator_model": evaluator_model,
        "evaluator_status": status,
        "evaluator_latency_ms": latency_ms,
        "evaluator_cost_usd": eval_usd,
        "est_delta_usd": est_delta_usd,
        "guardrail_overrides": overrides or [],
        "failed_attempts": failed_attempts,
    }


class ModelEvalScoresTest(unittest.TestCase):
    def test_workspace_and_window_filtering_and_flags(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            ws_a = root / "ws-a"
            ws_b = root / "ws-b"
            ws_a.mkdir()
            ws_b.mkdir()
            ledger = root / "decisions.jsonl"
            remote_ledger = root / "remote.jsonl"
            outcomes = root / "outcomes.json"

            local_rows = [
                # Outside window (previous week): excluded.
                row(
                    ts="2026-12-19T10:00:00Z",
                    workspace_base=str(ws_a),
                    harness="claude-code",
                    evaluator_model="claude-haiku-5-5",
                    est_delta_usd=-9.0,
                ),
                # Other workspace: excluded.
                row(
                    ts="2026-12-23T10:00:00Z",
                    workspace_base=str(ws_b),
                    harness="claude-code",
                    evaluator_model="claude-haiku-5-5",
                    est_delta_usd=-9.0,
                ),
                # Healthy claude-code group in ws-a.
                row(
                    ts="2026-12-23T10:00:00Z",
                    workspace_base=str(ws_a),
                    harness="claude-code",
                    evaluator_model="claude-haiku-5-5",
                    latency_ms=1100,
                    eval_usd=0.001,
                    est_delta_usd=-0.20,
                    session_id="s-ok",
                    run_id="A-1",
                ),
                # OpenCode group with fallback, override, slow latency, net-negative, cheap-retry.
                row(
                    ts="2026-12-24T10:00:00Z",
                    workspace_base=str(ws_a / "repo"),
                    harness="opencode",
                    evaluator_model="openai/gpt-6-luna",
                    status="guardrail_overridden",
                    overrides=["pair_floor"],
                    latency_ms=4500,
                    eval_usd=0.05,
                    est_delta_usd=-0.02,
                    session_id="s-bad",
                    run_id="A-2",
                ),
                row(
                    ts="2026-12-24T10:05:00Z",
                    workspace_base=str(ws_a / "repo"),
                    harness="opencode",
                    evaluator_model="openai/gpt-6-luna",
                    status="timeout",
                    latency_ms=8000,
                    eval_usd=0.0,
                    est_delta_usd=0.0,
                    session_id="s-bad",
                    run_id="A-2",
                    failed_attempts=1,
                ),
            ]
            remote_rows = [
                row(
                    ts="2026-12-25T12:00:00Z",
                    workspace_base="/srv/box/workspaces/ws-a/run-1",
                    harness="antigravity",
                    evaluator_model="gemini-4-hydrogen-low",
                    latency_ms=1300,
                    eval_usd=0.002,
                    est_delta_usd=-0.30,
                    session_id="s-rem",
                    run_id="A-3",
                )
            ]
            ledger.write_text("\n".join(json.dumps(r) for r in local_rows) + "\n", encoding="utf-8")
            remote_ledger.write_text(
                "\n".join(json.dumps(r) for r in remote_rows) + "\n", encoding="utf-8"
            )
            outcomes.write_text(json.dumps({"A-2": {"retries": 0, "rejections": 1}}), encoding="utf-8")

            proc = subprocess.run(
                [
                    sys.executable,
                    "-I",
                    str(SCRIPT),
                    "--base",
                    str(ws_a),
                    "--since",
                    "2026-12-21T00:00:00Z",
                    "--ledger",
                    str(ledger),
                    "--remote-ledger",
                    str(remote_ledger),
                    "--outcomes",
                    str(outcomes),
                    "--json",
                ],
                capture_output=True,
                text=True,
                check=True,
            )
            data = json.loads(proc.stdout)
            self.assertEqual(data["total_calls"], 4)
            by_harness = {g["harness"]: g for g in data["groups"]}
            self.assertEqual(set(by_harness.keys()), {"claude-code", "opencode", "antigravity"})

            self.assertEqual(by_harness["claude-code"]["verdict"], "healthy")
            self.assertAlmostEqual(by_harness["claude-code"]["net_usd"], -0.199, places=4)

            self.assertEqual(by_harness["antigravity"]["verdict"], "healthy")
            self.assertEqual(by_harness["antigravity"]["calls"], 1)

            oc = by_harness["opencode"]
            for expected_flag in (
                "net-negative",
                "high-fallback",
                "high-override",
                "slow-evaluator",
                "cheap-retry",
            ):
                self.assertIn(expected_flag, oc["flags"])
            self.assertEqual(oc["cheap_retries"], 1)
            self.assertEqual(oc["rejections"], 1)

    def test_domain_effectiveness_switches_and_stats_proposal(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            ws = root / "ws-x"
            ws.mkdir()
            ledger = root / "decisions.jsonl"
            proposal = root / "proposed-stats.json"
            records = [
                {
                    "event_type": "eval",
                    "decision_id": "ev-1",
                    "ts": "2026-12-23T10:00:00Z",
                    "workspace_base": str(ws),
                    "run_id": "R-1",
                    "task_domain": "ui",
                    "phase": "implementing",
                    "harness": "opencode",
                    "provider": "openai",
                    "evaluator_model": "cross-harness-rules",
                    "evaluator_status": "ok",
                    "quota_snapshot": {"opencode/openai": 71.0, "antigravity/google": 9.0},
                },
                {
                    "event_type": "outcome",
                    "decision_id": "ev-1",
                    "ts": "2026-12-23T10:20:00Z",
                    "workspace_base": str(ws),
                    "run_id": "R-1",
                    "task_domain": "ui",
                    "phase": "implementing",
                    "harness": "opencode",
                    "provider": "openai",
                    "model": "openai/gpt-6.1-sol",
                    "tokens_in": 180_000,
                    "tokens_out": 10_000,
                    "cost_usd": 0.90,
                    "retries": 0,
                    "review_rejected": False,
                    "succeeded": True,
                },
                {
                    "event_type": "eval",
                    "decision_id": "ev-2",
                    "ts": "2026-12-24T10:00:00Z",
                    "workspace_base": str(ws),
                    "run_id": "R-2",
                    "task_domain": "ui",
                    "phase": "implementing",
                    "harness": "antigravity",
                    "provider": "google",
                    "evaluator_model": "cross-harness-rules",
                    "evaluator_status": "ok",
                    "quota_snapshot": {"opencode/openai": 70.0, "antigravity/google": 8.0},
                },
                {
                    "event_type": "outcome",
                    "decision_id": "ev-2",
                    "ts": "2026-12-24T10:30:00Z",
                    "workspace_base": str(ws),
                    "run_id": "R-2",
                    "task_domain": "ui",
                    "phase": "implementing",
                    "harness": "antigravity",
                    "provider": "google",
                    "model": "gemini-4-neon-high",
                    "tokens_in": 540_000,
                    "tokens_out": 30_000,
                    "cost_usd": 3.00,
                    "retries": 2,
                    "review_rejected": True,
                    "succeeded": False,
                },
                {
                    "event_type": "switch",
                    "decision_id": "ev-2",
                    "ts": "2026-12-24T10:35:00Z",
                    "workspace_base": str(ws),
                    "run_id": "R-2",
                    "from_harness": "antigravity",
                    "to_harness": "opencode",
                    "phase": "implementing",
                    "trigger": "quota",
                    "reason": "low quota",
                    "ok": True,
                },
            ]
            ledger.write_text("\n".join(json.dumps(r) for r in records) + "\n", encoding="utf-8")
            proc = subprocess.run(
                [
                    sys.executable,
                    "-I",
                    str(SCRIPT),
                    "--base",
                    str(ws),
                    "--since",
                    "2026-12-21T00:00:00Z",
                    "--ledger",
                    str(ledger),
                    "--skip-remote",
                    "--write-stats-proposal",
                    str(proposal),
                    "--json",
                ],
                capture_output=True,
                text=True,
                check=True,
            )
            data = json.loads(proc.stdout)
            by_h = {d["harness"]: d for d in data["domain_effectiveness"]}
            self.assertEqual(by_h["opencode"]["verdict"], "healthy")
            self.assertIn("token-bloat", by_h["antigravity"]["flags"])
            self.assertIn("cost-outlier", by_h["antigravity"]["flags"])
            self.assertIn("high-retry", by_h["antigravity"]["flags"])
            self.assertIn("low-quota-pick", by_h["antigravity"]["flags"])
            self.assertEqual(data["switches"], [{"trigger": "quota", "switches": 1, "succeeded": 1, "failed": 0}])
            prop_data = json.loads(proposal.read_text(encoding="utf-8"))
            self.assertIn("ui", prop_data["domain_lanes"])
            self.assertIn("antigravity/google", prop_data["lanes"])


if __name__ == "__main__":
    unittest.main()
