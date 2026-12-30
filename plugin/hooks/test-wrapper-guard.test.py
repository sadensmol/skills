#!/usr/bin/env python3
"""Cases for test-wrapper-guard.py: run with `python3 -I test-wrapper-guard.test.py`."""
import importlib.util
from pathlib import Path

spec = importlib.util.spec_from_file_location("guard", Path(__file__).with_name("test-wrapper-guard.py"))
guard = importlib.util.module_from_spec(spec)
spec.loader.exec_module(guard)

WT = "/w/.worktrees/abc-1-x/platform"
REFUSED = [
    "go test ./...",
    "cd e2e-api-tests; go test -tags rtp -count=1 -v -run 'TestRTP' ./tests",
    "AWS_PROFILE=dev ENV=dev go test -v ./tests/game-crash/",
    "make lint && go test -count=1 ./repository/ 2>&1 | tail -5",
    "env CGO_ENABLED=0 go test ./...",
    "time go test ./pkg",
    "timeout 300 go test ./pkg",
    "bash -c 'cd x && go test ./...'",
    "sh -lc \"go test ./...\"",
    "x=$(go test ./... 2>&1)",
    "go test -c -o /dev/null ./tests",
]
ALLOWED = [
    "pgrep -fl \"go test -v -parallel 32\" | cut -c1-100",
    "ps aux | grep -E \"go test|\\.test \" | grep -v grep",
    "while pgrep -f \"go test -v -count=1 ./services/game-crash\" >/dev/null; do sleep 15; done",
    "grep -n 'go test' Makefile",
    "echo 'run go test later'",
    "go test -list . ./pkg",
    "python3 run-check.py --base /w --repo platform --name \"test x\" -- go test ./...",
    "gh run list --repo o/r --workflow tests.yml",
    "go vet ./...",
]

passed = failed = 0
for cmd in REFUSED:
    ok = guard.finding(cmd, WT) is not None
    passed += ok; failed += not ok
    if not ok:
        print("FAIL (allowed, want refused):", cmd)
for cmd in ALLOWED:
    ok = guard.finding(cmd, WT) is None
    passed += ok; failed += not ok
    if not ok:
        print("FAIL (refused, want allowed):", cmd)
ok = guard.finding("go test ./...", "/tmp") is None
passed += ok; failed += not ok
if not ok:
    print("FAIL: refused outside a task worktree")
print(f"{passed} passed, {failed} failed")
raise SystemExit(1 if failed else 0)
