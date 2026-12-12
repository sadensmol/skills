# Local check receipts and resource ownership

Use `scripts/run-check.py` for local build, lint and test commands. It logs full output
under `<base>/.scratch/checks/` and returns one JSON result. On a terminal (a test
session) it streams the command's own output and prints no JSON: a test session shows
the tests only. Read the result from the receipt and the log. Run long commands through
the harness's background shell, in the normal companion test session when required.

```bash
python3 <task-skill-dir>/scripts/run-check.py --base <base> --repo <repo> \
  --name lint --context '<toolchain version and local config identity>' \
  --reuse -- make lint
```

- `PASS` or `REUSED` exits 0. `FAIL` preserves the command's exit code. `STALE` exits 3:
  inputs changed during the run, so it proves nothing about the final content.
- Receipts hash tracked and non-ignored new file contents, executable bits, deletions,
  the command and `--context`. Timestamps, staging and commit ids do not invalidate them.
  A stash/apply with identical bytes needs no rerun. `.scratch/` is excluded.
- Add `--input <sibling-repo>` for each local dependency, including transitive `replace`
  targets. A tracked directory such as a submodule needs its own `--input` too.
- `--context` identifies the toolchain and relevant config/environment/data version.
  Update it when those change. Never put credentials in it. Ignored files, external
  symlink targets and remote state are not fingerprinted: include their non-secret
  identity in the context or omit `--reuse`. Never reuse live e2e/deploy checks.
- A failed, interrupted or stale run never gives reusable green evidence. A command
  must preserve its own real exit status: use `bash -o pipefail -c '…'` for pipelines,
  never treat `tee`/`grep` success as the check result.
- Keep source files stable during checks. Collect review findings, finish the check
  batch, edit once, then recheck the changed inputs and their callers.

## One owner per check

The finish gate owns lint. Give reviewers its receipt and log paths with `lint owner:
gate`; they never run it again. Outside finish, assign one reviewer as the lint owner.
Local tests run in parallel, like CI: unit, integration and local e2e runs, during
implementation, review, finish and retries. Use the project's own package and subtest
parallelism (Go: default `-p`, the `-parallel` value its CI uses, at least 4). Never force
one worker: a suite of parallel subtests that wait on worker timers then runs them one by
one, and a 14-minute CI suite takes over 40 minutes. Several test, build and lint commands
may run at the same time across repos, tasks and sessions; each suite owns its isolated
stack and teardown. CI/CD keeps its own parallel jobs and workers.

`--resource <name>` is for a truly exclusive resource only (one device, one fixed port, one
shared manual stack). It is a host-wide process lock: simultaneous launches cannot both
acquire it, and the lock survives in the child command until it exits. Never delete a live
lock file; the OS releases it when its holders exit.

## Waiting needs no model

Run `gh pr checks <url> --watch --interval 30`, `gh run watch <id> --exit-status`, or a
bounded shell/API polling loop in the background. Save output, preserve the exit code,
and deliver one completion notification. Do not start one agent per waiting PR or run.
Claude Code blocks `sleep N` followed by another command: run the loop with
`run_in_background` (`until <check>; do sleep 30; done`) or use Monitor. Never work around
the block with `python3 -c 'time.sleep()'`, `perl` or `sleep & wait` (11 blocked waits in
one week). OpenCode: the same background loop.

Each wait update names what it waits on (CI, deploy, e2e run, reviewer) and the expected
finish time: the job's usual duration, counted from the run's start. When the wait passes
that time by a clear margin, check the job and report the stall. Never report a bare
"still waiting".

Checks completing is not approval. At completion, verify the current head SHA, required
checks and the workspace's review verdict for that SHA. If the review is still pending,
start a passive wait for that result. Reuse the same logs and state after a retry.

When the harness cannot notify on shell completion, use one `cheap-subagent` for the
whole independent batch. It runs the wait commands and reports once; no model polling
turns or extra parent watcher. Start a diagnostic runner only for a failure that needs
judgment. Its final report includes job ids, head SHA, failures and log paths. No
background subagents either: use one bounded foreground batch instead.
