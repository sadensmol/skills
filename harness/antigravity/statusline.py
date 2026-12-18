#!/usr/bin/env python3
"""Antigravity (`agy`) status line: task mode, model, context fill, effort,
5-hour and weekly quota limits with reset times, and remote device stats.

On Linux or over SSH it appends CPU, GPU, memory, and working-folder disk use.
Set AGY_STATUSLINE_DEVICE=1 or 0 to force the device stats on or off.
"""

from datetime import UTC, datetime, timedelta
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys

EFFORT_SUFFIX = re.compile(r"\s*\((?:low|medium|high|xhigh|extra|max)\)\s*$", re.IGNORECASE)
THIRD_PARTY_MODEL = re.compile(r"\b(?:claude|opus|sonnet|haiku|gpt)\b", re.IGNORECASE)
MODE_COLOR = {"Planning": "\033[35m", "Review": "\033[32m", "Main": "\033[34m"}


def level(percent: int) -> str:
    if percent >= 90:
        return f"\033[31m{percent}%\033[0m"
    if percent >= 70:
        return f"\033[33m{percent}%\033[0m"
    return f"{percent}%"


def read_json(path: Path) -> dict[str, object]:
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return {}
    return data if isinstance(data, dict) else {}


def worktree_base(cwd: str) -> Path | None:
    if "/.worktrees/" in cwd:
        root, rest = cwd.split("/.worktrees/", 1)
        branch = rest.split("/", 1)[0]
        if branch:
            return Path(root) / ".worktrees" / branch
    pair_base = os.environ.get("PAIR_BASE")
    return Path(pair_base) if pair_base else None


def resolve_role(base: Path, sid: str, cfg: dict[str, object]) -> str:
    env_role = os.environ.get("PAIR_ROLE", "")
    if env_role in ("writer", "reviewer"):
        return env_role
    if not sid:
        return ""
    sessions = cfg.get("claude_session")
    if isinstance(sessions, dict):
        for role, value in sessions.items():
            if value == sid and isinstance(role, str):
                return role
    for role in ("reviewer", "writer"):
        try:
            if (base / ".pair" / f"agy-{role}.session").read_text(encoding="utf-8").strip() == sid:
                return role
        except OSError:
            pass
    return ""


def task_mode(cwd: str, sid: str) -> str:
    base = worktree_base(cwd)
    if base is None:
        return "Main"
    cfg_path = base / ".pair" / "config.json"
    stage_path = base / ".task-stage"
    has_cfg = cfg_path.is_file()
    has_stage = stage_path.is_file()
    cfg = read_json(cfg_path) if has_cfg else {}
    role = resolve_role(base, sid, cfg)
    if role == "reviewer":
        return "Review"
    stage = ""
    if role or (has_cfg and not has_stage):
        raw = cfg.get("stage")
        stage = raw if isinstance(raw, str) else ""
    elif has_stage:
        raw = read_json(stage_path).get("stage")
        stage = raw if isinstance(raw, str) else ""
    if has_cfg or has_stage:
        return "Main" if stage == "impl" else "Planning"
    return "Main"


def format_reset(bucket: dict[str, object], fmt: str) -> str:
    raw_time = bucket.get("reset_time")
    if isinstance(raw_time, str) and raw_time:
        try:
            dt = datetime.fromisoformat(raw_time.replace("Z", "+00:00"))
            return dt.astimezone().strftime(fmt)
        except ValueError:
            pass
    raw_secs = bucket.get("reset_in_seconds")
    if isinstance(raw_secs, (int, float)) and not isinstance(raw_secs, bool) and raw_secs > 0:
        dt = datetime.now(tz=UTC) + timedelta(seconds=float(raw_secs))
        return dt.astimezone().strftime(fmt)
    return ""


def select_bucket(quota: dict[str, object], prefix: str, suffix: str) -> dict[str, object] | None:
    preferred = quota.get(f"{prefix}-{suffix}")
    if isinstance(preferred, dict):
        return preferred
    for key, value in quota.items():
        if key.endswith(f"-{suffix}") and isinstance(value, dict):
            return value
    return None


def quota_parts(quota: object, model_hint: str) -> list[str]:
    if not isinstance(quota, dict):
        return []
    prefix = "3p" if THIRD_PARTY_MODEL.search(model_hint) else "gemini"
    parts: list[str] = []
    for label, suffix, fmt in (("5h", "5h", "%H:%M"), ("wk", "weekly", "%a %H:%M")):
        bucket = select_bucket(quota, prefix, suffix)
        if bucket is None:
            continue
        frac = bucket.get("remaining_fraction")
        if not isinstance(frac, (int, float)) or isinstance(frac, bool):
            continue
        left = max(0, min(100, round(float(frac) * 100)))
        clock = format_reset(bucket, fmt)
        if clock:
            parts.append(f"{label} {left}% left \033[2m↻ {clock}\033[0m")
        else:
            parts.append(f"{label} {left}% left")
    return parts


