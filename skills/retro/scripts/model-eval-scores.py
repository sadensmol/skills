#!/usr/bin/env python3
"""Score the task model evaluator over a workspace and calendar-week retro window.

    python3 -I model-eval-scores.py --base <workspace base dir> --since <ISO time>
                                    [--until <ISO time>] [--ledger <file>]
                                    [--remote-ledger <file>] [--outcomes <file>]
                                    [--skip-remote] [--json]
"""

from __future__ import annotations

import argparse
import json
import os
import re
import statistics
import subprocess
import sys
from pathlib import Path
from typing import Any

REMOTE_YAML = Path(".workspace") / "autopilot" / "remote.yaml"
FALLBACK_STATUSES = {"timeout", "error", "invalid_json", "rules_fallback"}
HIGH_FALLBACK_PCT = 10.0
HIGH_OVERRIDE_PCT = 25.0
SLOW_P95_MS = 4000
BLOAT_MULTIPLIER = 1.5
LOW_QUOTA_PCT = 10.0
HARNESS_ALIASES = {"claude": "claude-code", "claude-code": "claude-code", "opencode": "opencode", "antigravity": "antigravity", "agy": "antigravity"}


def lane_of(harness: str, provider: str) -> str:
    h = HARNESS_ALIASES.get(harness.strip().lower(), harness.strip().lower() or "unknown")
    p = provider.strip().lower()
    if h == "antigravity" and p in ("", "google", "google-ai-plan"):
        return "antigravity/google"
    if h == "claude-code" and p in ("", "anthropic"):
        return "claude-code/anthropic"
    if h == "opencode" and p == "google":
        return "opencode/google-ai-plan"
    return f"{h}/{p or 'unknown'}"


def default_ledger() -> Path:
    base = os.environ.get("XDG_STATE_HOME")
    root = Path(base) if base else Path.home() / ".local" / "state"
    return root / "model-eval" / "decisions.jsonl"


def parse_jsonl(text: str) -> list[dict[str, Any]]:
    rows: list[dict[str, Any]] = []
    for line in text.splitlines():
        line = line.strip()
        if not line:
            continue
        try:
            obj = json.loads(line)
        except ValueError:
            continue
        if isinstance(obj, dict):
            rows.append(obj)
    return rows


def remote_ssh_target(base: Path) -> str | None:
    cfg = base / REMOTE_YAML
    if not cfg.is_file():
        return None
    text = cfg.read_text(encoding="utf-8")
    host = re.search(r"^\s*host\s*:\s*['\"]?([^\s'\"#]+)", text, re.MULTILINE)
    user = re.search(r"^\s*user\s*:\s*['\"]?([^\s'\"#]+)", text, re.MULTILINE)
    if not host:
        return None
    return f"{user.group(1)}@{host.group(1)}" if user else host.group(1)


def fetch_remote_jsonl(target: str) -> tuple[list[dict[str, Any]], str | None]:
    remote_cmd = (
        'f="${XDG_STATE_HOME:-$HOME/.local/state}/model-eval/decisions.jsonl"; '
        '[ -f "$f" ] && cat "$f" || true'
    )
    try:
        proc = subprocess.run(
            ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", target, remote_cmd],
            capture_output=True,
            text=True,
            timeout=15,
            stdin=subprocess.DEVNULL,
            check=False,
        )
    except (OSError, subprocess.TimeoutExpired) as exc:
        return [], str(exc)
    if proc.returncode != 0:
        return [], (proc.stderr.strip() or f"ssh exited {proc.returncode}")
    return parse_jsonl(proc.stdout), None


def in_workspace(row_base: str, bases: tuple[str, ...], base_name: str) -> bool:
    if not row_base:
        return False
    norm = row_base.rstrip("/")
    for b in bases:
        if norm == b or norm.startswith(b + "/"):
            return True
    # Remote box paths live under $HOME/workspaces/<workspace_name>/...
    return f"/workspaces/{base_name}" in norm and (
        norm.endswith(f"/workspaces/{base_name}")
        or f"/workspaces/{base_name}/" in norm
    )


