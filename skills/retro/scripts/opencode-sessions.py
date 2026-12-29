#!/usr/bin/env python3
"""Read OpenCode sessions for a retro straight from the OpenCode database, read-only.

    python3 -I opencode-sessions.py --base <workspace base dir> --since <ISO time> [--db <file>]
    python3 -I opencode-sessions.py --dump <session id> --since <ISO time> [--db <file>]

Never use `opencode session export` for a retro: it starts the OpenCode background service when
none runs, and that service resumes old sessions (it re-prompts a dormant session with "The server
restarted while you were working" and touches its `time_updated`).

- The list mode prints one tab-separated line per root session (no parent) whose directory is
  `--base` or inside it and that has a message in the window: id, directory, first and last
  message time (UTC), message count, title.
- The dump mode prints the session's messages in order as JSON lines: `time` (UTC), `kind`
  (`user`, `assistant`, `tool`, `tool_error`, `compaction`, `idle_error`, `synthetic`) and `text`.
  Tool lines carry the tool name and a short input. Text is the session's own content: the caller
  sanitizes it before it goes into a review set.

`--db` defaults to the `db` path of `opencode debug paths`. OpenCode 2 keeps messages in
`session_message` and their parts in `session_part`; an older database (`message`, `part`) is
read the same way when the new tables are missing.
"""
from __future__ import annotations

import argparse
import json
import sqlite3
import subprocess
import sys
from datetime import datetime, timezone
from pathlib import Path


def default_db() -> Path | None:
    try:
        out = subprocess.run(["opencode", "debug", "paths"], capture_output=True, text=True,
                             timeout=20, check=False).stdout
    except (OSError, subprocess.TimeoutExpired):
        return None
    for line in out.splitlines():
        parts = line.split(None, 1)
        if len(parts) == 2 and parts[0] == "db":
            return Path(parts[1].strip())
    return None


def utc(ms: int | None) -> str:
    return datetime.fromtimestamp(ms / 1000, timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ") if ms else "?"


def tables(con) -> set[str]:
    return {r[0] for r in con.execute("select name from sqlite_master where type='table'")}


def inside(folder: str, bases: set[str]) -> bool:
    return any(folder == b or folder.startswith(b + "/") for b in bases)


def listing(con, base: Path, since_ms: int) -> list[str]:
    have = tables(con)
    msg = "session_message" if "session_message" in have else "message"
    sess = "session_v2" if "session_v2" in have else "session"
    bases = {str(base), str(base.resolve())}
    rows = con.execute(
        f"select s.id, s.directory, s.title, min(m.time_created), max(m.time_created), count(*) "
        f"from {sess} s join {msg} m on m.session_id = s.id "
        f"where s.parent_id is null and m.time_created >= ? group by s.id order by 4", (since_ms,))
    return [f"{sid}\t{d}\t{utc(a)}\t{utc(b)}\t{n}\t{t}" for sid, d, t, a, b, n in rows
            if d and inside(d.rstrip("/"), bases)]


def short(value, limit: int) -> str:
    text = value if isinstance(value, str) else json.dumps(value, ensure_ascii=False)
    return text if len(text) <= limit else text[:limit] + f"…[+{len(text) - limit}]"


def dump(con, session: str, since_ms: int):
    if "session_message" not in tables(con):
        raise SystemExit("this database has no session_message table (OpenCode 1): no dump mode")
    parts: dict[str, list] = {}
    for mid, ptype, data in con.execute(
            "select message_id, type, data from session_part where session_id = ? order by message_id, ordinal",
            (session,)):
        parts.setdefault(mid, []).append((ptype, json.loads(data or "{}")))
    for mid, mtype, created, data in con.execute(
            "select id, type, time_created, data from session_message where session_id = ? "
            "and time_created >= ? order by seq", (session, since_ms)):
        d, t = json.loads(data or "{}"), utc(created)
        if mtype == "user":
            yield {"time": t, "kind": "user", "text": d.get("text", "")}
        elif mtype == "synthetic":
            yield {"time": t, "kind": "synthetic", "text": short(d.get("text", ""), 300)}
        elif mtype == "compaction":
            yield {"time": t, "kind": "compaction", "text": str(d.get("reason", ""))}
        elif mtype == "idle" and d.get("error"):
            yield {"time": t, "kind": "idle_error", "text": short(d["error"], 300)}
        elif mtype == "assistant":
            if d.get("error"):
                yield {"time": t, "kind": "tool_error", "text": short(d["error"], 300)}
            for ptype, p in parts.get(mid, []):
                if ptype == "text" and p.get("text", "").strip():
                    yield {"time": t, "kind": "assistant", "text": p["text"]}
                elif ptype == "tool":
                    state = p.get("state") or {}
                    inp = state.get("input") or {}
                    what = inp.get("command") or inp.get("filePath") or inp.get("id") or inp
                    yield {"time": t, "kind": "tool", "text": f"{p.get('name')}: {short(what, 200)}"}
                    if state.get("status") == "error":
                        yield {"time": t, "kind": "tool_error", "text": short(state.get("error") or state.get("content"), 400)}


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--base")
    ap.add_argument("--since", required=True, help="window start, ISO time")
    ap.add_argument("--dump", metavar="SESSION")
    ap.add_argument("--db")
    args = ap.parse_args()
    db = Path(args.db) if args.db else default_db()
    if db is None or not db.is_file():
        print("no OpenCode database found", file=sys.stderr)
        return 1
    since = datetime.fromisoformat(args.since)
    since_ms = int((since if since.tzinfo else since.astimezone()).timestamp() * 1000)
    con = sqlite3.connect(f"file:{db}?mode=ro", uri=True)
    if args.dump:
        for line in dump(con, args.dump, since_ms):
            print(json.dumps(line, ensure_ascii=False))
    elif args.base:
        rows = listing(con, Path(args.base), since_ms)
        print("\n".join(rows) if rows else f"0 root sessions under {args.base} with a message since {args.since}")
    else:
        ap.error("give --base (list) or --dump <session>")
    return 0


if __name__ == "__main__":
    sys.exit(main())
