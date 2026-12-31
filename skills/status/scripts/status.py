#!/usr/bin/env python3
"""Plan usage of every agent provider: the percent left and the reset time per limit window.

Providers and their sources:
  Claude Code   the rate limits the Claude Code status line saw last
                (the repository's harness/claude-code/statusline.sh writes them to
                ${CLAUDE_CONFIG_DIR:-$HOME/.claude}/rate-limits.json); the line says how old they are
  OpenAI        the ChatGPT plan usage of the OpenAI sign-in that OpenCode stores
                (${XDG_DATA_HOME:-$HOME/.local/share}/opencode/opencode.db, read-only)
  Google (agy)  `agy usage --json`, the Gemini buckets (the models an agy reviewer runs)

No secret is ever printed: the OpenAI sign-in only goes into the request header.

Usage:
  python3 -I status.py            one line per provider
  python3 -I status.py --json     {"claude": {...}, "openai": {...}, "google": {...}}

A line: `<provider>: 5h <n>% left, resets <time> · week <n>% left, resets <time>`, or
`<provider>: unavailable (<reason>)`. Times are local; a reset more than a day away shows its weekday.
"""
import argparse
import json
import os
import shutil
import sqlite3
import subprocess
import sys
import time
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timezone

CHATGPT_USAGE_URL = "https://chatgpt.com/backend-api/wham/usage"
TIMEOUT = 15
NAMES = {"claude": "Claude Code", "openai": "OpenAI (OpenCode)", "google": "Google (agy)"}


class Unavailable(Exception):
    pass


def window(name, left, reset):
    """left: percent left (0-100) or None; reset: epoch seconds or None. `used` keeps the
    unrounded percent used, for the task budget's weekly rate."""
    return {"window": name, "left": None if left is None else max(0, min(100, round(left))),
            "used": None if left is None else max(0.0, min(100.0, 100 - float(left))), "reset": reset}


def claude():
    path = os.path.join(os.environ.get("CLAUDE_CONFIG_DIR") or os.path.expanduser("~/.claude"), "rate-limits.json")
    try:
        with open(path) as fh:
            d = json.load(fh)
    except FileNotFoundError:
        raise Unavailable("no rate limits seen yet: a Claude Code session on a plan login writes them")
    except (OSError, ValueError) as e:
        raise Unavailable(f"cannot read {os.path.basename(path)}: {e}")
    out = []
    for key, name in (("five_hour", "5h"), ("seven_day", "week")):
        w = d.get(key)
        if isinstance(w, dict) and w.get("used_percentage") is not None:
            out.append(window(name, 100 - float(w["used_percentage"]), w.get("resets_at")))
    if not out:
        raise Unavailable("the last Claude Code status line had no plan limits (an API-key session)")
    return {"windows": out, "as_of": d.get("updated")}


def openai():
    data = os.environ.get("XDG_DATA_HOME") or os.path.expanduser("~/.local/share")
    db = os.path.join(data, "opencode", "opencode.db")
    if not os.path.exists(db):
        raise Unavailable("no OpenCode store: sign in to OpenAI in OpenCode")
    try:
        con = sqlite3.connect(f"file:{db}?mode=ro", uri=True, timeout=1)
        row = con.execute(
            "SELECT value FROM credential WHERE integration_id = ? ORDER BY active DESC, time_updated DESC LIMIT 1",
            ("openai",),
        ).fetchone()
        con.close()
    except sqlite3.Error as e:
        raise Unavailable(f"cannot read the OpenCode store: {e}")
    if not row:
        raise Unavailable("no OpenAI sign-in in OpenCode")
    try:
        login = json.loads(row[0])
    except ValueError:
        raise Unavailable("cannot parse the OpenAI sign-in of OpenCode")
    if login.get("type") != "oauth" or not login.get("access"):
        raise Unavailable("the OpenAI login of OpenCode is no ChatGPT sign-in")
    if login.get("expires") and login["expires"] / 1000 < time.time():
        raise Unavailable("the OpenAI sign-in of OpenCode has expired: start OpenCode to refresh it")
    req = urllib.request.Request(CHATGPT_USAGE_URL, headers={
        "Authorization": "Bearer " + login["access"],
        "ChatGPT-Account-Id": (login.get("metadata") or {}).get("accountID", ""),
        "User-Agent": "opencode",
    })
    try:
        with urllib.request.urlopen(req, timeout=TIMEOUT) as resp:
            usage = json.load(resp)
    except Exception as e:  # noqa: BLE001 - any network or HTTP failure means unavailable
        raise Unavailable(f"cannot read the ChatGPT usage: {getattr(e, 'code', '') or type(e).__name__}")
    out = []
    limits = usage.get("rate_limit") or {}
    for key, default in (("primary_window", "5h"), ("secondary_window", "week")):
        w = limits.get(key)
        if not isinstance(w, dict) or w.get("used_percent") is None:
            continue
        secs = w.get("limit_window_seconds") or 0
        name = default if not secs else ("5h" if secs <= 6 * 3600 else "week" if secs >= 6 * 86400 else f"{round(secs / 3600)}h")
        out.append(window(name, 100 - float(w["used_percent"]), w.get("reset_at")))
    if not out:
        raise Unavailable("the ChatGPT usage names no limit window")
    return {"windows": out}


