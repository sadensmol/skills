#!/usr/bin/env python3
"""Build the whole-codebase patch that `task reviewc` opens in plannotator.

Every reviewable file of the codebase becomes one unchanged entry: the same
path on both sides and one hunk whose lines are all context. So
`plannotator review --patch-file` lists every file with its full current
content and marks no line as added or removed, and the user can comment on any
line. It is not a diff: uncommitted changes show as the current file content,
like everything else.

The codebase is the workspace root, resolved from the cwd:
  1. inside <root>/.worktrees/<branch>/... -> that worktree base (every repo of the task)
  2. else the nearest folder above the cwd that holds .workspace/
  3. else the git toplevel of the cwd, else the cwd itself
When the root is a git repository, paths are relative to it. Otherwise every git
repository directly under the root is included, with paths prefixed <repo>/.

Files come from `git ls-files --cached --others --exclude-standard`, read from
the working tree. Skipped: symlinks, binary files, files over --max-bytes,
lockfiles, vendor/ and node_modules/, minified bundles and source maps, .env
files, empty files.

Usage:
  python3 -I reviewc-patch.py [--root DIR] [--out FILE] [--max-bytes N]

Prints:
  ROOT=<dir>
  PATCH=<file>              (default <root>/.scratch/reviewc.patch)
  REPOS=<n> FILES=<n> LINES=<n>
  SKIPPED=<n> binary=<n> large=<n> lock=<n> vendor=<n> env=<n> empty=<n>
Exit 1 when the root holds no git repository or no reviewable file.
"""
import argparse
import os
import subprocess
import sys

LOCKFILES = {
    "go.sum", "package-lock.json", "yarn.lock", "pnpm-lock.yaml", "bun.lockb",
    "Cargo.lock", "poetry.lock", "uv.lock", "Pipfile.lock", "composer.lock",
    "Gemfile.lock", "pubspec.lock", "Podfile.lock", "Package.resolved",
}
VENDOR_DIRS = {"vendor", "node_modules"}


def git(repo, *args):
    return subprocess.run(["git", "-C", repo, *args], capture_output=True, check=False)


def toplevel(path):
    r = git(path, "rev-parse", "--show-toplevel")
    return os.path.realpath(r.stdout.decode().strip()) if r.returncode == 0 else None


def resolve_root(cwd):
    if "/.worktrees/" in cwd:
        head, tail = cwd.split("/.worktrees/", 1)
        return os.path.join(head, ".worktrees", tail.split("/", 1)[0])
    d = cwd
    while True:
        if os.path.isdir(os.path.join(d, ".workspace")):
            return d
        parent = os.path.dirname(d)
        if parent == d:
            break
        d = parent
    return toplevel(cwd) or cwd


def repos_of(root):
    if toplevel(root) == os.path.realpath(root):
        return [("", root)]
    found = []
    for name in sorted(os.listdir(root)):
        path = os.path.join(root, name)
        if name.startswith(".") or not os.path.isdir(path) or os.path.islink(path):
            continue
        if toplevel(path) == os.path.realpath(path):
            found.append((name, path))
    return found


def skip_reason(rel, data):
    parts = rel.split("/")
    name = parts[-1]
    if name in LOCKFILES or name.endswith(".lock"):
        return "lock"
    if any(p in VENDOR_DIRS for p in parts[:-1]) or name.endswith((".min.js", ".min.css", ".map")):
        return "vendor"
    if name == ".env" or name.startswith(".env."):
        return "env"
    if not data:
        return "empty"
    if b"\0" in data[:8192]:
        return "binary"
    try:
        data.decode("utf-8")
    except UnicodeDecodeError:
        return "binary"
    return None


def entry(path, text):
    lines = text.split("\n")
    no_eol = lines[-1] != ""
    if not no_eol:
        lines.pop()
    n = len(lines)
    out = [
        f"diff --git a/{path} b/{path}",
        f"--- a/{path}",
        f"+++ b/{path}",
        f"@@ -1,{n} +1,{n} @@",
    ]
    out += [" " + ln for ln in lines]
    if no_eol:
        out.append("\\ No newline at end of file")
    return "\n".join(out) + "\n", len(lines)


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--root", help="codebase root (default: resolved from the cwd)")
    ap.add_argument("--out", help="patch file (default: <root>/.scratch/reviewc.patch)")
    ap.add_argument("--max-bytes", type=int, default=1_000_000, help="skip larger files (default 1000000)")
    a = ap.parse_args()

    root = os.path.realpath(a.root or resolve_root(os.path.realpath(os.getcwd())))
    out = a.out or os.path.join(root, ".scratch", "reviewc.patch")
    repos = repos_of(root)
    if not repos:
        print(f"ROOT={root}\nNO_REPOS: no git repository at or directly under the root")
        return 1

    skipped = {k: 0 for k in ("binary", "large", "lock", "vendor", "env", "empty")}
    files = total = 0
    os.makedirs(os.path.dirname(out), exist_ok=True)
    with open(out, "w", encoding="utf-8") as fh:
        for prefix, repo in repos:
            r = git(repo, "ls-files", "--cached", "--others", "--exclude-standard", "-z")
            for rel in sorted(set(filter(None, r.stdout.decode().split("\0")))):
                full = os.path.join(repo, rel)
                if os.path.islink(full) or not os.path.isfile(full):
                    continue
                if os.path.getsize(full) > a.max_bytes:
                    skipped["large"] += 1
                    continue
                with open(full, "rb") as src:
                    data = src.read()
                reason = skip_reason(rel, data)
                if reason:
                    skipped[reason] += 1
                    continue
                text, n = entry(f"{prefix}/{rel}" if prefix else rel, data.decode("utf-8"))
                fh.write(text)
                files += 1
                total += n

    print(f"ROOT={root}")
    print(f"PATCH={out}")
    print(f"REPOS={len(repos)} FILES={files} LINES={total}")
    print(f"SKIPPED={sum(skipped.values())} " + " ".join(f"{k}={v}" for k, v in skipped.items()))
    if files == 0:
        print("NO_FILES: nothing reviewable under the root")
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
