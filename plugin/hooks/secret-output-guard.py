#!/usr/bin/env python3
"""PreToolUse guard: a shell command that can print secret-bearing config is refused.

The OpenCode resolved config (`opencode debug config`), the config files `opencode.json`,
`opencode.jsonc` and `auth.json`, and the `credential` table of OpenCode's database hold
provider and MCP tokens. A filter such as `grep -v token` still prints every value it does
not match, so the guard allows a command that names one of them only in a form that prints
no values:

- the key-path printer of this guard: `python3 -I <this file> --keys FILE` (or `-` for stdin);
- `wc`, `grep -c|-q|-l` (that flag first and alone),
  each with a fixed set of flags that take no value, and no wrapper or `VAR=` prefix (`cut -d= -f1` is not
  one: it prints a whole JSON line that has no `=`; nor is `jq`, which loads `~/.jq` definitions);
- a command that never prints file content: `ls`, `stat`, `test`, `chmod`, `rm`, …, and `cp`, `mv` or `ln`
  between protected names only (a backup);
- a database query on `credential` that selects only `integration_id`, `active`, the
  `time_*` columns or `count(*)`.

A protected name inside `sh -c`, `eval`, a command substitution or an interpreter is refused.
A command that names a protected source is checked whole: every stage must be one of the forms above or
a plain `cd`, so no function, alias, assignment, `source` or `read` can change what an allowed form runs.

The guard reads the command text. It stops an accidental print of values, not a deliberate one: a name
split across variables, or a program written by an earlier command, is out of its reach.

Modes:
  --pretooluse   Claude Code hook: JSON payload on stdin, exit 2 with the reason.
  --check        Other harnesses: the command on stdin, exit 2 with the reason.
  --keys FILE    Print the key paths of a JSON or JSONC file (`-` reads stdin), never a value.
On any error the guard allows the call: it must never break normal work.
"""
from __future__ import annotations

import json
import re
import shlex
import sys
from pathlib import Path

DEBUG_CONFIG = re.compile(r"\bopencode\s+debug\s+config\b")
CONFIG_FILE = re.compile(r"(?:opencode\.jsonc?|auth\.json)\b")
DATABASE = re.compile(r"opencode\.db\b|\bopencode\s+debug\s+paths\b")
TABLE_NAME = re.compile(r"\bcred" + r"ential\b", re.I)
SAFE_COLUMNS = {"integration_id", "active", "time_created", "time_updated", "count(*)"}
# never print the content of a file they name
QUIET = {"ls", "stat", "test", "[", "chmod", "chown", "rm", "touch", "mkdir",
         "readlink", "realpath", "file", "du", "dirname", "basename", "mktemp"}
# copy a file: allowed only between protected names (a backup), so no copy escapes the guard
COPY = {"cp", "mv", "ln"}
# hide another command, so the stage that names a protected source cannot be judged
HIDING = re.compile(r"\$\(|`|<\(|>\(|\beval\b|\b(?:ba|z|da)?sh\s+-\w*c\b|\bxargs\b|\bexec\b|\bsource\b|(?:^|\s)\.\s")
ME = Path(__file__).resolve()
REASON = ("⛔ guard: this command can print secret-bearing config ({what}). A filter such as "
          "`grep -v token` still prints every other value. Print key names only: "
          f"`python3 -I {ME} --keys <file>` (or `… | python3 -I {ME} --keys -`).")


