#!/usr/bin/env python3
"""Measure what skills and hooks cost in the Claude Code sessions of a retro window.

    python3 -I skill-cost.py --base <workspace base dir> --since <ISO time> [--until <ISO time>]
                            [--projects <dir>] [--json]

Reads the Claude Code transcripts (`~/.claude/projects/*/*.jsonl`, or `--projects`) whose
records have a `cwd` inside `--base`, and counts, over the records inside the window:

- skills: each skill body the harness loaded (a `Base directory for this skill:` message):
  loads, chars per load, total chars;
- skill references: each Read of a file under a skill folder (`…/skills/<skill>/…`);
- hooks: each UserPromptSubmit hook output: count, average and total chars, and how many
  were too large and reached the model only as a 2 KB preview (`<persisted-output>`);
- failed tool calls: each tool result marked as an error, by tool, and by the skill loaded
  last before it in that session (a hint for the reviewer, not proof of the cause).

Chars / 4 is a fair token estimate. The output holds no transcript text: names, counts and
sizes only. OpenCode and Antigravity sessions are not read here; the Productivity reviewer
measures them from the review set.
"""

import argparse
import json
import re
from collections import defaultdict
from datetime import datetime, timezone
from pathlib import Path

SKILL_BODY = re.compile(r"^Base directory for this skill: (\S+)")
SKILL_FILE = re.compile(r"/skills/([^/]+)/(references/.+|[^/]+\.md)$")


def ts(value: str | None) -> datetime | None:
    if not value:
        return None
    try:
        t = datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError:
        return None
    return t if t.tzinfo else t.astimezone()


def inside(path: str | None, base: str) -> bool:
    return bool(path) and (path == base or path.startswith(base.rstrip("/") + "/"))


def texts(content) -> list[str]:
    if isinstance(content, str):
        return [content]
    out = []
    for c in content or []:
        if isinstance(c, dict) and c.get("type") == "text":
            out.append(c.get("text") or "")
    return out


def skill_of(path: str) -> str:
    name = Path(path.rstrip("/")).name
    return name or path


def scan(files, base, since, until):
    skills = defaultdict(lambda: {"loads": 0, "chars": 0})
    refs = defaultdict(lambda: {"reads": 0})
    hooks = {"count": 0, "chars": 0, "previewed": 0}
    errors_by_tool = defaultdict(int)
    errors_by_skill = defaultdict(int)
    sessions = set()
    for f in files:
        tool_names, last_skill, in_scope = {}, None, False
        try:
            lines = f.open(encoding="utf-8", errors="replace")
        except OSError:
            continue
        with lines:
            for raw in lines:
                try:
                    rec = json.loads(raw)
                except ValueError:
                    continue
                if inside(rec.get("cwd"), base):
                    in_scope = True
                if not in_scope:
                    continue
                t = ts(rec.get("timestamp"))
                if t is None or t < since or t > until:
                    continue
                sessions.add(rec.get("sessionId") or f.stem)
                msg = rec.get("message") if isinstance(rec.get("message"), dict) else {}
                content = msg.get("content")
                att = rec.get("attachment") if isinstance(rec.get("attachment"), dict) else {}
                if att.get("type") == "hook_success" and att.get("hookEvent") == "UserPromptSubmit":
                    hooks["count"] += 1
                    hooks["chars"] += len(att.get("stdout") or "")
                    if "persisted-output" in str(att.get("content") or ""):
                        hooks["previewed"] += 1
                if rec.get("type") == "user":
                    for text in texts(content):
                        m = SKILL_BODY.match(text)
                        if m:
                            name = skill_of(m.group(1))
                            skills[name]["loads"] += 1
                            skills[name]["chars"] += len(text)
                            last_skill = name
                    if isinstance(content, list):
                        for c in content:
                            if isinstance(c, dict) and c.get("type") == "tool_result" and c.get("is_error"):
                                tool = tool_names.get(c.get("tool_use_id"), "?")
                                errors_by_tool[tool] += 1
                                errors_by_skill[last_skill or "(none)"] += 1
                if rec.get("type") == "assistant" and isinstance(content, list):
                    for c in content:
                        if not (isinstance(c, dict) and c.get("type") == "tool_use"):
                            continue
                        tool_names[c.get("id")] = c.get("name")
                        if c.get("name") == "Read":
                            m = SKILL_FILE.search(str((c.get("input") or {}).get("file_path", "")))
                            if m and m.group(2) != "SKILL.md":
                                refs[f"{m.group(1)}/{m.group(2)}"]["reads"] += 1
    return {
        "sessions": len(sessions),
        "skills": dict(sorted(skills.items(), key=lambda kv: -kv[1]["chars"])),
        "skill_references": dict(sorted(refs.items(), key=lambda kv: -kv[1]["reads"])),
        "prompt_hooks": hooks,
        "failed_tool_calls_by_tool": dict(sorted(errors_by_tool.items(), key=lambda kv: -kv[1])),
        "failed_tool_calls_by_last_skill": dict(sorted(errors_by_skill.items(), key=lambda kv: -kv[1])),
    }


def table(r: dict) -> str:
    out = [f"sessions: {r['sessions']}", "", "| Skill | Loads | Chars per load | Total chars (~tokens) |",
           "|---|---|---|---|"]
    for name, s in r["skills"].items():
        out.append(f"| {name} | {s['loads']} | {s['chars'] // max(s['loads'], 1)} | {s['chars']} (~{s['chars'] // 4}) |")
    h = r["prompt_hooks"]
    out += ["", f"prompt hooks: {h['count']} outputs, {h['chars']} chars, "
                f"avg {h['chars'] // max(h['count'], 1)}, previewed only (over the size limit): {h['previewed']}", ""]
    out += ["| Skill reference | Reads |", "|---|---|"] + [f"| {k} | {v['reads']} |" for k, v in r["skill_references"].items()]
    out += ["", "| Failed tool calls by tool | Count |", "|---|---|"]
    out += [f"| {k} | {v} |" for k, v in r["failed_tool_calls_by_tool"].items()]
    out += ["", "| Failed tool calls by the skill loaded last | Count |", "|---|---|"]
    out += [f"| {k} | {v} |" for k, v in r["failed_tool_calls_by_last_skill"].items()]
    return "\n".join(out)


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--base", required=True)
    ap.add_argument("--since", required=True)
    ap.add_argument("--until")
    ap.add_argument("--projects", default=str(Path.home() / ".claude" / "projects"))
    ap.add_argument("--json", action="store_true")
    a = ap.parse_args()
    since = ts(a.since)
    until = ts(a.until) if a.until else datetime.now(timezone.utc)
    if since is None or until is None:
        ap.error("--since and --until take an ISO time, e.g. 2026-12-14T00:00:00+01:00")
    base = str(Path(a.base).resolve())
    files = [f for f in Path(a.projects).glob("*/*.jsonl") if datetime.fromtimestamp(f.stat().st_mtime, timezone.utc) >= since]
    r = scan(files, base, since, until)
    print(json.dumps(r, indent=1) if a.json else table(r))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