def read_gpu_percent(root: Path, custom_root: bool) -> int | None:
    candidates = [
        root / "sys/devices/platform/gpu.0/load",
        root / "sys/devices/gpu.0/load",
    ]
    platform_dir = root / "sys/devices/platform"
    if platform_dir.is_dir():
        candidates.extend(sorted(platform_dir.glob("*.gpu/load")))
    for path in candidates:
        try:
            text = path.read_text(encoding="utf-8").strip()
            if text:
                return int(float(text)) // 10
        except (OSError, ValueError):
            continue
    if not custom_root and shutil.which("nvidia-smi"):
        try:
            res = subprocess.run(
                ["nvidia-smi", "--query-gpu=utilization.gpu", "--format=csv,noheader,nounits"],
                capture_output=True,
                text=True,
                timeout=1,
                check=False,
            )
            first = res.stdout.strip().splitlines()[0].strip() if res.stdout.strip() else ""
            if first.isdigit():
                return int(first)
        except (OSError, subprocess.SubprocessError):
            pass
    return None


def device_part(cwd: str) -> str:
    show = os.environ.get("AGY_STATUSLINE_DEVICE", "")
    if not show:
        show = "1" if (sys.platform.startswith("linux") or os.environ.get("SSH_CONNECTION")) else "0"
    if show != "1":
        return ""

    custom_root = os.environ.get("AGY_STATUSLINE_ROOT", "")
    root = Path(custom_root) if custom_root else Path("/")
    metrics: list[str] = []

    try:
        load_str = (root / "proc/loadavg").read_text(encoding="utf-8").split()[0]
        load = float(load_str)
    except (OSError, ValueError, IndexError):
        load = None
    cores = 0
    try:
        cpuinfo = (root / "proc/cpuinfo").read_text(encoding="utf-8")
        cores = sum(1 for line in cpuinfo.splitlines() if line.startswith("processor"))
    except OSError:
        pass
    if cores <= 0:
        cores = os.cpu_count() or 0
    if load is not None and cores > 0:
        metrics.append(f"cpu {level(int(load * 100 / cores + 0.5))}")

    gpu = read_gpu_percent(root, bool(custom_root))
    if gpu is not None:
        metrics.append(f"gpu {level(gpu)}")

    try:
        meminfo = (root / "proc/meminfo").read_text(encoding="utf-8")
        total = avail = None
        for line in meminfo.splitlines():
            if line.startswith("MemTotal:"):
                total = int(line.split()[1])
            elif line.startswith("MemAvailable:"):
                avail = int(line.split()[1])
        if total and total > 0 and avail is not None:
            metrics.append(f"mem {level((total - avail) * 100 // total)}")
    except (OSError, ValueError, IndexError):
        pass

    try:
        res = subprocess.run(["df", "-P", cwd or "/"], capture_output=True, text=True, timeout=1, check=False)
        lines = res.stdout.strip().splitlines()
        if len(lines) >= 2:
            cols = lines[1].split()
            if len(cols) >= 5 and cols[4].endswith("%") and cols[4][:-1].isdigit():
                metrics.append(f"disk {level(int(cols[4][:-1]))}")
    except (OSError, subprocess.SubprocessError):
        pass

    return " ".join(metrics)


def render(payload: dict[str, object]) -> str:
    sid = str(payload.get("conversation_id") or payload.get("session_id") or "")
    workspace = payload.get("workspace")
    ws_dir = workspace.get("current_dir") if isinstance(workspace, dict) else ""
    cwd = str(payload.get("cwd") or ws_dir or "")

    model_obj = payload.get("model")
    model_id = str(model_obj.get("id") or "") if isinstance(model_obj, dict) else ""
    model_name = str(model_obj.get("display_name") or model_id or "?") if isinstance(model_obj, dict) else "?"
    effort_obj = payload.get("effort")
    effort = ""
    if isinstance(model_obj, dict) and isinstance(model_obj.get("effort"), str):
        effort = str(model_obj["effort"])
    elif isinstance(effort_obj, dict) and isinstance(effort_obj.get("level"), str):
        effort = str(effort_obj["level"])
    if effort:
        model_name = EFFORT_SUFFIX.sub("", model_name)

    mode = task_mode(cwd, sid)
    segments = [f"{MODE_COLOR[mode]}{mode}\033[0m", model_name]

    ctx_obj = payload.get("context_window")
    used = ctx_obj.get("used_percentage") if isinstance(ctx_obj, dict) else None
    if isinstance(used, (int, float)) and not isinstance(used, bool):
        segments.append(f"{round(float(used))}%")

    if effort:
        segments.append(f"\033[2m{effort}\033[0m")

    cycle_mode = payload.get("cycle_mode")
    if isinstance(cycle_mode, str) and cycle_mode:
        segments.append(f"\033[2m{cycle_mode}\033[0m")

    sandbox = payload.get("sandbox")
    if isinstance(sandbox, dict) and sandbox.get("enabled") is True:
        segments.append("\033[2msandbox\033[0m")

    segments.extend(quota_parts(payload.get("quota"), f"{model_id} {model_name}"))

    device = device_part(cwd)
    if device:
        segments.append(device)

    return " · ".join(segments)


def main() -> int:
    try:
        raw = sys.stdin.read()
        data = json.loads(raw) if raw.strip() else {}
        if not isinstance(data, dict):
            data = {}
    except (ValueError, OSError):
        data = {}
    try:
        sys.stdout.write(render(data) + "\n")
    except Exception:
        pass
    return 0


if __name__ == "__main__":
    sys.exit(main())