def stages(command: str, dropped: list[str] | None = None) -> list[list[str]]:
    """The pipeline stages of each `;`/`&&`/`||`/`&` segment. Quotes and backslash escapes never split; a
    comment is dropped, as the shell drops it, and added to `dropped`."""
    out, pipeline, cur, quote, i = [], [], "", "", 0
    word_start = True  # as the shell reads it: after an unquoted, unescaped blank or metacharacter
    while i < len(command):
        ch = command[i]
        if ch == "\\" and quote != "'" and command.startswith("\n", i + 1):
            # a line continuation: the shell removes both characters, and the word state stays
            i += 2
            continue
        if ch == "\\" and quote != "'" and i + 1 < len(command):
            cur += command[i:i + 2]
            i += 2
            word_start = False
            continue
        if not quote and ch == "#" and word_start:
            # a comment runs to the end of the line; a quote in it opens nothing
            end = command.find("\n", i)
            end = len(command) if end < 0 else end
            if dropped is not None:
                dropped.append(command[i:end])
            i = end
            continue
        word_start = not quote and ch in " \t\n;&|()<>"
        if quote:
            quote = "" if ch == quote else quote
        elif ch in "'\"":
            quote = ch
        elif command.startswith(("&&", "||"), i) or ch in ";\n&":
            out.append(pipeline + [cur])
            pipeline, cur = [], ""
            i += 2 if command.startswith(("&&", "||"), i) else 1
            continue
        elif ch == "|":
            pipeline.append(cur)
            cur = ""
            i += 1
            continue
        cur += ch
        i += 1
    out.append(pipeline + [cur])
    return [[s for s in p if s.strip()] for p in out]


def words(stage: str) -> list[str]:
    """The words of a stage, quotes removed. A wrapper or an environment prefix (`sudo`, `env`, `VAR=value`)
    is kept, so a stage that has one is never judged key-only."""
    try:
        return shlex.split(stage, comments=False)
    except ValueError:
        return []


# a protected file name, with an optional backup suffix
PROTECTED_NAME = re.compile(r"(?:opencode\.jsonc?|auth\.json)(?:\.(?:bak|backup|orig|old|\d+))?")
# the only flags each key-only command may have; none takes a value, so no flag reads another file
FLAGS = {
    "ls": "-[lahdF1R]+", "stat": "-[L]+", "test": "-[efdsrwx]", "[": "-[efdsrwx]", "chmod": "-[R]+", "rm": "-[f]+",
    "touch": "-[c]+", "mkdir": "-[p]+", "readlink": "-[fn]+", "realpath": "-[e]+", "file": "-[bL]+", "du": "-[hsk]+",
    "wc": "-[lcwm]+", "cp": "-[fp]+", "mv": "-[f]+", "ln": "-[sf]+",
}


def flags_ok(name: str, args: list[str]) -> bool:
    """Every option of `args` is a known flag of `name` that takes no value; `--` ends nothing here."""
    allowed = FLAGS.get(name)
    return all(not a.startswith("-") or (allowed is not None and re.fullmatch(allowed, a)) for a in args)


def key_only(stage: str) -> bool:
    """A stage that reads config but prints no value."""
    w = words(stage)
    if not w or re.search(r"[<>]", stage):
        return False
    name, args = w[0], w[1:]
    if "/" in name and name != str(ME):
        name = Path(name).name if Path(name).parent.as_posix() in ("/bin", "/usr/bin") else ""
    if name in QUIET or name == "wc":
        return flags_ok(name, args)
    if name in COPY:
        paths = [a for a in args if not a.startswith("-")]
        return flags_ok(name, args) and len(paths) >= 2 and all(
            PROTECTED_NAME.fullmatch(Path(a).name) and ".." not in Path(a).parts for a in paths)
    if name == "python3":
        return len(args) == 4 and args[0] == "-I" and Path(args[1]).resolve() == ME and args[2] == "--keys"
    if name == "grep":
        # `grep -c|-q|-l PATTERN FILE…`: the count flag first, no other option, so no option value hides a flag
        return len(args) >= 2 and re.fullmatch(r"-[cql]", args[0]) is not None and not any(
            a.startswith("-") for a in args[1:])
    return False


def plain_source(stage: str) -> bool:
    """`opencode debug config` or `cat FILE`, with no redirection that could print or copy it elsewhere."""
    w = words(stage)
    return bool(w) and Path(w[0]).name in ("opencode", "cat") and not re.search(r"[<>]", stage)


