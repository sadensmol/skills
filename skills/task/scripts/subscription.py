"""The subscription plan behind a task budget: its price, its weekly window and its rate.

A task budget is set and shown in percent of the provider plan's weekly window, and in the
part of the plan's monthly price that percent is worth. The check still counts the spend at
API prices; the rate converts it: the API dollars one percent of the week buys, calibrated
from this machine's own spend since the window opened (`budget.py calibrate`):

    rate = API dollars spent in the window / the percent of the window the plan reports used

Spend this machine does not see (the web app, another machine, a cloud agent) makes the rate
low, so a task's percent reads high: the budget stops early, never late.

<state>/task-budget/plans.json holds the monthly price of each plan, set once by the user's
answer (`budget.py plans --set anthropic=200`). <state>/task-budget/rates.json holds the
rates and the read offsets of the transcripts they came from.
"""

from __future__ import annotations

import importlib.util
import json
import math
import os
from collections.abc import Mapping
from dataclasses import dataclass
from datetime import UTC, datetime, timedelta
from pathlib import Path
from types import ModuleType

SCRIPTS = Path(__file__).resolve().parent
STATUS_SCRIPT = SCRIPTS.parents[1] / "status" / "scripts" / "status.py"
PLANS_FILE = "plans.json"
RATES_FILE = "rates.json"
PROVIDERS = {"anthropic": "Claude", "openai": "OpenAI", "google": "Google"}
STATUS_READERS = {"anthropic": "claude", "openai": "openai", "google": "google"}
WEEK = timedelta(days=7)
WEEKS_PER_MONTH = 52 / 12
# below this used percent the window holds too little spend: the last rate stands
MIN_USED_PCT = 1.0
# a rate older than this is calibrated again in the background by the next check
RATE_MAX_AGE_SECONDS = 30 * 60
# a task role may estimate its own budget once, up to this percent of the week; more needs
# the user's `task budget raise <n>%`
MAX_ESTIMATE_WEEK_PCT = 25.0
# a budget in percent is rounded up to this step
PCT_STEP = 0.5


class PlanError(Exception):
    """A plan whose price, window or rate cannot be read."""


def label(provider: str) -> str:
    return PROVIDERS.get(provider, provider or "unknown")