def google():
    agy = os.environ.get("AGY") or shutil.which("agy") or os.path.expanduser("~/.local/bin/agy")
    if not os.path.exists(agy):
        raise Unavailable("agy not found")
    try:
        r = subprocess.run([agy, "usage", "--json"], capture_output=True, text=True, timeout=TIMEOUT)
    except subprocess.TimeoutExpired:
        raise Unavailable("agy usage timed out")
    if r.returncode != 0:
        raise Unavailable(f"agy usage failed: {(r.stderr or r.stdout).strip().splitlines()[-1:] or r.returncode}")
    try:
        groups = json.loads(r.stdout)["command"]["data"]["groups"]
    except (ValueError, KeyError, TypeError):
        raise Unavailable("cannot parse agy usage")
    out = []
    third_party = []
    for g in groups:
        for b in g.get("buckets") or []:
            bid = str(b.get("id", "")).lower()
            if not bid.startswith(("gemini-", "3p-")):
                continue
            reset = None
            if b.get("reset_time"):
                reset = datetime.fromisoformat(b["reset_time"].replace("Z", "+00:00")).timestamp()
            entry = window("week" if b.get("window") == "weekly" else b.get("window", "?"),
                           100 * float(b.get("remaining_fraction", 0)), reset)
            if bid.startswith("gemini-"):
                out.append(entry)
            else:
                third_party.append(entry)
    if not out:
        raise Unavailable("agy usage has no Gemini quota")
    out.sort(key=lambda w: w["window"] != "5h")
    third_party.sort(key=lambda w: w["window"] != "5h")
    res = {"windows": out}
    if third_party:
        res["buckets"] = {"gemini": out, "3p": third_party}
    return res


def clock(epoch):
    t = datetime.fromtimestamp(float(epoch), tz=timezone.utc).astimezone()
    return t.strftime("%H:%M") if float(epoch) - time.time() < 86400 else t.strftime("%a %H:%M")


def line(key, res):
    name = NAMES[key]
    if "error" in res:
        return f"{name}: unavailable ({res['error']})"
    parts = []
    for w in res["windows"]:
        p = f"{w['window']} {w['left']}% left"
        if w["reset"]:
            p += f", resets {clock(w['reset'])}"
        parts.append(p)
    text = f"{name}: " + " · ".join(parts)
    if res.get("as_of"):
        age = int((time.time() - float(res["as_of"])) // 60)
        text += f" (seen {age} min ago)" if age >= 1 else ""
    return text


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--json", action="store_true", help="print JSON instead of lines")
    a = ap.parse_args()
    readers = {"claude": claude, "openai": openai, "google": google}
    results = {}
    with ThreadPoolExecutor(len(readers)) as pool:
        futures = {k: pool.submit(f) for k, f in readers.items()}
        for k, fut in futures.items():
            try:
                results[k] = fut.result()
            except Unavailable as e:
                results[k] = {"error": str(e)}
            except Exception as e:  # noqa: BLE001 - one broken provider never hides the others
                results[k] = {"error": f"{type(e).__name__}: {e}"}
    if a.json:
        print(json.dumps(results, indent=1))
    else:
        for k in readers:
            print(line(k, results[k]))
    return 0


if __name__ == "__main__":
    sys.exit(main())