def safe_query(stage: str) -> bool:
    """Exactly `sqlite3 [-readonly] DB 'SELECT <safe columns> FROM credential'`: one statement, no WHERE, no
    dot-command, no other option."""
    w = words(stage)
    if not w or Path(w[0]).name != "sqlite3":
        return False
    args = [a for a in w[1:] if a != "-readonly"]
    if len(args) != 2 or args[0].startswith("-"):
        return False
    m = re.fullmatch(r"\s*select\s+([\w\s,()*]+?)\s+from\s+cred" r"ential\s*;?\s*", args[1], re.I)
    if not m:
        return False
    cols = {c.strip().lower() for c in m.group(1).split(",")}
    return cols <= SAFE_COLUMNS


def names_source(stage: str, command: str) -> str | None:
    """What protected source `stage` names, or None."""
    if DEBUG_CONFIG.search(stage):
        return "`opencode debug config`"
    if CONFIG_FILE.search(stage):
        return "an OpenCode config or auth file"
    if TABLE_NAME.search(stage) and (DATABASE.search(command) or re.search(r"\bsqlite3\b", stage)):
        return "the OpenCode credential table"
    return None


def plain_cd(stage: str) -> bool:
    """`cd` with at most one directory and no option."""
    w = words(stage)
    return bool(w) and w[0] == "cd" and len(w) <= 2 and not any(a.startswith("-") for a in w[1:])


# a dotenv file (`.env`, `.env.local`, `ref:path/.env`); the templates `.env.example|sample|template|dist` hold no
# values. `.envrc` and `.venv` are other names.
ENV_FILE = re.compile(r"(?<![\w.-])\.env(?:\.(?!(?:example|sample|template|dist)\b)[\w-]+)?(?![\w./-])")
# commands that print what they read; a command that only loads a dotenv (`source`, `--env-file`) prints nothing
ENV_PRINTERS = {"cat", "bat", "less", "more", "head", "tail", "grep", "egrep", "rg", "sed", "awk", "cut", "sort",
                "uniq", "nl", "tac", "strings", "xxd", "od", "column", "jq", "diff"}
# stages that may sit between a dotenv print and the key cut: they pass whole lines on, unchanged
ENV_PASS = {"grep", "egrep", "head", "tail", "sort", "uniq"}
ENV_REASON = ("⛔ guard: this command prints values of a .env file ({what}). Print key names only: end the "
              "pipeline in `| cut -d= -f1` (or use `grep -c`, `wc -l`, `test -f`).")


def key_cut(stage: str) -> bool:
    """`cut -d= -f1 [FILE]` or `awk -F= '{print $1}' [FILE]`: a stage that prints only the part before `=`."""
    w = words(stage)
    for form in (["cut", "-d=", "-f1"], ["cut", "-f1", "-d="], ["cut", "-d", "=", "-f1"], ["cut", "-f1", "-d", "="],
                 ["awk", "-F=", "{print $1}"], ["awk", "-F", "=", "{print $1}"]):
        if w[:len(form)] == form:
            return not any(a.startswith("-") for a in w[len(form):])
    return False


def env_finding(command: str) -> str | None:
    """The reason to refuse a command that prints values of a dotenv file, or None. A stage that names a dotenv
    with a printing command passes only when it is a key-only form itself, or when a key cut follows it in the
    same pipeline with only line-passing stages in between."""
    for pipeline in stages(command):
        for i, raw in enumerate(pipeline):
            stage = re.sub(r"\s\d?>\s*/dev/null|\s\d>&\d", " ", raw)
            if not ENV_FILE.search(stage):
                continue
            w = words(stage)
            name = Path(w[0]).name if w else ""
            if name == "git":
                printing = len(w) > 1 and w[1] in ("show", "cat-file", "grep")
            else:
                printing = name in ENV_PRINTERS
            if not printing or key_cut(stage) or key_only(stage):
                continue
            rest = pipeline[i + 1:]
            cut = next((j for j, st in enumerate(rest) if key_cut(st)), None)
            if cut is not None and all(words(st)[:1] and words(st)[0] in ENV_PASS for st in rest[:cut]):
                continue
            return ENV_REASON.format(what=f"`{name}` on {ENV_FILE.search(stage).group(0)}")
    return None


