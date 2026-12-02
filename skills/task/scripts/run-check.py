#!/usr/bin/env python3
from __future__ import annotations

import argparse
import contextlib
import fcntl
import hashlib
import json
import os
import subprocess
import sys
import time
from pathlib import Path


def fingerprint(repos: list[Path], context: str, command: list[str]) -> str:
    digest = hashlib.sha256(json.dumps([context, command]).encode())
    for repo in repos:
        digest.update(b"\0repo\0")
        digest.update(os.fsencode(repo))
        paths = subprocess.check_output(
            [
                "git",
                "-C",
                str(repo),
                "ls-files",
                "--cached",
                "--others",
                "--exclude-standard",
                "-z",
            ]
        )
        for name in sorted(set(paths.split(b"\0")) - {b""}):
            path = repo / os.fsdecode(name)
            if ".scratch" in Path(os.fsdecode(name)).parts:
                continue
            digest.update(b"\0path\0")
            digest.update(name)
            if path.is_symlink():
                digest.update(b"\0link\0")
                digest.update(os.fsencode(os.readlink(path)))
            elif path.is_file():
                digest.update(b"\0file\0")
                digest.update(str(path.stat().st_mode & 0o111).encode())
                content = hashlib.sha256()
                with path.open("rb") as source:
                    while chunk := source.read(1024 * 1024):
                        content.update(chunk)
                digest.update(content.digest())
            elif path.is_dir():
                if path.resolve() not in repos:
                    raise ValueError(
                        f"directory input needs its own --input repository: {path}"
                    )
                digest.update(b"\0repository\0")
            else:
                digest.update(b"\0missing\0")
    return digest.hexdigest()


def run(args: argparse.Namespace) -> int:
    repo = args.repo.resolve(strict=True)
    repos = [repo, *(path.resolve(strict=True) for path in args.input)]
    command = args.command[1:] if args.command[:1] == ["--"] else args.command
    if not command:
        raise ValueError("a command after -- is required")
    if args.reuse and not args.context:
        raise ValueError(
            "--reuse requires --context with toolchain and test-environment identity"
        )

    key = hashlib.sha256(
        json.dumps([str(repo), args.name, command]).encode()
    ).hexdigest()
    folder = args.base.resolve() / ".scratch" / "checks"
    folder.mkdir(parents=True, exist_ok=True)
    receipt = folder / f"{key}.json"
    lock_root = Path.home() / ".local" / "state" / "sadensmol" / "check-locks"
    lock_root.mkdir(parents=True, exist_ok=True)
    lock_names = [f"check-{key}"]
    if args.resource:
        lock_names.append(
            f"resource-{hashlib.sha256(args.resource.encode()).hexdigest()}"
        )

    with contextlib.ExitStack() as stack:
        locks = []
        for name in lock_names:
            lock = stack.enter_context((lock_root / name).open("a+b"))
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                report({"status": "QUEUED", "name": args.name})
                fcntl.flock(lock, fcntl.LOCK_EX)
            locks.append(lock.fileno())
        before = fingerprint(repos, args.context, command)
        if args.reuse and receipt.exists():
            try:
                previous = json.loads(receipt.read_text(encoding="utf-8"))
            except (json.JSONDecodeError, UnicodeDecodeError):
                previous = {}
            if (
                isinstance(previous, dict)
                and previous.get("passed") is True
                and previous.get("fingerprint") == before
                and isinstance(previous.get("log"), str)
                and Path(previous["log"]).is_file()
            ):
                report(
                    {
                        "status": "REUSED",
                        "receipt": str(receipt),
                        "log": previous["log"],
                    }
                )
                return 0

        receipt.unlink(missing_ok=True)
        log = folder / f"{key}-{time.time_ns()}.log"
        report({"status": "RUNNING", "log": str(log), "receipt": str(receipt)})
        returncode = execute(command, repo, log, locks)
        after = fingerprint(repos, args.context, command)
        passed = returncode == 0 and before == after
        record = {
            "fingerprint": before,
            "passed": passed,
            "exit_code": returncode,
            "inputs_unchanged": before == after,
            "log": str(log),
        }
        temporary = receipt.with_suffix(".tmp")
        temporary.write_text(json.dumps(record), encoding="utf-8")
        temporary.replace(receipt)
        status = "PASS" if passed else "FAIL" if returncode else "STALE"
        report({"status": status, "receipt": str(receipt), **record})
        if returncode:
            return (
                returncode if returncode > 0 else 128 - returncode
            )
        return 0 if passed else 3


def report(status: dict) -> None:
    if not sys.stdout.isatty():
        print(json.dumps(status), flush=True)


def execute(command: list[str], repo: Path, log: Path, locks: list[int]) -> int:
    with log.open("wb") as output:
        if not sys.stdout.isatty():
            return subprocess.run(
                command,
                check=False,
                cwd=repo,
                stdout=output,
                stderr=subprocess.STDOUT,
                pass_fds=locks,
            ).returncode
        process = subprocess.Popen(
            command,
            cwd=repo,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            pass_fds=locks,
        )
        assert process.stdout is not None
        for chunk in iter(lambda: process.stdout.read1(65536), b""):
            output.write(chunk)
            output.flush()
            sys.stdout.buffer.write(chunk)
            sys.stdout.buffer.flush()
        return process.wait()


def main() -> int:
    parser = argparse.ArgumentParser(
        description="Run a local check once, with content receipts and host-wide resource locks."
    )
    parser.add_argument("--base", type=Path, required=True)
    parser.add_argument("--repo", type=Path, required=True)
    parser.add_argument("--name", required=True)
    parser.add_argument(
        "--input",
        type=Path,
        action="append",
        default=[],
        help="local dependency repository; repeat as needed",
    )
    parser.add_argument(
        "--context",
        default="",
        help="non-secret toolchain and test-environment identity",
    )
    parser.add_argument(
        "--resource", help="host-wide exclusive resource, e.g. local-tests or lint"
    )
    parser.add_argument(
        "--reuse",
        action="store_true",
        help="reuse only a successful check with identical inputs",
    )
    parser.add_argument("command", nargs=argparse.REMAINDER)
    args = parser.parse_args()
    try:
        return run(args)
    except (OSError, ValueError, subprocess.CalledProcessError) as err:
        print(f"check failed: {err}", file=sys.stderr)
        return 2
    except KeyboardInterrupt:
        return 130


if __name__ == "__main__":
    sys.exit(main())
