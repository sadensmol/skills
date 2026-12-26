#!/usr/bin/env python3
"""How the pair reviewers of a workspace performed in a retro window.

    python3 -I pair-scores.py --base <workspace base dir> --since <ISO local time>
                              [--opencode-log <file>] [--opencode-db <file>] [--json]

Reads two sources of `pair.py scorecard` cards:

- the archive `<base>/.workspace/pair-scorecards.jsonl`: one card per pair that ended
  (`pair.py end` at cleanup), kept when it ended inside the window;
- the live pairs: each `.pair/config.json` up to three folders below `--base`, scored now
  with the `pair.py` that the pair records, kept when its last message is inside the window.

Each card gets flags (see `references/pair-review.md`). It also counts the OpenCode server
restarts in the window from the OpenCode log (`--opencode-log`, else the `log` folder of
`opencode debug paths`): each `Background service is unresponsive` line is one restart that a
client forced. The log is shared by every workspace of the machine, so each restart is given to
the folder of the CLI run that forced it (the `directory=` of its request, or the folder of the
session it named, from the OpenCode database): only restarts inside `--base` count, and the rest
are reported as `elsewhere` or `unattributed`. The output holds no message text: names, counts
and file paths only.
"""

from __future__ import annotations

import argparse
import json
import re
import sqlite3
import subprocess
import sys
from datetime import datetime, timezone
from pathlib import Path
from urllib.parse import unquote

ARCHIVE = Path(".workspace") / "pair-scorecards.jsonl"
UNRESPONSIVE = "Background service is unresponsive"
RUN = re.compile(r"\brun=(\w+)")
DIRECTORY = re.compile(r"directory=([^&\"\\\]\s]+)")
SESSION = re.compile(r"/session/(ses_\w+)")
# a reviewer that saw this many landed files and found nothing deserves a second look
QUIET_LANDED = 5


def flags(card: dict) -> list[str]:
    """The reasons to look at one pair closer; an empty list is a healthy reviewer."""
    impl = card.get("stage") == "impl"
    landed = card.get("landed_files", 0)
    ledger = card.get("ledger", {})
    found = ledger.get("findings", {})
    out = []
    if impl and landed and not ledger.get("entries"):
        out.append("silent")
    if card.get("unreviewed"):
        out.append("unreviewed")
    if impl and not card.get("premortem"):
        out.append("no-premortem")
    if landed >= QUIET_LANDED and not card.get("stops") and not sum(found.values()):
        out.append("no-critique")
    if found.get("P2", 0) > 2 * max(landed, 1):
        out.append("noisy")
    if card.get("reviewer_restarts", 0) >= 2:
        out.append("restarts")
    return out


def archived(base: Path, since: str) -> list[dict]:
    path = base / ARCHIVE
    if not path.is_file():
        return []
    cards = []
    for line in path.read_text(encoding="utf-8").splitlines():
        try:
            card = json.loads(line)
        except ValueError:
            continue
        if isinstance(card, dict) and str(card.get("ended", "")) >= since:
            cards.append(card)
    return cards


def live(base: Path, since: str) -> list[dict]:
    cards = []
    for depth in ("*/.pair/config.json", "*/*/.pair/config.json", "*/*/*/.pair/config.json"):
        for config in sorted(base.glob(depth)):
            try:
                pair_py = json.loads(config.read_text(encoding="utf-8")).get("pair_py", "")
            except (OSError, ValueError):
                continue
            if not pair_py or not Path(pair_py).is_file():
                continue
            out = subprocess.run([sys.executable, "-I", pair_py, "scorecard", "--base",
                                  str(config.parent.parent)],
                                 capture_output=True, text=True, timeout=60, check=False)
            if out.returncode != 0:
                continue
            card = json.loads(out.stdout)
            if str(card.get("last") or "") >= since:
                cards.append({"ended": None, **card})
    return cards


def opencode_path(key: str) -> Path | None:
    try:
        out = subprocess.run(["opencode", "debug", "paths"], capture_output=True, text=True,
                             timeout=20, check=False).stdout
    except (OSError, subprocess.TimeoutExpired):
        return None
    for line in out.splitlines():
        parts = line.split(None, 1)
        if len(parts) == 2 and parts[0] == key:
            return Path(parts[1].strip())
    return None


def opencode_log() -> Path | None:
    folder = opencode_path("log")
    return folder / "opencode.log" if folder else None


