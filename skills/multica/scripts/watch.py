#!/usr/bin/env python3
"""Watch Multica issues through the CLI, and exit on the first change.

Usage:
  watch.py --state <file> [--interval 60] [--profile <p>] KEY [KEY ...]

Each poll reads, per issue: the status, the assignee, the runs, the comments and the pull
requests. The first poll with no state file only records the state. When a later poll differs
from the recorded state, the script prints one line per change, records the new state and
exits 0. After five failed polls in a row it prints `ERROR <message>` and exits 2.

Run it as a background shell: its exit is the event. Re-arm it after you report the change.
The state file keeps the last state, so a re-armed watch reports only what is new.
"""

import argparse
import json
import pathlib
import subprocess
import sys
import time

TERMINAL = {"done", "cancelled"}


def cli(profile, *args):
    cmd = ["multica", *args, "--output", "json"]
    if profile:
        cmd += ["--profile", profile]
    r = subprocess.run(cmd, capture_output=True, text=True, timeout=120)
    if r.returncode != 0:
        raise RuntimeError(f"{' '.join(args[:3])}: {(r.stderr or r.stdout).strip()[:300]}")
    return json.loads(r.stdout or "null")


def snapshot(profile, key):
    issue = cli(profile, "issue", "get", key)
    runs = cli(profile, "issue", "runs", key) or []
    if isinstance(runs, dict):
        runs = runs.get("runs", [])
    try:
        comments = cli(profile, "issue", "comment", "list", key, "--compact") or []
    except RuntimeError as e:  # an issue with no comments answers "not found"
        if "not found" not in str(e):
            raise
        comments = []
    prs = cli(profile, "issue", "pull-requests", key) or {}
    prs = prs.get("pull_requests", []) if isinstance(prs, dict) else prs
    return {
        "status": issue.get("status"),
        "assignee": f"{issue.get('assignee_type')}:{issue.get('assignee_id')}",
        "blocked_by": len(issue.get("blocked_by") or []),
        "runs": {r["id"]: {"status": r.get("status"), "error": r.get("error")} for r in runs},
        "comments": {c["id"]: {"author_type": c.get("author_type"),
                               "content": (c.get("content") or "")[:400]} for c in comments},
        "prs": {(p.get("url") or p.get("html_url") or str(p.get("id"))): p.get("state") for p in prs},
    }


def diff(key, old, new):
    out = []
    if old["status"] != new["status"]:
        out.append(f"{key} status: {old['status']} -> {new['status']}")
    if old["assignee"] != new["assignee"]:
        out.append(f"{key} assignee: {old['assignee']} -> {new['assignee']}")
    if old["blocked_by"] != new["blocked_by"]:
        out.append(f"{key} blocked_by: {old['blocked_by']} -> {new['blocked_by']}")
    for rid, r in new["runs"].items():
        o = old["runs"].get(rid)
        if o is None:
            out.append(f"{key} run {rid[:8]} new: {r['status']}")
        elif o["status"] != r["status"]:
            err = f" error: {r['error']}" if r.get("error") else ""
            out.append(f"{key} run {rid[:8]}: {o['status']} -> {r['status']}{err}")
    for cid, c in new["comments"].items():
        if cid not in old["comments"]:
            text = " ".join(c["content"].split())[:200]
            out.append(f"{key} comment {cid[:8]} by {c['author_type']}: {text}")
    for url, state in new["prs"].items():
        if old["prs"].get(url) != state:
            out.append(f"{key} PR {url}: {old['prs'].get(url)} -> {state}")
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--state", required=True)
    ap.add_argument("--interval", type=int, default=60)
    ap.add_argument("--profile", default=None)
    ap.add_argument("keys", nargs="+")
    a = ap.parse_args()
    state_file = pathlib.Path(a.state)
    old = json.loads(state_file.read_text()) if state_file.is_file() else None
    failures = 0
    while True:
        try:
            new = {k: snapshot(a.profile, k) for k in a.keys}
            failures = 0
        except Exception as e:  # the CLI, the network or a proxy failed
            failures += 1
            if failures >= 5:
                print(f"ERROR {e}", flush=True)
                sys.exit(2)
            time.sleep(a.interval)
            continue
        if old is None:
            state_file.write_text(json.dumps(new, indent=1))
            old = new
        else:
            lines = [l for k in a.keys if k in old for l in diff(k, old[k], new[k])]
            lines += [f"{k} watched now: status {new[k]['status']}" for k in a.keys if k not in old]
            if lines:
                state_file.write_text(json.dumps(new, indent=1))
                print("\n".join(lines), flush=True)
                if all(new[k]["status"] in TERMINAL for k in a.keys):
                    print("ALL-CLOSED", flush=True)
                sys.exit(0)
        time.sleep(a.interval)


if __name__ == "__main__":
    main()
