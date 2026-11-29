from __future__ import annotations

import json
import os
import subprocess
import sys
import time
from pathlib import Path

import pytest

SCRIPT = Path(__file__).with_name("run-check.py")


@pytest.fixture
def repo(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Path:
    monkeypatch.setenv("HOME", str(tmp_path))
    root = tmp_path / "repo"
    root.mkdir()
    subprocess.run(["git", "init", "-q", str(root)], check=True)
    (root / "code.txt").write_text("original", encoding="utf-8")
    subprocess.run(["git", "-C", str(root), "add", "code.txt"], check=True)
    return root


def check(
    repo: Path, command: list[str], *options: str
) -> tuple[subprocess.CompletedProcess[str], dict[str, object]]:
    result = subprocess.run(
        [
            sys.executable,
            str(SCRIPT),
            "--base",
            str(repo),
            "--repo",
            str(repo),
            "--name",
            "test",
            *options,
            "--",
            *command,
        ],
        check=False,
        capture_output=True,
        text=True,
        timeout=15,
    )
    return result, json.loads(result.stdout.splitlines()[-1])


def test_reuses_content_after_touch_and_staging(repo: Path) -> None:
    count = repo / ".scratch" / "invocations"
    command = [
        sys.executable,
        "-c",
        (
            "from pathlib import Path; "
            f"p=Path({str(count)!r}); "
            "p.write_text(str(int(p.read_text())+1) if p.exists() else '1'); print('verified')"
        ),
    ]
    result, report = check(repo, command, "--reuse", "--context", "runtime-v1")
    assert result.returncode == 0
    assert report["status"] == "PASS"
    os.utime(repo / "code.txt", (100, 100))
    subprocess.run(["git", "-C", str(repo), "add", "code.txt"], check=True)

    result, report = check(repo, command, "--reuse", "--context", "runtime-v1")

    assert result.returncode == 0
    assert report["status"] == "REUSED"
    assert count.read_text(encoding="utf-8") == "1"
    assert Path(str(report["log"])).read_text(encoding="utf-8") == "verified\n"


@pytest.mark.parametrize("change", ["edit", "new", "delete", "executable"])
def test_invalidates_changed_source(repo: Path, change: str) -> None:
    command = [sys.executable, "-c", "print('verified')"]
    check(repo, command, "--reuse", "--context", "runtime-v1")
    match change:
        case "edit":
            (repo / "code.txt").write_text("changed", encoding="utf-8")
        case "new":
            (repo / "new.txt").write_text("new", encoding="utf-8")
        case "delete":
            (repo / "code.txt").unlink()
        case "executable":
            (repo / "code.txt").chmod(0o755)

    result, report = check(repo, command, "--reuse", "--context", "runtime-v1")

    assert result.returncode == 0
    assert report["status"] == "PASS"


def test_invalidates_local_dependency_and_runtime(repo: Path, tmp_path: Path) -> None:
    dependency = tmp_path / "dependency"
    dependency.mkdir()
    subprocess.run(["git", "init", "-q", str(dependency)], check=True)
    (dependency / "lib.txt").write_text("v1", encoding="utf-8")
    command = [sys.executable, "-c", "print('verified')"]
    options = ("--reuse", "--input", str(dependency), "--context", "runtime-v1")
    check(repo, command, *options)
    (dependency / "lib.txt").write_text("v2", encoding="utf-8")

    result, report = check(repo, command, *options)
    assert result.returncode == 0
    assert report["status"] == "PASS"
    result, report = check(
        repo, command, "--reuse", "--input", str(dependency), "--context", "runtime-v2"
    )
    assert result.returncode == 0
    assert report["status"] == "PASS"


def test_never_reuses_failure_or_stale_input(repo: Path) -> None:
    command = [sys.executable, "-c", "raise SystemExit(7)"]
    for _ in range(2):
        result, report = check(repo, command, "--reuse", "--context", "runtime-v1")
        assert result.returncode == 7
        assert report["status"] == "FAIL"
        assert report["passed"] is False
    result, report = check(
        repo,
        [
            sys.executable,
            "-c",
            "from pathlib import Path; Path('code.txt').write_text('changed')",
        ],
    )
    assert result.returncode == 3
    assert report["status"] == "STALE"
    assert report["inputs_unchanged"] is False


def test_pipeline_failure_keeps_real_exit_code(repo: Path) -> None:
    result, report = check(
        repo, ["bash", "-o", "pipefail", "-c", "exit 7 | tee /dev/null"]
    )
    assert result.returncode == 7
    assert report["status"] == "FAIL"


def test_reuse_needs_environment_identity(repo: Path) -> None:
    result = subprocess.run(
        [
            sys.executable,
            str(SCRIPT),
            "--base",
            str(repo),
            "--repo",
            str(repo),
            "--name",
            "test",
            "--reuse",
            "--",
            "true",
        ],
        check=False,
        capture_output=True,
        text=True,
        timeout=15,
    )
    assert result.returncode == 2
    assert "--context" in result.stderr


def test_resource_lock_survives_coordinator_exit(repo: Path, tmp_path: Path) -> None:
    started = tmp_path / "started"
    release = tmp_path / "release"
    second_started = tmp_path / "second-started"
    first_command = (
        "import time\nfrom pathlib import Path\n"
        f"Path({str(started)!r}).touch()\n"
        f"while not Path({str(release)!r}).exists():\n    time.sleep(0.01)\n"
    )
    common = [
        sys.executable,
        str(SCRIPT),
        "--base",
        str(repo),
        "--repo",
        str(repo),
        "--resource",
        "local-tests",
    ]
    first = subprocess.Popen(
        [*common, "--name", "first", "--", sys.executable, "-c", first_command],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    second = None
    try:
        deadline = time.monotonic() + 10
        while not started.exists():
            assert first.poll() is None
            assert time.monotonic() < deadline
            time.sleep(0.01)
        first.kill()
        first.wait(timeout=5)
        second = subprocess.Popen(
            [
                *common,
                "--name",
                "second",
                "--",
                sys.executable,
                "-c",
                f"from pathlib import Path; Path({str(second_started)!r}).touch()",
            ],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        assert second.stdout is not None
        assert json.loads(second.stdout.readline())["status"] == "QUEUED"
        assert not second_started.exists()
        release.touch()
        output, errors = second.communicate(timeout=10)
        assert second.returncode == 0, errors
        assert json.loads(output.splitlines()[-1])["status"] == "PASS"
        assert second_started.exists()
    finally:
        release.touch()
        if first.poll() is None:
            first.kill()
        first.communicate(timeout=5)
        if second is not None and second.poll() is None:
            second.kill()
            second.communicate(timeout=5)