def session_folders(db: Path | None) -> dict[str, str]:
    """Session id -> folder, read-only from the OpenCode database (both session tables)."""
    if db is None or not db.is_file():
        return {}
    found: dict[str, str] = {}
    try:
        con = sqlite3.connect(f"file:{db}?mode=ro", uri=True)
        for table in ("session", "session_v2"):
            try:
                found.update(dict(con.execute(f"select id, directory from {table}")))
            except sqlite3.Error:
                continue
        con.close()
    except sqlite3.Error:
        return {}
    return found


def inside(folder: str, base: Path) -> bool:
    folders = {folder.rstrip("/"), str(Path(folder).resolve())}
    return any(f == str(b) or f.startswith(str(b) + "/") for f in folders for b in {base, base.resolve()})


def server_restarts(log: Path | None, since: str, base: Path, db: Path | None = None) -> dict | None:
    """Forced OpenCode server restarts since `since` (local time) by where they came from, or
    None without a log: `here` (a folder inside `base`), `elsewhere`, `unattributed`."""
    if log is None or not log.is_file():
        return None
    start = datetime.fromisoformat(since).astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%S")
    folders = session_folders(db)
    request: dict[str, str] = {}
    counts = {"here": 0, "elsewhere": 0, "unattributed": 0}
    with open(log, encoding="utf-8", errors="replace") as lines:
        for line in lines:
            run = RUN.search(line)
            if "cli starting" in line and run:
                request[run.group(1)] = line
                continue
            if UNRESPONSIVE not in line or line[len("timestamp="):len("timestamp=") + 19] < start:
                continue
            args = request.get(run.group(1), "") if run else ""
            directory = DIRECTORY.search(args)
            session = SESSION.search(args)
            folder = unquote(directory.group(1)) if directory else folders.get(session.group(1), "") if session else ""
            counts["unattributed" if not folder else "here" if inside(folder, base) else "elsewhere"] += 1
    return counts


def table(cards: list[dict], restarts: dict | None) -> str:
    rows = ["| Task | Stage | Landed | Ledger | P0/P1/P2 | STOPs | COUNTERs | Merges taken | "
            "Unreviewed | Pre-mortem | Flags |",
            "|---|---|---|---|---|---|---|---|---|---|---|"]
    for card in cards:
        found = card.get("ledger", {}).get("findings", {})
        rows.append(" | ".join([
            f"| {card.get('task')}", str(card.get("stage")), str(card.get("landed_files", 0)),
            str(card.get("ledger", {}).get("entries", 0)),
            "/".join(str(found.get(p, 0)) for p in ("P0", "P1", "P2")),
            str(card.get("stops", 0)), str(card.get("counters", 0)),
            str(card.get("reviewer_merges_taken", 0)), str(len(card.get("unreviewed", []))),
            "yes" if card.get("premortem") else "no", ", ".join(flags(card)) or "—"]) + " |")
    health = ("no OpenCode log" if restarts is None else
              f"{restarts['here']} forced OpenCode server restarts from this workspace "
              f"({restarts['elsewhere']} from other folders, {restarts['unattributed']} unattributed)")
    return "\n".join([*rows, "", f"Pairs: {len(cards)}. {health}."])


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--base", required=True, help="the workspace base directory")
    parser.add_argument("--since", required=True, help="window start, local ISO time")
    parser.add_argument("--opencode-log", help="the OpenCode log file (default: found)")
    parser.add_argument("--opencode-db", help="the OpenCode database, to place a restart by its session (default: found)")
    parser.add_argument("--json", action="store_true")
    args = parser.parse_args()
    base = Path(args.base).resolve()
    since = datetime.fromisoformat(args.since).strftime("%Y-%m-%dT%H:%M:%S")
    cards = archived(base, since) + live(base, since)
    log = Path(args.opencode_log) if args.opencode_log else opencode_log()
    db = Path(args.opencode_db) if args.opencode_db else opencode_path("db")
    restarts = server_restarts(log, args.since, base, db)
    if args.json:
        print(json.dumps({"pairs": [{**c, "flags": flags(c)} for c in cards],
                          "opencode_server_restarts": restarts and restarts["here"],
                          "opencode_server_restarts_by_origin": restarts}, indent=2))
    else:
        print(table(cards, restarts))
    return 0


if __name__ == "__main__":
    sys.exit(main())
