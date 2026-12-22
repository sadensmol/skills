#!/usr/bin/env python3
"""The cost of autopilot runs from the harness records, and the prompt-cache state of a role worker.

Commands:
  warm   whether a worker's prompt cache is still warm: `<warm|cold> <id> idle <n>s window <m>s`
  runs   the spend of each role, idle re-writes, workers, fix rounds, review rejections and arm, per run
  ab     the two pilot arms side by side, with the verdict
  cache  the cache hit share of the first call after an idle gap, per harness, model and gap length

Records: Claude Code transcripts, the OpenCode store and Antigravity transcripts. Prices:
harness/model-prices.json. Warm windows: harness/prompt-cache.json.
"""

from __future__ import annotations

import argparse
import json
import sys
from collections.abc import Sequence

HARNESSES = ("claude-code", "opencode", "antigravity")


def parser() -> argparse.ArgumentParser:
    root = argparse.ArgumentParser(prog="run_cost.py", description=__doc__,
                                   formatter_class=argparse.RawDescriptionHelpFormatter)
    commands = root.add_subparsers(dest="command", required=True)

    warm = commands.add_parser("warm", help="whether a worker's prompt cache is still warm")
    warm.add_argument("--harness", required=True, choices=HARNESSES)
    warm.add_argument("--worker", required=True)
    warm.add_argument("--now", help="the current time, ISO 8601 (default: now)")

    for name, text in (("runs", "the cost report of each run"),
                       ("ab", "the A/B comparison of the pilot arms")):
        command = commands.add_parser(name, help=text)
        command.add_argument("bases", nargs="+", metavar="RUN_BASE")
        command.add_argument("--json", action="store_true")

    cache = commands.add_parser("cache", help="the cache hit share by idle gap")
    cache.add_argument("bases", nargs="+", metavar="RUN_BASE")
    return root


def cmd_warm(harness: str, worker: str, now: str | None) -> int:
    return 0


def cmd_runs(bases: Sequence[str], as_json: bool) -> int:
    if as_json:
        print(json.dumps([]))
    return 0


def cmd_ab(bases: Sequence[str], as_json: bool) -> int:
    if as_json:
        print(json.dumps({}))
    return 0


def cmd_cache(bases: Sequence[str]) -> int:
    return 0


def main(argv: Sequence[str] | None = None) -> int:
    args = parser().parse_args(argv)
    if args.command == "warm":
        return cmd_warm(args.harness, args.worker, args.now)
    if args.command == "runs":
        return cmd_runs(args.bases, args.json)
    if args.command == "ab":
        return cmd_ab(args.bases, args.json)
    return cmd_cache(args.bases)


if __name__ == "__main__":
    sys.exit(main())