def load_plans(state: Path) -> dict[str, float]:
    """Provider → monthly price in USD. A missing or broken file reads as no plans."""
    try:
        raw = json.loads((state / PLANS_FILE).read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return {}
    if not isinstance(raw, dict):
        return {}
    plans = {}
    for provider, entry in raw.items():
        price = entry.get("usd_month") if isinstance(entry, dict) else None
        if provider in PROVIDERS and isinstance(price, (int, float)) and price > 0:
            plans[provider] = float(price)
    return plans


def save_plans(state: Path, plans: Mapping[str, float]) -> None:
    state.mkdir(parents=True, exist_ok=True)
    path = state / PLANS_FILE
    tmp = path.with_name(PLANS_FILE + ".tmp")
    tmp.write_text(json.dumps({p: {"usd_month": v} for p, v in sorted(plans.items())},
                              indent=1) + "\n", encoding="utf-8")
    tmp.chmod(0o600)
    tmp.replace(path)


def parse_plan(text: str) -> tuple[str, float]:
    """`anthropic=200` → ("anthropic", 200.0)."""
    provider, _, price = text.partition("=")
    provider = provider.strip().lower()
    if provider not in PROVIDERS:
        raise PlanError(f"unknown provider {provider!r}: use one of {', '.join(PROVIDERS)}")
    try:
        usd = float(price)
    except ValueError:
        raise PlanError(f"{text!r} has no monthly price in USD") from None
    if not math.isfinite(usd) or usd <= 0:
        raise PlanError(f"{text!r}: the monthly price must be above 0")
    return provider, usd


@dataclass(frozen=True, slots=True)
class Window:
    """The plan's weekly window: the percent used and when it resets."""

    used_pct: float
    resets: datetime

    @property
    def opened(self) -> datetime:
        return self.resets - WEEK


def _status() -> ModuleType:
    spec = importlib.util.spec_from_file_location("sadensmol_status", STATUS_SCRIPT)
    if spec is None or spec.loader is None:
        raise PlanError(f"cannot load {STATUS_SCRIPT}")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def read_window(provider: str) -> Window:
    """The weekly window the provider reports now; the most used one when it has several
    (agy reports one per model group)."""
    status = _status()
    try:
        result = getattr(status, STATUS_READERS[provider])()
    except status.Unavailable as exc:
        raise PlanError(f"the {label(provider)} plan usage is unavailable: {exc}") from exc
    weeks = [w for w in result.get("windows", [])
             if w.get("window") == "week" and w.get("used") is not None and w.get("reset")]
    if not weeks:
        raise PlanError(f"the {label(provider)} plan reports no weekly window")
    week = max(weeks, key=lambda w: w["used"])
    return Window(used_pct=float(week["used"]),
                  resets=datetime.fromtimestamp(float(week["reset"]), tz=UTC))


def load_rates(state: Path) -> dict:
    """{"providers": {provider: {usd_per_pct, used_pct, api_usd, window_opened, at, error}},
    "files": {path: read offset}}. A broken file starts over."""
    try:
        rates = json.loads((state / RATES_FILE).read_text(encoding="utf-8"))
    except (OSError, ValueError):
        rates = {}
    if not isinstance(rates, dict):
        rates = {}
    for key in ("providers", "files"):
        if not isinstance(rates.get(key), dict):
            rates[key] = {}
    return rates


def save_rates(state: Path, rates: Mapping[str, object]) -> None:
    state.mkdir(parents=True, exist_ok=True)
    path = state / RATES_FILE
    tmp = path.with_name(f"{RATES_FILE}.{os.getpid()}.tmp")
    tmp.write_text(json.dumps(rates) + "\n", encoding="utf-8")
    tmp.replace(path)


def rate_of(rates: Mapping[str, object], provider: str) -> float | None:
    entry = (rates.get("providers") or {}).get(provider)  # type: ignore[union-attr]
    rate = entry.get("usd_per_pct") if isinstance(entry, dict) else None
    return float(rate) if isinstance(rate, (int, float)) and rate > 0 else None


def is_stale(rates: Mapping[str, object], provider: str, now: datetime) -> bool:
    entry = (rates.get("providers") or {}).get(provider)  # type: ignore[union-attr]
    at = entry.get("at") if isinstance(entry, dict) else None
    try:
        when = datetime.fromisoformat(at) if isinstance(at, str) else None
    except ValueError:
        when = None
    if when is None:
        return True
    if when.tzinfo is None:
        when = when.replace(tzinfo=UTC)
    return (now - when).total_seconds() >= RATE_MAX_AGE_SECONDS


def round_pct(pct: float) -> float:
    """Round up to PCT_STEP, at least one step."""
    stepped = max(math.ceil(pct / PCT_STEP - 1e-9), 1) * PCT_STEP
    return float(int(stepped)) if stepped.is_integer() else stepped


def fmt_pct(pct: float) -> str:
    text = f"{pct:.1f}" if pct >= 1 else f"{pct:.2f}"
    return text.rstrip("0").rstrip(".") + "%" if "." in text else f"{text}%"


def fmt_usd(usd: float) -> str:
    return f"${usd:.2f}"


@dataclass(frozen=True, slots=True)
class Plan:
    """A provider plan with its monthly price and its calibrated weekly rate."""

    provider: str
    usd_month: float
    usd_per_pct: float
    week_used_pct: float | None = None

    def pct(self, api_usd: float) -> float:
        """The percent of the week an API-priced spend is."""
        return api_usd / self.usd_per_pct

    def api_usd(self, pct: float) -> float:
        return pct * self.usd_per_pct

    def plan_usd(self, pct: float) -> float:
        """The part of the monthly price a percent of the week is worth."""
        return pct / 100 * self.usd_month / WEEKS_PER_MONTH

    def share(self, pct: float) -> str:
        """`7% of the week ($3.23)`."""
        return f"{fmt_pct(pct)} of the week ({fmt_usd(self.plan_usd(pct))})"

    @property
    def title(self) -> str:
        used = (f", week {fmt_pct(self.week_used_pct)} used"
                if self.week_used_pct is not None else "")
        return f"{label(self.provider)} plan ${self.usd_month:g}/mo{used}"


def plan_for(provider: str, plans: Mapping[str, float], rates: Mapping[str, object]
             ) -> Plan | str:
    """The plan of a provider, or the reason it cannot be shown in plan terms."""
    if provider not in PROVIDERS:
        return f"no subscription plan is known for the provider {provider or 'of this model'}"
    if provider not in plans:
        return (f"no monthly price for the {label(provider)} plan: ask the user once, then run "
                f"budget.py plans --set {provider}=<usd per month>")
    rate = rate_of(rates, provider)
    entry = (rates.get("providers") or {}).get(provider) or {}  # type: ignore[union-attr]
    if rate is None:
        error = entry.get("error") if isinstance(entry, dict) else None
        return (f"no weekly rate for the {label(provider)} plan yet"
                + (f": {error}" if error else ": run budget.py calibrate"))
    used = entry.get("used_pct") if isinstance(entry, dict) else None
    return Plan(provider=provider, usd_month=plans[provider], usd_per_pct=rate,
                week_used_pct=float(used) if isinstance(used, (int, float)) else None)