def filter_rows(
    rows: list[dict[str, Any]],
    *,
    base: Path,
    since: str,
    until: str | None = None,
) -> list[dict[str, Any]]:
    raw_base = str(base).rstrip("/")
    base_real = str(base.resolve()).rstrip("/")
    bases = (raw_base, base_real) if raw_base != base_real else (base_real,)
    base_name = base.resolve().name
    out: list[dict[str, Any]] = []
    for row in rows:
        ts = str(row.get("ts") or "")
        if not ts or ts < since:
            continue
        if until and ts > until:
            continue
        if not in_workspace(str(row.get("workspace_base") or ""), bases, base_name):
            continue
        out.append(row)
    return out


def score_rows(
    rows: list[dict[str, Any]],
    outcomes: dict[str, dict[str, Any]] | None = None,
) -> dict[str, Any]:
    outcomes_map = outcomes or {}
    eval_rows = [r for r in rows if str(r.get("event_type") or "eval") == "eval"]
    outcome_rows = [r for r in rows if str(r.get("event_type") or "") == "outcome"]
    switch_rows = [r for r in rows if str(r.get("event_type") or "") == "switch"]

    # Identify sessions/runs that had a downgraded pick and then experienced a retry/failure.
    downgraded_keys: set[str] = set()
    retried_after_downgrade: set[str] = set()
    for row in sorted(eval_rows, key=lambda r: str(r.get("ts") or "")):
        primary = str(row.get("run_id") or row.get("session_id") or "")
        if not primary:
            continue
        if int(row.get("failed_attempts") or 0) >= 1 and primary in downgraded_keys:
            retried_after_downgrade.add(primary)
        if float(row.get("est_delta_usd") or 0.0) < 0:
            downgraded_keys.add(primary)

    grouped: dict[tuple[str, str], list[dict[str, Any]]] = {}
    eval_by_id: dict[str, dict[str, Any]] = {}
    eval_by_run_phase: dict[tuple[str, str], dict[str, Any]] = {}
    for row in eval_rows:
        key = (str(row.get("harness") or "unknown"), str(row.get("evaluator_model") or "unknown"))
        grouped.setdefault(key, []).append(row)
        did = str(row.get("decision_id") or "")
        if did:
            eval_by_id[did] = row
        rid = str(row.get("run_id") or "")
        ph = str(row.get("phase") or "")
        if rid:
            eval_by_run_phase[(rid, ph)] = row

    groups: list[dict[str, Any]] = []
    for (harness, eval_model), items in sorted(grouped.items()):
        calls = len(items)
        fallbacks = sum(1 for r in items if str(r.get("evaluator_status") or "") in FALLBACK_STATUSES)
        overrides = sum(1 for r in items if bool(r.get("guardrail_overrides")))
        latencies = sorted(int(r.get("evaluator_latency_ms") or 0) for r in items)
        p50_ms = int(statistics.median(latencies)) if latencies else 0
        p95_idx = min(len(latencies) - 1, max(0, int((len(latencies) - 1) * 0.95))) if latencies else 0
        p95_ms = latencies[p95_idx] if latencies else 0
        eval_usd = round(sum(float(r.get("evaluator_cost_usd") or 0.0) for r in items), 4)
        est_delta_usd = round(sum(float(r.get("est_delta_usd") or 0.0) for r in items), 4)
        net_usd = round(est_delta_usd + eval_usd, 4)

        seen_keys: set[str] = set()
        cheap_retries = 0
        rejections = 0
        for r in items:
            if float(r.get("est_delta_usd") or 0.0) >= 0:
                continue
            primary = str(r.get("run_id") or r.get("session_id") or "")
            if not primary or primary in seen_keys:
                continue
            seen_keys.add(primary)
            if primary in retried_after_downgrade:
                cheap_retries += 1
            out = outcomes_map.get(primary) or outcomes_map.get(str(r.get("session_id") or ""))
            if isinstance(out, dict):
                cheap_retries += int(out.get("retries") or 0)
                rejections += int(out.get("rejections") or 0)

        fallback_pct = round(100.0 * fallbacks / calls, 1) if calls else 0.0
        override_pct = round(100.0 * overrides / calls, 1) if calls else 0.0
        flags: list[str] = []
        if calls > 0 and net_usd >= 0:
            flags.append("net-negative")
        if fallback_pct > HIGH_FALLBACK_PCT:
            flags.append("high-fallback")
        if override_pct > HIGH_OVERRIDE_PCT:
            flags.append("high-override")
        if p95_ms > SLOW_P95_MS:
            flags.append("slow-evaluator")
        if cheap_retries > 0 or rejections > 0:
            flags.append("cheap-retry")

        groups.append(
            {
                "harness": harness,
                "evaluator_model": eval_model,
                "calls": calls,
                "fallbacks": fallbacks,
                "fallback_pct": fallback_pct,
                "overrides": overrides,
                "override_pct": override_pct,
                "p50_ms": p50_ms,
                "p95_ms": p95_ms,
                "evaluator_usd": eval_usd,
                "est_delta_usd": est_delta_usd,
                "net_usd": net_usd,
                "cheap_retries": cheap_retries,
                "rejections": rejections,
                "flags": flags,
                "verdict": "healthy" if not flags else ", ".join(flags),
            }
        )

    domain_tokens: dict[str, list[int]] = {}
    domain_costs: dict[str, list[float]] = {}
    dom_buckets: dict[tuple[str, str, str, str], list[tuple[dict[str, Any], dict[str, Any] | None]]] = {}
    for out_row in outcome_rows:
        did = str(out_row.get("decision_id") or "")
        matched_eval = eval_by_id.get(did) if did else None
        if matched_eval is None:
            matched_eval = eval_by_run_phase.get((str(out_row.get("run_id") or ""), str(out_row.get("phase") or "")))
        dom = str(out_row.get("task_domain") or (matched_eval.get("task_domain") if matched_eval else "") or "general")
        h = HARNESS_ALIASES.get(str(out_row.get("harness") or "").lower(), str(out_row.get("harness") or "unknown"))
        p = str(out_row.get("provider") or "")
        m = str(out_row.get("model") or "unknown")
        tok = max(0, int(out_row.get("tokens_in") or 0) + int(out_row.get("tokens_out") or 0))
        usd = float(out_row.get("cost_usd") or 0.0)
        domain_tokens.setdefault(dom, []).append(tok)
        domain_costs.setdefault(dom, []).append(usd)
        dom_buckets.setdefault((dom, h, p, m), []).append((out_row, matched_eval))

    domain_med_tokens = {d: statistics.median(vals) for d, vals in domain_tokens.items() if vals}
    domain_med_usd = {d: statistics.median(vals) for d, vals in domain_costs.items() if vals}

    domain_effectiveness: list[dict[str, Any]] = []
    for (dom, h, p, m), pairs in sorted(dom_buckets.items()):
        missions = len(pairs)
        succeeded = sum(1 for o, _ in pairs if bool(o.get("succeeded", True)))
        success_pct = round(100.0 * succeeded / missions, 1) if missions else 0.0
        toks = [max(0, int(o.get("tokens_in") or 0) + int(o.get("tokens_out") or 0)) for o, _ in pairs]
        usds = [float(o.get("cost_usd") or 0.0) for o, _ in pairs]
        med_tok = int(statistics.median(toks)) if toks else 0
        med_usd = round(float(statistics.median(usds)), 4) if usds else 0.0
        base_tok = domain_med_tokens.get(dom) or 0
        token_mult = round(med_tok / base_tok, 2) if base_tok > 0 else 1.0
        base_usd = domain_med_usd.get(dom) or 0.0
        retries = sum(int(o.get("retries") or 0) for o, _ in pairs)
        rejects = sum(1 for o, _ in pairs if bool(o.get("review_rejected", False)))
        lkey = lane_of(h, p)
        low_quota_picks = 0
        for _, ev in pairs:
            if not isinstance(ev, dict):
                continue
            qsnap = ev.get("quota_snapshot")
            if isinstance(qsnap, dict):
                val = qsnap.get(lkey)
                if isinstance(val, int | float) and float(val) < LOW_QUOTA_PCT:
                    low_quota_picks += 1
        dflags: list[str] = []
        if token_mult >= BLOAT_MULTIPLIER:
            dflags.append("token-bloat")
        if base_usd > 0 and med_usd >= BLOAT_MULTIPLIER * base_usd:
            dflags.append("cost-outlier")
        if retries > 0 or rejects > 0 or success_pct < 80.0:
            if (retries + rejects) >= max(2, missions // 2) or success_pct < 80.0:
                dflags.append("high-retry")
        if low_quota_picks > 0:
            dflags.append("low-quota-pick")
        domain_effectiveness.append(
            {
                "task_domain": dom,
                "harness": h,
                "provider": p,
                "lane": lkey,
                "model": m,
                "missions": missions,
                "success_pct": success_pct,
                "median_tokens": med_tok,
                "token_multiplier": token_mult,
                "median_usd": med_usd,
                "retries": retries,
                "rejections": rejects,
                "low_quota_picks": low_quota_picks,
                "flags": dflags,
                "verdict": "healthy" if not dflags else ", ".join(dflags),
            }
        )

    sw_grouped: dict[str, list[dict[str, Any]]] = {}
    for sw in switch_rows:
        trig = str(sw.get("trigger") or "manual")
        sw_grouped.setdefault(trig, []).append(sw)
    switches: list[dict[str, Any]] = []
    for trig, items in sorted(sw_grouped.items()):
        ok_n = sum(1 for item in items if bool(item.get("ok", True)))
        switches.append(
            {
                "trigger": trig,
                "switches": len(items),
                "succeeded": ok_n,
                "failed": len(items) - ok_n,
            }
        )

    return {
        "total_calls": len(eval_rows),
        "groups": groups,
        "domain_effectiveness": domain_effectiveness,
        "switches": switches,
    }


def build_stats_proposal(report: dict[str, Any]) -> dict[str, Any]:
    by_lane: dict[str, list[dict[str, Any]]] = {}
    domain_lanes: dict[str, dict[str, dict[str, Any]]] = {}
    for row in report.get("domain_effectiveness") or []:
        lane = str(row["lane"])
        dom = str(row["task_domain"])
        entry = {
            "token_multiplier": row["token_multiplier"],
            "reliability": round(float(row["success_pct"]) / 100.0, 3),
            "samples": int(row["missions"]),
            "median_usd": row["median_usd"],
        }
        domain_lanes.setdefault(dom, {})[lane] = entry
        by_lane.setdefault(lane, []).append(row)
    lanes: dict[str, dict[str, Any]] = {}
    for lane, items in sorted(by_lane.items()):
        total_m = sum(int(i["missions"]) for i in items)
        if total_m <= 0:
            continue
        w_mult = sum(float(i["token_multiplier"]) * int(i["missions"]) for i in items) / total_m
        w_rel = sum((float(i["success_pct"]) / 100.0) * int(i["missions"]) for i in items) / total_m
        lanes[lane] = {
            "token_multiplier": round(w_mult, 2),
            "reliability": round(w_rel, 3),
            "samples": total_m,
        }
    return {"lanes": lanes, "domain_lanes": domain_lanes}


def format_markdown(report: dict[str, Any]) -> str:
    if not report["groups"] and not report.get("domain_effectiveness") and not report.get("switches"):
        return "No task model evaluator decisions recorded for this workspace in the window."
    lines: list[str] = []
    if report["groups"]:
        lines.extend(
            [
                "| Harness / evaluator | Calls | Fallback / invalid | Overrides | Latency p50 / p95 | Evaluator USD | Est. delta USD | Net USD | Retries / rejects | Verdict |",
                "|---|---|---|---|---|---|---|---|---|---|",
            ]
        )
        for g in report["groups"]:
            lines.append(
                f"| {g['harness']} (`{g['evaluator_model']}`) | {g['calls']} | "
                f"{g['fallbacks']} ({g['fallback_pct']}%) | {g['overrides']} ({g['override_pct']}%) | "
                f"{g['p50_ms'] / 1000:.1f}s / {g['p95_ms'] / 1000:.1f}s | "
                f"${g['evaluator_usd']:.2f} | ${g['est_delta_usd']:+.2f} | ${g['net_usd']:+.2f} | "
                f"{g['cheap_retries']} / {g['rejections']} | {g['verdict']} |"
            )
    if report.get("domain_effectiveness"):
        if lines:
            lines.append("")
        lines.extend(
            [
                "| Domain | Harness / model | Missions | Success | Median tokens | Token mult | Median USD | Retries / rejects | Low-quota picks | Verdict |",
                "|---|---|---|---|---|---|---|---|---|---|",
            ]
        )
        for d in report["domain_effectiveness"]:
            tok_str = f"{round(d['median_tokens'] / 1000)}k" if d["median_tokens"] >= 1000 else str(d["median_tokens"])
            lines.append(
                f"| {d['task_domain']} | {d['harness']} (`{d['model']}`) | {d['missions']} | "
                f"{d['success_pct']:.0f}% | {tok_str} | {d['token_multiplier']:.2f}x | "
                f"${d['median_usd']:.2f} | {d['retries']} / {d['rejections']} | "
                f"{d['low_quota_picks']} | {d['verdict']} |"
            )
    if report.get("switches"):
        if lines:
            lines.append("")
        lines.extend(
            [
                "| Trigger | Switches | Succeeded | Failed |",
                "|---|---|---|---|",
            ]
        )
        for sw in report["switches"]:
            lines.append(
                f"| {sw['trigger']} | {sw['switches']} | {sw['succeeded']} | {sw['failed']} |"
            )
    if report.get("remote_error"):
        lines.append(f"\nRemote ledger skipped: {report['remote_error']}")
    return "\n".join(lines)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Score task model evaluator efficiency for retro.")
    parser.add_argument("--base", type=Path, required=True)
    parser.add_argument("--since", required=True)
    parser.add_argument("--until", default=None)
    parser.add_argument("--ledger", type=Path, default=None)
    parser.add_argument("--remote-ledger", type=Path, default=None)
    parser.add_argument("--outcomes", type=Path, default=None)
    parser.add_argument("--skip-remote", action="store_true")
    parser.add_argument("--write-stats-proposal", type=Path, default=None)
    parser.add_argument("--json", action="store_true")
    args = parser.parse_args(argv)

    local_path = args.ledger or default_ledger()
    rows: list[dict[str, Any]] = []
    if local_path.is_file():
        rows.extend(parse_jsonl(local_path.read_text(encoding="utf-8")))

    remote_error: str | None = None
    if args.remote_ledger is not None:
        if args.remote_ledger.is_file():
            rows.extend(parse_jsonl(args.remote_ledger.read_text(encoding="utf-8")))
    elif not args.skip_remote:
        target = remote_ssh_target(args.base)
        if target:
            remote_rows, remote_error = fetch_remote_jsonl(target)
            rows.extend(remote_rows)

    outcomes: dict[str, dict[str, Any]] = {}
    if args.outcomes and args.outcomes.is_file():
        loaded = json.loads(args.outcomes.read_text(encoding="utf-8"))
        if isinstance(loaded, dict):
            outcomes = loaded

    scoped = filter_rows(rows, base=args.base, since=args.since, until=args.until)
    report = score_rows(scoped, outcomes=outcomes)
    if remote_error:
        report["remote_error"] = remote_error

    if args.write_stats_proposal is not None:
        proposal = build_stats_proposal(report)
        args.write_stats_proposal.parent.mkdir(parents=True, exist_ok=True)
        tmp = args.write_stats_proposal.with_suffix(".json.tmp")
        tmp.write_text(json.dumps(proposal, indent=2) + "\n", encoding="utf-8")
        os.chmod(tmp, 0o600)
        tmp.replace(args.write_stats_proposal)

    if args.json:
        print(json.dumps(report, indent=2))
    else:
        print(format_markdown(report))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