def finding(command: str) -> str | None:
    """The reason to refuse `command`, or None when it prints no secret-bearing config.

    A command that names a protected source is checked whole: every stage of every segment must be one of the
    allowed forms or a plain `cd`. A function, alias, assignment, `source`, `read` or `declare` beside it could
    change what an allowed form runs, so none may appear. A dotenv file has its own, narrower rule:
    `env_finding`."""
    if reason := env_finding(command):
        return reason
    dropped: list[str] = []
    pipelines = stages(command, dropped)
    # fail closed: a protected name in a dropped comment is refused, should the shell read it as code
    for comment in dropped:
        if what := names_source(comment, command):
            return REASON.format(what=f"{what} after a `#`")
    named = [w for p in pipelines for st in p if (w := names_source(st, command))]
    if not named:
        return None
    for pipeline in pipelines:
        for i, stage in enumerate(pipeline):
            what = names_source(stage, command)
            if what is None:
                if HIDING.search(stage) or not (key_only(stage) or plain_cd(stage)):
                    return REASON.format(what=f"{named[0]} beside another command")
                continue
            if HIDING.search(stage):
                return REASON.format(what=what)
            if what == "the OpenCode credential table":
                if safe_query(stage):
                    continue
                return REASON.format(what=what)
            if key_only(stage):
                continue
            # the source is piped into key-only stages only, with nothing that prints in between
            rest = pipeline[i + 1:]
            if rest and all(key_only(st) and not HIDING.search(st) for st in rest) and plain_source(stage):
                continue
            return REASON.format(what=what)
    return None


def key_paths(data, prefix: str = "") -> list[str]:
    """The paths of every key in `data`, never a value."""
    out = []
    if isinstance(data, dict):
        for k, v in data.items():
            path = f"{prefix}.{k}" if prefix else str(k)
            out.append(path)
            out.extend(key_paths(v, path))
    elif isinstance(data, list):
        for i, v in enumerate(data):
            out.extend(key_paths(v, f"{prefix}[{i}]"))
    return out


def strip_jsonc(text: str) -> str:
    """JSONC without comments and trailing commas; strings are kept as they are."""
    out, i, quote = [], 0, False
    while i < len(text):
        ch = text[i]
        if quote:
            out.append(ch)
            if ch == "\\" and i + 1 < len(text):
                out.append(text[i + 1])
                i += 1
            elif ch == '"':
                quote = False
        elif ch == '"':
            quote = True
            out.append(ch)
        elif text.startswith("//", i):
            while i < len(text) and text[i] != "\n":
                i += 1
            continue
        elif text.startswith("/*", i):
            end = text.find("*/", i + 2)
            i = len(text) if end < 0 else end + 2
            continue
        else:
            out.append(ch)
        i += 1
    return re.sub(r",(\s*[}\]])", r"\1", "".join(out))


def print_keys(source: str) -> int:
    try:
        text = sys.stdin.read() if source == "-" else Path(source).read_text()
    except OSError:
        other = (source[:-1] if source.endswith(".jsonc") else source + "c") if source.endswith((".json", ".jsonc")) else ""
        hint = f"; {other} exists" if other and Path(other).is_file() else ""
        sys.stderr.write(f"cannot read {source}{hint}: no keys printed\n")
        return 1
    try:
        data = json.loads(strip_jsonc(text))
    except ValueError:
        sys.stderr.write("not JSON or JSONC: no keys printed\n")
        return 1
    for path in key_paths(data):
        print(path)
    return 0


def pretooluse_reason(payload: dict) -> str | None:
    """The refusal for a Claude Code PreToolUse payload, or None (pretool-guards.py calls it too)."""
    if payload.get("tool_name") != "Bash":
        return None
    return finding(str((payload.get("tool_input") or {}).get("command", "")))


def main() -> int:
    mode = sys.argv[1] if len(sys.argv) > 1 else "--pretooluse"
    if mode == "--keys":
        return print_keys(sys.argv[2] if len(sys.argv) > 2 else "-")
    try:
        raw = sys.stdin.read()
        reason = finding(raw) if mode == "--check" else pretooluse_reason(json.loads(raw))
    except Exception:  # noqa: BLE001 — the guard never breaks normal work
        return 0
    if reason:
        sys.stderr.write(reason + "\n")
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main())
