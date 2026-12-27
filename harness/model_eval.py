#!/usr/bin/env python3
"""Per-harness cheap-model task evaluator with deterministic guardrails and shadow ledger.

Commands:
  eval           Evaluate a JSON task request from stdin (or --input) and print JSON decision.
  refresh-quota  Run skills/status/scripts/status.py --json into local quota-cache.json.
  report         Summarize logged evaluation decisions over a workspace and time window.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import statistics
import subprocess
import sys
import time
from collections.abc import Callable, Mapping
from dataclasses import dataclass
from datetime import UTC, datetime
from enum import StrEnum
from pathlib import Path
from typing import Any

REPO = Path(__file__).resolve().parents[1]
POLICY_FILE = REPO / "harness" / "model-policy.json"
PRICES_FILE = REPO / "harness" / "model-prices.json"
WINDOWS_FILE = REPO / "harness" / "prompt-cache.json"
STATUS_SCRIPT = REPO / "skills" / "status" / "scripts" / "status.py"
PER_MTOK = 1_000_000
DEFAULT_TURN_INPUT_TOKENS = 20_000
DEFAULT_TURN_OUTPUT_TOKENS = 2_000
MAX_SUMMARY_CHARS = 300
MAX_REASON_CHARS = 200

AGENT_ENV = (
    "PAIR_BASE",
    "PAIR_ROLE",
    "AGY_SESSION_FILE",
    "ANTIGRAVITY_AGENT",
    "ANTIGRAVITY_CONVERSATION_ID",
    "ANTIGRAVITY_ROOT_CONVERSATION_ID",
)

SECRET_RE = re.compile(
    r"(?:xox[bp]-[A-Za-z0-9-]+|ghp_[A-Za-z0-9]+|github_pat_[A-Za-z0-9_]+|"
    r"ATATT[A-Za-z0-9_-]+|AKIA[0-9A-Z]{16}|sk-[A-Za-z0-9_-]{16,}|"
    r"-----BEGIN [A-Z ]*PRIVATE KEY-----)"
)

OUTPUT_SCHEMA: dict[str, Any] = {
    "type": "object",
    "required": ["selected_model", "effort", "rule_id", "reason", "confidence"],
    "properties": {
        "selected_model": {"type": "string"},
        "effort": {"type": "string", "enum": ["low", "medium", "high"]},
        "rule_id": {"type": "string"},
        "reason": {"type": "string", "maxLength": MAX_REASON_CHARS},
        "confidence": {"type": "number", "minimum": 0, "maximum": 1},
    },
    "additionalProperties": False,
}

EFFORT_ORDER = ("low", "medium", "high")
LEVEL_ORDER = {"low": 0, "medium": 1, "high": 2}
CAPABILITIES = ("execute", "summarize", "code", "plan", "critique")
AGY_SUBAGENT_ALIASES = ("flash_lite", "flash", "pro", "inherit")
HARNESS_ALLOWED_PROVIDERS: dict[str, set[str]] = {
    "claude-code": {"anthropic"},
    "opencode": {"openai", "google-ai-plan", "google"},
    "antigravity": {"google", "google-ai-plan"},
}


class EvalMode(StrEnum):
    OFF = "off"
    SHADOW = "shadow"
    ENFORCE = "enforce"


class EvalEngine(StrEnum):
    LLM = "llm"
    RULES = "rules"


class EvalStatus(StrEnum):
    OK = "ok"
    GUARDRAIL_OVERRIDDEN = "guardrail_overridden"
    TIMEOUT = "timeout"
    ERROR = "error"
    INVALID_JSON = "invalid_json"
    RULES_FALLBACK = "rules_fallback"


class EvalError(Exception):
    """Raised on invalid evaluation input or broken policy/price tables."""


@dataclass(frozen=True, slots=True, kw_only=True)
class ModelPick:
    model: str
    effort: str
    agy_model: str | None = None

    def as_dict(self) -> dict[str, str | None]:
        return {"model": self.model, "effort": self.effort, "agy_model": self.agy_model}

    def label(self, harness: str, scope: str) -> str:
        if harness == "antigravity" and self.agy_model:
            return self.agy_model
        return f"{self.model}#{self.effort}"


@dataclass(frozen=True, slots=True, kw_only=True)
class RunnerResult:
    status: EvalStatus
    raw_pick: ModelPick | None
    rule_id: str
    reason: str
    latency_ms: int
    tokens_in: int = 0
    tokens_out: int = 0


type RunnerFn = Callable[[dict[str, Any], str, dict[str, Any], float], RunnerResult]


def state_dir() -> Path:
    base = os.environ.get("XDG_STATE_HOME")
    root = Path(base) if base else Path.home() / ".local" / "state"
    return root / "model-eval"


def ledger_path() -> Path:
    return state_dir() / "decisions.jsonl"


def quota_cache_path() -> Path:
    return state_dir() / "quota-cache.json"


def side_env() -> dict[str, str]:
    return {k: v for k, v in os.environ.items() if k not in AGENT_ENV}


def sanitize_text(text: str, limit: int) -> str:
    cleaned = SECRET_RE.sub("[REDACTED]", text.replace("\n", " ").strip())
    return cleaned[:limit]


def load_json(path: Path, label: str) -> dict[str, Any]:
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError) as exc:
        raise EvalError(f"cannot read {label} {path}: {exc}") from exc
    if not isinstance(data, dict):
        raise EvalError(f"{label} {path} must contain a JSON object")
    return data


def resolve_price(prices: Mapping[str, Any], model: str) -> dict[str, Any]:
    models = prices.get("models")
    if not isinstance(models, dict):
        raise EvalError("model-prices.json missing models table")
    short = model.partition("/")[2] or model
    for candidate in (model, short):
        seen: set[str] = set()
        name = candidate
        while name in models and name not in seen:
            seen.add(name)
            entry = models[name]
            if not isinstance(entry, dict):
                break
            if "price_of" not in entry:
                return entry
            name = str(entry["price_of"])
    raise EvalError(f"no price entry for model {model!r}")


def model_unit_cost(prices: Mapping[str, Any], model: str) -> float:
    entry = resolve_price(prices, model)
    return float(entry["input"]) + float(entry["output"])


def expected_turn_usd(
    prices: Mapping[str, Any],
    model: str,
    input_tokens: int = DEFAULT_TURN_INPUT_TOKENS,
    output_tokens: int = DEFAULT_TURN_OUTPUT_TOKENS,
) -> float:
    entry = resolve_price(prices, model)
    return (
        input_tokens * float(entry["cache_read"]) + output_tokens * float(entry["output"])
    ) / PER_MTOK


def cold_rewrite_usd(prices: Mapping[str, Any], model: str, context_tokens: int) -> float:
    if context_tokens <= 0:
        return 0.0
    entry = resolve_price(prices, model)
    provider = str(entry.get("provider", ""))
    if provider == "anthropic":
        rate = float(entry["cache_write"])
    else:
        rate = max(0.0, float(entry["input"]) - float(entry["cache_read"]))
    return context_tokens * rate / PER_MTOK


def evaluator_call_usd(
    prices: Mapping[str, Any], model: str, tokens_in: int, tokens_out: int
) -> float:
    if tokens_in <= 0 and tokens_out <= 0:
        return 0.0
    try:
        entry = resolve_price(prices, model)
    except EvalError:
        return 0.0
    return round(
        (tokens_in * float(entry["input"]) + tokens_out * float(entry["output"])) / PER_MTOK,
        6,
    )


def normalize_provider(harness: str, provider: str) -> str:
    allowed = HARNESS_ALLOWED_PROVIDERS.get(harness)
    if allowed is None:
        raise EvalError(f"unsupported harness {harness!r}")
    if provider not in allowed:
        raise EvalError(
            f"provider {provider!r} is not allowed on harness {harness!r} (provider lock)"
        )
    if provider == "google":
        return "google-ai-plan"
    return provider


def step_effort(effort: str, delta: int, allowed: list[str]) -> str:
    ladder = [e for e in EFFORT_ORDER if e in allowed] or list(EFFORT_ORDER)
    idx = ladder.index(effort) if effort in ladder else 0
    return ladder[max(0, min(len(ladder) - 1, idx + delta))]


def compare_effort(left: str, right: str) -> int:
    return EFFORT_ORDER.index(left) - EFFORT_ORDER.index(right)


def parse_baseline(raw: object, default_effort: str = "medium") -> ModelPick | None:
    if raw is None:
        return None
    if isinstance(raw, str) and raw.strip():
        model, sep, effort = raw.strip().partition("#")
        eff = effort if sep and effort in EFFORT_ORDER else default_effort
        return ModelPick(model=model, effort=eff)
    if isinstance(raw, dict) and isinstance(raw.get("model"), str) and raw["model"]:
        eff = str(raw.get("effort") or raw.get("variant") or default_effort)
        if eff not in EFFORT_ORDER:
            eff = default_effort
        agy_model = raw.get("agy_model")
        return ModelPick(
            model=str(raw["model"]),
            effort=eff,
            agy_model=str(agy_model) if isinstance(agy_model, str) and agy_model else None,
        )
    return None


def format_target(
    policy: Mapping[str, Any], harness: str, scope: str, model: str, effort: str
) -> ModelPick:
    spec = (policy.get("models") or {}).get(model) or {}
    if harness == "antigravity":
        if scope == "subagent":
            alias = spec.get("agy_alias") or "inherit"
            if alias not in AGY_SUBAGENT_ALIASES:
                alias = "inherit"
            return ModelPick(model=model, effort=effort, agy_model=str(alias))
        slugs = spec.get("agy_slugs") or {}
        slug = slugs.get(effort) or slugs.get("high") or slugs.get("medium") or slugs.get("low")
        return ModelPick(model=model, effort=effort, agy_model=str(slug) if slug else None)
    return ModelPick(model=model, effort=effort, agy_model=None)


def candidate_pool(
    policy: Mapping[str, Any],
    prices: Mapping[str, Any],
    harness: str,
    scope: str,
    policy_provider: str,
    opt_in_models: set[str],
    allow_opt_in: bool,
) -> list[str]:
    models = policy.get("models") or {}
    pool: list[str] = []
    for name, spec in models.items():
        if not isinstance(spec, dict) or spec.get("provider") != policy_provider:
            continue
        if spec.get("opt_in_only") and not allow_opt_in and name not in opt_in_models:
            continue
        if harness == "antigravity" and scope == "main" and not (spec.get("agy_slugs") or {}):
            continue
        pool.append(name)
    pool.sort(key=lambda m: (model_unit_cost(prices, m), m))
    if not pool:
        raise EvalError(f"no candidate models for harness={harness!r} provider={policy_provider!r}")
    return pool


def deterministic_pick(
    policy: Mapping[str, Any],
    prices: Mapping[str, Any],
    pool: list[str],
    capability: str,
    complexity: str,
    risk: str,
) -> tuple[ModelPick, str, str]:
    models = policy["models"]
    level = complexity if LEVEL_ORDER[complexity] >= LEVEL_ORDER[risk] else risk
    default_effort = str(policy["default_efforts"][capability][level])

    if capability == "critique" and risk == "high":
        chosen = max(
            pool,
            key=lambda m: (int(models[m]["traits"]["critique"]), -model_unit_cost(prices, m)),
        )
        eff = step_effort("high", 0, list(models[chosen]["efforts"]))
        return (
            ModelPick(model=chosen, effort=eff),
            "critique.high-risk.top-critic",
            "high-risk critique selects top provider critic at high effort",
        )

    threshold = int(policy["thresholds"][capability][level])
    qualifying = [m for m in pool if int(models[m]["traits"][capability]) >= threshold]
    if qualifying:
        chosen = min(qualifying, key=lambda m: (model_unit_cost(prices, m), m))
    else:
        chosen = max(
            pool,
            key=lambda m: (int(models[m]["traits"][capability]), -model_unit_cost(prices, m)),
        )
    eff = step_effort(default_effort, 0, list(models[chosen]["efforts"]))
    rule_id = f"{capability}.{level}.cheapest-capable"
    reason = f"{level} {capability} selects cheapest capable provider model"
    return ModelPick(model=chosen, effort=eff), rule_id, reason


def resolve_evaluator_config(
    policy: Mapping[str, Any], harness: str, policy_provider: str
) -> dict[str, Any]:
    evaluators = policy.get("evaluators") or {}
    entry = evaluators.get(harness)
    if harness == "opencode" and isinstance(entry, dict):
        entry = entry.get(policy_provider)
    if not isinstance(entry, dict) or not entry.get("model"):
        raise EvalError(f"no evaluator configured for harness={harness!r} provider={policy_provider!r}")
    return entry


def build_prompt(
    request: Mapping[str, Any],
    policy: Mapping[str, Any],
    prices: Mapping[str, Any],
    pool: list[str],
) -> str:
    candidates = []
    for name in pool:
        spec = policy["models"][name]
        p = resolve_price(prices, name)
        candidates.append(
            {
                "model": name,
                "traits": spec["traits"],
                "efforts": spec["efforts"],
                "usd_per_mtok": {"in": p["input"], "out": p["output"]},
            }
        )
    payload = {
        "caller": str(request.get("caller") or ""),
        "scope": str(request.get("scope") or "subagent"),
        "capability": str(request.get("capability") or "code"),
        "complexity": str(request.get("complexity") or "medium"),
        "risk": str(request.get("risk") or "medium"),
        "failed_attempts": int(request.get("failed_attempts") or 0),
        "task_summary": sanitize_text(str(request.get("task_summary") or ""), MAX_SUMMARY_CHARS),
        "candidates": candidates,
    }
    return (
        "You are a task model evaluator. Pick the cheapest candidate model and effort that "
        "reliably meets the task capability, complexity, and risk. High-risk critique must "
        "select the highest critique trait. Reply ONLY with JSON matching this schema: "
        f"{json.dumps(OUTPUT_SCHEMA, separators=(',', ':'))}\n"
        f"Task: {json.dumps(payload, separators=(',', ':'))}"
    )


def validate_llm_payload(payload: object) -> tuple[ModelPick, str, str] | None:
    if not isinstance(payload, dict):
        return None
    if set(payload.keys()) != set(OUTPUT_SCHEMA["required"]):
        return None
    model = payload.get("selected_model")
    effort = payload.get("effort")
    rule_id = payload.get("rule_id")
    reason = payload.get("reason")
    confidence = payload.get("confidence")
    if not isinstance(model, str) or not model.strip():
        return None
    if effort not in EFFORT_ORDER:
        return None
    if not isinstance(rule_id, str) or not rule_id.strip():
        return None
    if not isinstance(reason, str) or not reason.strip():
        return None
    if not isinstance(confidence, int | float) or not (0.0 <= float(confidence) <= 1.0):
        return None
    return (
        ModelPick(model=model.strip(), effort=str(effort)),
        rule_id.strip(),
        sanitize_text(reason, MAX_REASON_CHARS),
    )


def extract_json_object(text: str) -> dict[str, Any] | None:
    stripped = text.strip()
    if stripped.startswith("```"):
        stripped = re.sub(r"^```(?:json)?\s*|\s*```$", "", stripped, flags=re.DOTALL).strip()
    decoder = json.JSONDecoder()
    idx = 0
    while idx < len(stripped):
        start = stripped.find("{", idx)
        if start == -1:
            return None
        try:
            parsed, end = decoder.raw_decode(stripped, start)
        except ValueError:
            idx = start + 1
            continue
        if isinstance(parsed, dict):
            return parsed
        idx = end
    return None


def parse_cli_output(harness: str, stdout: str) -> tuple[dict[str, Any] | None, int, int]:
    tokens_in = 0
    tokens_out = 0
    if harness == "claude-code":
        outer = extract_json_object(stdout)
        if not outer:
            return None, 0, 0
        usage = outer.get("usage")
        if isinstance(usage, dict):
            tokens_in = int(usage.get("input_tokens") or 0)
            tokens_out = int(usage.get("output_tokens") or 0)
        structured = outer.get("structured_output")
        if isinstance(structured, dict):
            return structured, tokens_in, tokens_out
        result_text = outer.get("result")
        if isinstance(result_text, str):
            return extract_json_object(result_text), tokens_in, tokens_out
        return outer, tokens_in, tokens_out

    if harness == "antigravity":
        outer = extract_json_object(stdout)
        if not outer:
            return None, 0, 0
        usage = outer.get("usage")
        if isinstance(usage, dict):
            tokens_in = int(usage.get("input_tokens") or usage.get("prompt_tokens") or 0)
            tokens_out = int(usage.get("output_tokens") or usage.get("completion_tokens") or 0)
        structured = outer.get("structured_output")
        if isinstance(structured, dict):
            return structured, tokens_in, tokens_out
        response = outer.get("response")
        if isinstance(response, dict):
            return response, tokens_in, tokens_out
        if isinstance(response, str):
            return extract_json_object(response), tokens_in, tokens_out
        return outer, tokens_in, tokens_out

    # OpenCode `--format json` emits NDJSON event lines or a single JSON payload.
    text_parts: list[str] = []
    for line in stdout.splitlines():
        line = line.strip()
        if not line:
            continue
        try:
            event = json.loads(line)
        except ValueError:
            continue
        if not isinstance(event, dict):
            continue
        if "selected_model" in event:
            return event, tokens_in, tokens_out
        part = event.get("part") if isinstance(event.get("part"), dict) else {}
        if isinstance(part.get("text"), str):
            text_parts.append(part["text"])
        if isinstance(event.get("text"), str):
            text_parts.append(event["text"])
        tokens = part.get("tokens") or event.get("tokens") or event.get("usage")
        if isinstance(tokens, dict):
            tokens_in = max(tokens_in, int(tokens.get("input") or tokens.get("input_tokens") or 0))
            tokens_out = max(
                tokens_out, int(tokens.get("output") or tokens.get("output_tokens") or 0)
            )
    combined = "\n".join(text_parts) if text_parts else stdout
    return extract_json_object(combined), tokens_in, tokens_out


def build_cli_command(
    harness: str, eval_cfg: Mapping[str, Any], prompt: str, timeout_s: float
) -> tuple[list[str], dict[str, str] | None]:
    schema_json = json.dumps(OUTPUT_SCHEMA, separators=(",", ":"))
    cli_model = str(eval_cfg.get("cli_model") or eval_cfg["model"])
    effort = str(eval_cfg.get("effort") or "low")
    if harness == "claude-code":
        cmd = [
            "claude",
            "-p",
            "--model",
            cli_model,
            "--effort",
            effort,
            "--output-format",
            "json",
            "--json-schema",
            schema_json,
            "--setting-sources",
            "",
            "--strict-mcp-config",
            "--mcp-config",
            '{"mcpServers":{}}',
            "--disable-slash-commands",
            "--tools",
            "",
            "--no-session-persistence",
            "--",
            prompt,
        ]
        return cmd, None
    if harness == "opencode":
        cmd = [
            "opencode",
            "run",
            "--model",
            cli_model,
            "--format",
            "json",
            "--archived",
            "--standalone",
            prompt,
        ]
        return cmd, None
    if harness == "antigravity":
        agy = os.environ.get("AGY_BIN") or "agy"
        sec = max(1, int(round(timeout_s)))
        cmd = [
            agy,
            "-p",
            prompt,
            "--model",
            cli_model,
            "--effort",
            effort,
            "--output-format",
            "json",
            "--json-schema",
            schema_json,
            "--print-timeout",
            f"{sec}s",
            "--disable-slash-commands",
        ]
        return cmd, side_env()
    raise EvalError(f"unsupported harness {harness!r}")


def run_cheap_model(
    eval_cfg: dict[str, Any],
    prompt: str,
    request: dict[str, Any],
    timeout_s: float,
) -> RunnerResult:
    harness = str(request["harness"])
    cmd, env = build_cli_command(harness, eval_cfg, prompt, timeout_s)
    started = time.monotonic()
    try:
        proc = subprocess.run(
            cmd,
            capture_output=True,
            text=True,
            timeout=timeout_s,
            stdin=subprocess.DEVNULL,
            env=env,
            check=False,
        )
    except subprocess.TimeoutExpired:
        elapsed = int((time.monotonic() - started) * 1000)
        return RunnerResult(
            status=EvalStatus.TIMEOUT,
            raw_pick=None,
            rule_id="fallback.timeout",
            reason=f"evaluator timed out after {elapsed}ms",
            latency_ms=elapsed,
        )
    except OSError as exc:
        elapsed = int((time.monotonic() - started) * 1000)
        return RunnerResult(
            status=EvalStatus.ERROR,
            raw_pick=None,
            rule_id="fallback.error",
            reason=sanitize_text(f"evaluator launch failed: {exc}", MAX_REASON_CHARS),
            latency_ms=elapsed,
        )

    elapsed = int((time.monotonic() - started) * 1000)
    if proc.returncode != 0:
        return RunnerResult(
            status=EvalStatus.ERROR,
            raw_pick=None,
            rule_id="fallback.error",
            reason=sanitize_text(
                f"evaluator exited {proc.returncode}: {proc.stderr.strip()}", MAX_REASON_CHARS
            ),
            latency_ms=elapsed,
        )

    payload, tokens_in, tokens_out = parse_cli_output(harness, proc.stdout)
    validated = validate_llm_payload(payload)
    if validated is None:
        return RunnerResult(
            status=EvalStatus.INVALID_JSON,
            raw_pick=None,
            rule_id="fallback.invalid-json",
            reason="evaluator returned invalid schema JSON",
            latency_ms=elapsed,
            tokens_in=tokens_in,
            tokens_out=tokens_out,
        )
    pick, rule_id, reason = validated
    return RunnerResult(
        status=EvalStatus.OK,
        raw_pick=pick,
        rule_id=rule_id,
        reason=reason,
        latency_ms=elapsed,
        tokens_in=tokens_in,
        tokens_out=tokens_out,
    )


def read_cached_quota(
    policy: Mapping[str, Any],
    harness: str,
    policy_provider: str,
    explicit_quota: object,
    now_ts: float | None = None,
) -> dict[str, Any]:
    if isinstance(explicit_quota, dict):
        return explicit_quota
    path = quota_cache_path()
    if not path.is_file():
        return {"stale": True}
    try:
        cached = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return {"stale": True}
    if not isinstance(cached, dict):
        return {"stale": True}
    ts = cached.get("fetched_at")
    ttl = int(policy.get("quota_cache_ttl_seconds", 300))
    now = time.time() if now_ts is None else now_ts
    if not isinstance(ts, int | float) or (now - float(ts)) > ttl:
        return {"stale": True}
    key = "claude" if harness == "claude-code" else ("openai" if policy_provider == "openai" else "google")
    providers = cached.get("providers")
    if not isinstance(providers, dict) or not isinstance(providers.get(key), dict):
        return {"stale": True}
    entry = providers[key]
    return {
        "five_hour_left_pct": entry.get("five_hour_left_pct"),
        "week_left_pct": entry.get("week_left_pct"),
        "stale": False,
    }


def min_quota_left(quota: Mapping[str, Any]) -> float | None:
    if quota.get("stale"):
        return None
    vals = [
        float(quota[k])
        for k in ("five_hour_left_pct", "week_left_pct")
        if isinstance(quota.get(k), int | float)
    ]
    return min(vals) if vals else None


def append_ledger(record: Mapping[str, Any], path: Path | None = None) -> None:
    target = path or ledger_path()
    try:
        target.parent.mkdir(parents=True, exist_ok=True)
        os.chmod(target.parent, 0o700)
        fd = os.open(str(target), os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)
        with os.fdopen(fd, "a", encoding="utf-8") as handle:
            handle.write(json.dumps(record, separators=(",", ":")) + "\n")
    except OSError:
        return


def evaluate(
    request: Mapping[str, Any],
    *,
    policy: Mapping[str, Any] | None = None,
    prices: Mapping[str, Any] | None = None,
    runner: RunnerFn | None = None,
    write_ledger: bool = True,
    now_ts: float | None = None,
) -> dict[str, Any]:
    pol = dict(policy) if policy is not None else load_json(POLICY_FILE, "policy")
    prc = dict(prices) if prices is not None else load_json(PRICES_FILE, "prices")

    harness = str(request.get("harness") or "")
    raw_provider = str(request.get("provider") or "")
    policy_provider = normalize_provider(harness, raw_provider)
    scope = str(request.get("scope") or "subagent")
    if scope not in ("main", "subagent"):
        raise EvalError(f"unsupported scope {scope!r}")
    capability = str(request.get("capability") or "code")
    if capability not in CAPABILITIES:
        raise EvalError(f"unsupported capability {capability!r}")
    complexity = str(request.get("complexity") or "medium")
    risk = str(request.get("risk") or "medium")
    if complexity not in LEVEL_ORDER or risk not in LEVEL_ORDER:
        raise EvalError(f"invalid complexity={complexity!r} or risk={risk!r}")

    failed_attempts = max(0, int(request.get("failed_attempts") or 0))
    caller = str(request.get("caller") or "unknown")
    opt_in_models = {str(m) for m in (request.get("opt_in_models") or []) if isinstance(m, str)}
    allow_opt_in = failed_attempts >= 2
    baseline_pick = parse_baseline(request.get("baseline"))

    mode_str = str(request.get("mode") or os.environ.get("MODEL_EVAL_MODE") or pol.get("mode") or "shadow")
    if mode_str not in {m.value for m in EvalMode}:
        raise EvalError(f"unsupported mode {mode_str!r}")
    mode = EvalMode(mode_str)

    engine_str = str(request.get("engine") or os.environ.get("MODEL_EVAL_ENGINE") or "llm")
    if engine_str not in {e.value for e in EvalEngine}:
        raise EvalError(f"unsupported engine {engine_str!r}")
    engine = EvalEngine(engine_str)

    pool = candidate_pool(pol, prc, harness, scope, policy_provider, opt_in_models, allow_opt_in)
    det_pick, det_rule, det_reason = deterministic_pick(pol, prc, pool, capability, complexity, risk)

    if mode == EvalMode.OFF:
        effective = (
            format_target(pol, harness, scope, baseline_pick.model, baseline_pick.effort)
            if baseline_pick
            else format_target(pol, harness, scope, det_pick.model, det_pick.effort)
        )
        return {
            "mode": mode.value,
            "evaluator_model": "off",
            "evaluator_status": EvalStatus.RULES_FALLBACK.value,
            "evaluator_latency_ms": 0,
            "evaluator_tokens_in": 0,
            "evaluator_tokens_out": 0,
            "evaluator_cost_usd": 0.0,
            "raw_pick": None,
            "guardrail_overrides": [],
            "selected": effective.as_dict(),
            "effective": effective.as_dict(),
            "cache_action": "fresh",
            "rule_id": "mode.off",
            "estimated_usd_per_turn": round(expected_turn_usd(prc, effective.model), 4),
            "quota_adjusted": False,
            "reason": "evaluator mode is off; using baseline",
        }

    eval_cfg = resolve_evaluator_config(pol, harness, policy_provider)
    eval_model_name = str(eval_cfg["model"])
    timeout_s = float(pol.get("evaluator_timeout_ms", 8000)) / 1000.0

    if engine == EvalEngine.RULES:
        run_res = RunnerResult(
            status=EvalStatus.RULES_FALLBACK,
            raw_pick=None,
            rule_id=det_rule,
            reason=det_reason,
            latency_ms=0,
        )
        eval_model_logged = "rules-fallback"
    else:
        prompt = build_prompt(request, pol, prc, pool)
        run_fn = runner or run_cheap_model
        run_res = run_fn(eval_cfg, prompt, dict(request), timeout_s)
        eval_model_logged = eval_model_name

    overrides: list[str] = []
    if run_res.status == EvalStatus.OK and run_res.raw_pick is not None:
        cur_model = run_res.raw_pick.model
        cur_effort = run_res.raw_pick.effort
        rule_id = run_res.rule_id
        reason = run_res.reason
    else:
        cur_model = det_pick.model
        cur_effort = det_pick.effort
        rule_id = det_rule
        reason = f"{det_reason} ({run_res.reason})" if run_res.status != EvalStatus.RULES_FALLBACK else det_reason

    models_table = pol["models"]
    # Guardrail 1: provider lock & candidate membership (never cross providers).
    if cur_model not in models_table or models_table[cur_model].get("provider") != policy_provider:
        cur_model = det_pick.model
        cur_effort = det_pick.effort
        overrides.append("provider_lock")
    elif cur_model not in pool:
        cur_model = det_pick.model
        cur_effort = det_pick.effort
        overrides.append("opt_in_guard")

    allowed_efforts = list(models_table[cur_model]["efforts"])
    if cur_effort not in allowed_efforts:
        cur_effort = step_effort(cur_effort, 0, allowed_efforts)
        overrides.append("effort_clamp")

    # Guardrail 2: high-risk critique minimum top critic + high effort.
    if capability == "critique" and risk == "high":
        top_critic = max(
            pool,
            key=lambda m: (int(models_table[m]["traits"]["critique"]), -model_unit_cost(prc, m)),
        )
        top_score = int(models_table[top_critic]["traits"]["critique"])
        if int(models_table[cur_model]["traits"]["critique"]) < top_score or compare_effort(cur_effort, "high") < 0:
            cur_model = top_critic
            cur_effort = step_effort("high", 0, list(models_table[cur_model]["efforts"]))
            overrides.append("critique_high_risk_floor")

    # Guardrail 3: Claude Code pair reviewer hard minimum floor (U2).
    pair_floor_applied = False
    if harness == "claude-code" and caller in ("task.reviewer", "pair.reviewer"):
        floor = (pol.get("constraints") or {}).get("claude_pair_reviewer_floor") or {}
        floor_model = str(floor.get("model") or "claude-opus-5-5")
        floor_effort = str(floor.get("effort") or "high")
        if model_unit_cost(prc, cur_model) < model_unit_cost(prc, floor_model):
            cur_model = floor_model
            pair_floor_applied = True
        if cur_model == floor_model and compare_effort(cur_effort, floor_effort) < 0:
            cur_effort = floor_effort
            pair_floor_applied = True
        if pair_floor_applied:
            overrides.append("pair_floor")

    # Guardrail 4: failure escalation (effort first, then model tier).
    if failed_attempts >= 1:
        upgraded_effort = step_effort(cur_effort, 1, list(models_table[cur_model]["efforts"]))
        if upgraded_effort != cur_effort:
            cur_effort = upgraded_effort
            overrides.append("failure_escalation")
        if failed_attempts >= 2:
            full_pool = candidate_pool(pol, prc, harness, scope, policy_provider, opt_in_models, True)
            cur_cost = model_unit_cost(prc, cur_model)
            higher = [m for m in full_pool if model_unit_cost(prc, m) > cur_cost]
            if higher:
                cur_model = higher[0]
                cur_effort = step_effort(cur_effort, 0, list(models_table[cur_model]["efforts"]))
                if "failure_escalation" not in overrides:
                    overrides.append("failure_escalation")

    # Guardrail 5: cached quota softening (<= 15%, fail-open, non-critical only, never floors).
    quota = read_cached_quota(pol, harness, policy_provider, request.get("quota"), now_ts=now_ts)
    quota_pct = min_quota_left(quota)
    quota_adjusted = False
    non_critical = capability in ("execute", "summarize") or (capability == "code" and risk == "low")
    protected_floor = harness == "claude-code" and caller in ("task.reviewer", "pair.reviewer")
    if (
        quota_pct is not None
        and quota_pct <= float(pol.get("quota_downgrade_pct", 15))
        and non_critical
        and not protected_floor
    ):
        lowered_effort = step_effort(cur_effort, -1, list(models_table[cur_model]["efforts"]))
        if lowered_effort != cur_effort:
            cur_effort = lowered_effort
            quota_adjusted = True
            overrides.append("quota_soften")
        else:
            cur_cost = model_unit_cost(prc, cur_model)
            cheaper = [m for m in pool if model_unit_cost(prc, m) < cur_cost]
            if cheaper:
                cur_model = cheaper[-1]
                cur_effort = step_effort("low", 0, list(models_table[cur_model]["efforts"]))
                quota_adjusted = True
                overrides.append("quota_soften")

    # Guardrail 6: warm-cache break-even check.
    worker = request.get("worker") if isinstance(request.get("worker"), dict) else {}
    cache_action = "fresh"
    if worker.get("warm") and isinstance(worker.get("current_model"), str) and worker["current_model"]:
        warm_model = str(worker["current_model"])
        if warm_model == cur_model:
            cache_action = "keep-warm"
        elif warm_model in models_table and models_table[warm_model].get("provider") == policy_provider:
            ctx_tokens = max(0, int(worker.get("context_tokens") or 0))
            expected_turns = max(1, int(worker.get("expected_turns") or 2))
            cold_penalty = cold_rewrite_usd(prc, cur_model, ctx_tokens)
            turn_saving = (
                expected_turn_usd(prc, warm_model) - expected_turn_usd(prc, cur_model)
            ) * expected_turns
            min_ratio = float(pol.get("min_cache_saving_ratio", 0.2))
            if turn_saving <= cold_penalty * (1.0 + min_ratio):
                cur_model = warm_model
                cur_effort = step_effort(cur_effort, 0, list(models_table[cur_model]["efforts"]))
                cache_action = "keep-warm"
                overrides.append("warm_cache")
            else:
                cache_action = "switch-cold"

    selected = format_target(pol, harness, scope, cur_model, cur_effort)
    if harness == "antigravity" and scope == "subagent" and run_res.raw_pick is not None:
        if selected.agy_model in AGY_SUBAGENT_ALIASES:
            pass

    if mode == EvalMode.SHADOW and baseline_pick is not None:
        effective = format_target(pol, harness, scope, baseline_pick.model, baseline_pick.effort)
    else:
        effective = selected

    final_status = run_res.status
    if final_status == EvalStatus.OK and overrides:
        final_status = EvalStatus.GUARDRAIL_OVERRIDDEN

    eval_cost_usd = (
        evaluator_call_usd(prc, eval_model_name, run_res.tokens_in, run_res.tokens_out)
        if engine == EvalEngine.LLM
        else 0.0
    )
    selected_turn_usd = expected_turn_usd(prc, selected.model)
    baseline_turn_usd = (
        expected_turn_usd(prc, baseline_pick.model)
        if baseline_pick is not None and baseline_pick.model in models_table
        else selected_turn_usd
    )
    est_delta_usd = round(selected_turn_usd - baseline_turn_usd, 4)

    ts = datetime.fromtimestamp(time.time() if now_ts is None else now_ts, tz=UTC).strftime(
        "%Y-%m-%dT%H:%M:%SZ"
    )
    clean_reason = sanitize_text(reason, MAX_REASON_CHARS)
    if mode == EvalMode.SHADOW and baseline_pick is not None:
        clean_reason = sanitize_text(f"{clean_reason} (shadow keeps baseline)", MAX_REASON_CHARS)

    if write_ledger:
        append_ledger(
            {
                "ts": ts,
                "workspace_base": str(request.get("workspace_base") or ""),
                "session_id": str(request.get("session_id") or ""),
                "run_id": str(request.get("run_id") or ""),
                "caller": caller,
                "scope": scope,
                "harness": harness,
                "provider": policy_provider,
                "capability": capability,
                "risk": risk,
                "failed_attempts": failed_attempts,
                "evaluator_model": eval_model_logged,
                "evaluator_status": final_status.value,
                "evaluator_latency_ms": run_res.latency_ms,
                "evaluator_tokens_in": run_res.tokens_in,
                "evaluator_tokens_out": run_res.tokens_out,
                "evaluator_cost_usd": eval_cost_usd,
                "raw_pick": run_res.raw_pick.label(harness, scope) if run_res.raw_pick else None,
                "guardrail_overrides": overrides,
                "baseline": baseline_pick.label(harness, scope) if baseline_pick else None,
                "selected": selected.label(harness, scope),
                "effective": effective.label(harness, scope),
                "cache_action": cache_action,
                "mode": mode.value,
                "est_delta_usd": est_delta_usd,
                "reason": clean_reason,
            }
        )

    return {
        "mode": mode.value,
        "evaluator_model": eval_model_logged,
        "evaluator_status": final_status.value,
        "evaluator_latency_ms": run_res.latency_ms,
        "evaluator_tokens_in": run_res.tokens_in,
        "evaluator_tokens_out": run_res.tokens_out,
        "evaluator_cost_usd": eval_cost_usd,
        "raw_pick": run_res.raw_pick.as_dict() if run_res.raw_pick else None,
        "guardrail_overrides": overrides,
        "selected": selected.as_dict(),
        "effective": effective.as_dict(),
        "cache_action": cache_action,
        "rule_id": rule_id,
        "estimated_usd_per_turn": round(selected_turn_usd, 4),
        "est_delta_usd": est_delta_usd,
        "quota_adjusted": quota_adjusted,
        "reason": clean_reason,
    }


def refresh_quota() -> dict[str, Any]:
    proc = subprocess.run(
        [sys.executable, "-I", str(STATUS_SCRIPT), "--json"],
        capture_output=True,
        text=True,
        timeout=25,
        stdin=subprocess.DEVNULL,
        check=False,
    )
    if proc.returncode != 0:
        raise EvalError(f"status.py exited {proc.returncode}: {proc.stderr.strip()}")
    raw = json.loads(proc.stdout)
    providers: dict[str, dict[str, float | None]] = {}
    for key in ("claude", "openai", "google"):
        entry = raw.get(key) if isinstance(raw, dict) else None
        if not isinstance(entry, dict):
            continue
        windows = entry.get("windows") if isinstance(entry.get("windows"), dict) else entry
        five_h = windows.get("5h_left_pct") or windows.get("five_hour_left_pct")
        week = windows.get("week_left_pct") or windows.get("weekly_left_pct")
        providers[key] = {
            "five_hour_left_pct": float(five_h) if isinstance(five_h, int | float) else None,
            "week_left_pct": float(week) if isinstance(week, int | float) else None,
        }
    snapshot = {"fetched_at": time.time(), "providers": providers}
    target = quota_cache_path()
    target.parent.mkdir(parents=True, exist_ok=True)
    os.chmod(target.parent, 0o700)
    tmp = target.with_suffix(".json.tmp")
    tmp.write_text(json.dumps(snapshot, indent=2), encoding="utf-8")
    os.chmod(tmp, 0o600)
    tmp.replace(target)
    return snapshot


def summarize_ledger(
    entries: list[dict[str, Any]],
    *,
    base: str | None = None,
    since: str | None = None,
    until: str | None = None,
) -> dict[str, Any]:
    norm_base = str(Path(base).resolve()) if base else None
    filtered: list[dict[str, Any]] = []
    for row in entries:
        ts = str(row.get("ts") or "")
        if since and ts < since:
            continue
        if until and ts > until:
            continue
        if norm_base:
            row_base = str(row.get("workspace_base") or "")
            if not row_base:
                continue
            try:
                resolved = str(Path(row_base).resolve())
            except OSError:
                resolved = row_base
            if resolved != norm_base and not resolved.startswith(norm_base + os.sep):
                continue
        filtered.append(row)

    by_group: dict[str, list[dict[str, Any]]] = {}
    for row in filtered:
        key = f"{row.get('harness', 'unknown')} ({row.get('evaluator_model', 'unknown')})"
        by_group.setdefault(key, []).append(row)

    groups = []
    for label, rows in sorted(by_group.items()):
        calls = len(rows)
        fallbacks = sum(
            1
            for r in rows
            if r.get("evaluator_status") in ("timeout", "error", "invalid_json", "rules_fallback")
        )
        overrides = sum(1 for r in rows if r.get("guardrail_overrides"))
        latencies = sorted(int(r.get("evaluator_latency_ms") or 0) for r in rows)
        p50 = int(statistics.median(latencies)) if latencies else 0
        p95 = latencies[min(len(latencies) - 1, int(len(latencies) * 0.95))] if latencies else 0
        eval_usd = round(sum(float(r.get("evaluator_cost_usd") or 0.0) for r in rows), 4)
        est_delta = round(sum(float(r.get("est_delta_usd") or 0.0) for r in rows), 4)
        net_usd = round(est_delta + eval_usd, 4)
        groups.append(
            {
                "group": label,
                "calls": calls,
                "fallbacks": fallbacks,
                "fallback_pct": round(100.0 * fallbacks / calls, 1) if calls else 0.0,
                "overrides": overrides,
                "override_pct": round(100.0 * overrides / calls, 1) if calls else 0.0,
                "p50_ms": p50,
                "p95_ms": p95,
                "evaluator_usd": eval_usd,
                "est_delta_usd": est_delta,
                "net_usd": net_usd,
            }
        )
    return {"total_calls": len(filtered), "groups": groups}


def load_ledger(path: Path | None = None) -> list[dict[str, Any]]:
    target = path or ledger_path()
    if not target.is_file():
        return []
    rows = []
    for line in target.read_text(encoding="utf-8").splitlines():
        try:
            obj = json.loads(line)
        except ValueError:
            continue
        if isinstance(obj, dict):
            rows.append(obj)
    return rows


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Task model evaluator CLI.")
    sub = parser.add_subparsers(dest="cmd", required=True)

    p_eval = sub.add_parser("eval", help="Evaluate one task request JSON from stdin or --input.")
    p_eval.add_argument("--input", type=Path, default=None)
    p_eval.add_argument("--json", action="store_true", help="Emit JSON output (default).")
    p_eval.add_argument("--no-log", action="store_true", help="Skip appending to decisions.jsonl.")

    sub.add_parser("refresh-quota", help="Refresh cached quota snapshot via status.py.")

    p_rep = sub.add_parser("report", help="Summarize decisions.jsonl over a workspace/window.")
    p_rep.add_argument("--base", default=None)
    p_rep.add_argument("--since", default=None)
    p_rep.add_argument("--until", default=None)
    p_rep.add_argument("--ledger", type=Path, default=None)
    p_rep.add_argument("--json", action="store_true")

    args = parser.parse_args(argv)
    try:
        if args.cmd == "eval":
            raw_text = (
                args.input.read_text(encoding="utf-8") if args.input else sys.stdin.read()
            )
            req = json.loads(raw_text)
            if not isinstance(req, dict):
                raise EvalError("request JSON must be an object")
            decision = evaluate(req, write_ledger=not args.no_log)
            print(json.dumps(decision, indent=2))
            return 0
        if args.cmd == "refresh-quota":
            snap = refresh_quota()
            print(json.dumps(snap, indent=2))
            return 0
        if args.cmd == "report":
            summary = summarize_ledger(
                load_ledger(args.ledger), base=args.base, since=args.since, until=args.until
            )
            if args.json:
                print(json.dumps(summary, indent=2))
            else:
                print(f"Total evaluations: {summary['total_calls']}")
                for g in summary["groups"]:
                    print(
                        f"- {g['group']}: calls={g['calls']} fallbacks={g['fallbacks']} "
                        f"({g['fallback_pct']}%) overrides={g['overrides']} ({g['override_pct']}%) "
                        f"p50={g['p50_ms']}ms p95={g['p95_ms']}ms eval=${g['evaluator_usd']:.4f} "
                        f"delta=${g['est_delta_usd']:.4f} net=${g['net_usd']:.4f}"
                    )
            return 0
    except (OSError, ValueError, EvalError) as exc:
        print(f"model_eval: {exc}", file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
