#!/usr/bin/env python3
"""Generate or verify harness/opencode/provider-models.json from harness/model-policy.json."""

from __future__ import annotations

import argparse
import json
import sys
from collections.abc import Mapping
from pathlib import Path

REPO = Path(__file__).resolve().parents[1]
POLICY_FILE = REPO / "harness" / "model-policy.json"
PROVIDER_MODELS_FILE = REPO / "harness" / "opencode" / "provider-models.json"


class SyncError(Exception):
    """Raised when policy provider entries are invalid or out of sync."""


def build_provider_models(policy: Mapping[str, object]) -> dict[str, object]:
    providers = policy.get("opencode_providers")
    if not isinstance(providers, dict) or not providers:
        raise SyncError("opencode_providers must be a non-empty object")
    out: dict[str, object] = {}
    for name, entry in providers.items():
        if not isinstance(entry, dict):
            raise SyncError(f"provider {name!r} must be an object")
        provider_id = entry.get("providerID")
        if not isinstance(provider_id, str) or not provider_id:
            raise SyncError(f"provider {name!r} is missing providerID")
        inherit = bool(entry.get("inherit", False))
        if inherit and name != "openai":
            raise SyncError(f"provider {name!r} cannot set inherit=true (only openai may inherit)")
        if inherit:
            out[name] = {"providerID": provider_id, "inherit": True}
            continue
        prefix = f"{provider_id}/"
        for field in ("model", "small_model"):
            spec = entry.get(field)
            if not isinstance(spec, str) or not spec.startswith(prefix):
                raise SyncError(f"provider {name!r}.{field} must start with {prefix!r}")
        agents = entry.get("agents")
        if not isinstance(agents, dict) or not agents:
            raise SyncError(f"provider {name!r}.agents must be a non-empty object")
        for agent_name, spec in agents.items():
            if not isinstance(spec, str) or not spec.startswith(prefix):
                raise SyncError(f"provider {name!r}.agents.{agent_name} must start with {prefix!r}")
        out[name] = {
            "providerID": provider_id,
            "model": entry["model"],
            "small_model": entry["small_model"],
            "agents": dict(agents),
        }
    return out


def render_provider_models(policy: Mapping[str, object]) -> str:
    return json.dumps(build_provider_models(policy), indent=2)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="Generate or verify harness/opencode/provider-models.json from harness/model-policy.json."
    )
    parser.add_argument("--policy", type=Path, default=POLICY_FILE)
    parser.add_argument("--target", type=Path, default=PROVIDER_MODELS_FILE)
    group = parser.add_mutually_exclusive_group(required=True)
    group.add_argument("--check", action="store_true", help="Exit 0 if target matches generated output.")
    group.add_argument("--write", action="store_true", help="Write generated output to target.")
    args = parser.parse_args(argv)

    try:
        policy = json.loads(args.policy.read_text(encoding="utf-8"))
        rendered = render_provider_models(policy)
    except (OSError, ValueError, SyncError) as exc:
        print(f"model_policy_sync: {exc}", file=sys.stderr)
        return 1

    if args.write:
        tmp = args.target.with_suffix(".json.tmp")
        tmp.write_text(rendered, encoding="utf-8")
        tmp.replace(args.target)
        print(f"WROTE {args.target}")
        return 0

    try:
        current = args.target.read_text(encoding="utf-8")
    except OSError as exc:
        print(f"model_policy_sync: cannot read {args.target}: {exc}", file=sys.stderr)
        return 1

    if current.rstrip("\n") != rendered.rstrip("\n"):
        print(
            f"model_policy_sync: {args.target} is out of sync with {args.policy}; "
            "run harness/model_policy_sync.py --write",
            file=sys.stderr,
        )
        return 1
    print(f"OK {args.target}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
