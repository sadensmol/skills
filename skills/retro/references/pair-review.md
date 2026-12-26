# Pair reviewer check

Read this for step 3a of the retro. It checks how the pair reviewers of the week performed:
did they catch real defects, without noise, and did they look at every change? The reviewer's
rules are `sadensmol-task` → `pair-reviewer.md` (rubric, evidence, severity gate, ledger,
pre-mortem) and `pair.md` (protocol).

## Measure

```bash
python3 -I <sadensmol-retro skill dir>/scripts/pair-scores.py --base <workspace base dir> \
  --since <window start, local ISO time> [--json]
```

It reads the scorecards of the pairs that ended in the window (`.workspace/pair-scorecards.jsonl`,
written by `pair.py end` at cleanup) and of the live pairs, and counts the forced OpenCode
server restarts in the window. Zero pairs is a result to state, not a finding.

## The numbers

| Column | Meaning |
|---|---|
| Landed | worktree files the writer changed that reached the reviewer as `LANDED:` |
| Ledger | review batches the reviewer logged (`pair.py reviewed`) |
| P0/P1/P2 | findings in the ledger, per priority |
| STOPs | `STOP:` messages: P0/P1 findings sent at once |
| COUNTERs, Merges taken | how often the reviewer amended a merge, and the writer took it |
| Unreviewed | landed files that no ledger entry names |
| Pre-mortem | `.pair/files/premortem.md` exists |

## The flags — each one is a candidate incident

| Flag | Rule | Look for |
|---|---|---|
| `silent` | IMPL, files landed, no ledger entry | the reviewer did not log or did not review; its brief, its restarts, the OpenCode health |
| `unreviewed` | a landed file no ledger entry names | which files: a skipped area, a file landed after the final check |
| `no-premortem` | IMPL with no pre-mortem | the reviewer's IMPL start: brief, restart, stage path |
| `no-critique` | 5+ files landed, no STOP and no finding | a rubber stamp, or truly clean work: read the ledger's `checked:` lines and one diff |
| `noisy` | P2 findings above 2 per landed file | nits that cost the writer attention; the severity gate |
| `restarts` | 2+ reviewer restarts | OpenCode health, a crash loop, budget stops |

Also count from the forced OpenCode server restarts of this workspace: any is an incident. The log is
shared by every workspace of the machine, so the script counts only restarts from folders inside the base
and reports the others as *from other folders* or *unattributed*; those are not this retro's incidents. Each restart
re-prompts every running OpenCode session and costs a turn. A known cause: a server plugin that
runs a child synchronously while that child calls the server back.

## Judge

1. A flag is evidence only after you read the pair's own files: the live `.pair/review-ledger.md`
   and `.pair/bus.jsonl` (`pair.py log --base <base>`), or the archived card alone for a
   cleaned-up task.
2. **Caught versus escaped.** For each task with a PR in the window, compare the reviewer's
   P0/P1 findings with the defects found after the diff gate: PR review comments, red CI, a
   fix commit on the branch. A defect found later in a file the reviewer logged as clean is an
   escaped defect. Name the rubric item that should have caught it.
3. **Signal.** A STOP that the writer answered with evidence and the reviewer then dropped is a
   false positive. Many of them, or many P2s, mean noise.
4. Write each confirmed problem as an incident of step 3, with the task, the numbers and one
   quote from the ledger or the journal.

## Fix targets

| Cause | Target |
|---|---|
| the reviewer missed a class of defect | `pair-reviewer.md` → *Rubric* (one concrete check) |
| noise, nits, long STOPs | `pair-reviewer.md` → *Severity gate* |
| silent or unlogged reviews | `pair-reviewer.md` → *Review ledger*, and the reviewer brief in `pair.py` |
| a changed file never reached the reviewer | `pair.py` `note_landed` / `scan_landed` |
| OpenCode restarts | the OpenCode plugin or hook that blocks the server (`harness/opencode/plugin/`) |

Every fix goes through step 5 (*Apply learning*). These are code and protocol changes, so they
are `needs user decision` items unless the retro may change the base skills.
