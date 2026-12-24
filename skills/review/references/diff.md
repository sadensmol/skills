# Diff review — `task review`, the pre-PR diff gate

**Triggers:** "task review", "review task", "review changes", "review", "open
plannotator", "open plannotator please", "open annotate".

`review` opens plannotator at the worktree base and waits. Nothing else. Follow
`references/plannotator.md` for the launch, the one-instance-per-worktree rule and the
stale-`annotate` rule.

## Pick the mode by state, never blindly `review` (MUST FOLLOW)

`PLAN.md` opens in `annotate`, because `plannotator review` cannot render mermaid or
markdown tables. Everything else in IMPL is a diff: the user's rule (2026-11-19) is
"you show me only plans (until accepted), then diff (until accepted)".

- **PLAN stage** (`pair.py plan-open` exits 0) → **`annotate PLAN.md`**, always. `PLAN.md`
  wins over code changes and over other `.md` files; do not ask. No `PLAN.md` yet → say
  "nothing to open" and stop, even when code changes exist. A plain annotate — no
  `--gate`; the plan gate belongs to `plan`.
- **IMPL stage:**
  - **`review`** — whenever `real_changes` keeps a change, code or docs (task-new dep
    churn never counts). Docs `.md` files go in the same diff; never open one `annotate`
    page per changed `.md` file.
  - **`annotate <file.md>`** — only when the user asks to annotate that file.
  - **Nothing to open** → say so and stop.
- **Never** generate or open an HTML page, a scratch file or a report for `review`. Never
  manufacture a diff or a plan.

Classify with `real_changes` (`sadensmol-task` → `references/worktree-helpers.md`), base derived the same way:

```bash
stage=IMPL
python3 <sadensmol-task-skill-dir>/scripts/pair.py plan-open --base "$base" >/dev/null 2>&1 && stage=PLAN
plan_md=0; [ -f "$base/PLAN.md" ] && plan_md=1
code=0; mds=""
for d in "$base"/*/; do
  [ -d "$d" ] || continue
  git -C "$d" rev-parse --git-dir >/dev/null 2>&1 || continue
  repo="$(basename "${d%/}")"
  while IFS= read -r f; do
    case "$f" in *.md) mds="$mds $repo/$f" ;; *) code=1 ;; esac
  done < <(real_changes "$d")
done
echo "STAGE=$stage"; echo "PLAN_MD=$plan_md"; echo "CODE=$code"; echo "MD=$mds"
```

`real_changes` uses `status --porcelain -uall`. Without `-uall`, git collapses an
untracked dir to `docs/rag/`, and a docs-only change reads as code. `plan-open` exits 1 on
IMPL, so `review` never opens a closed plan.

- `STAGE=PLAN` + `PLAN_MD=1` → `annotate PLAN.md`. `STAGE=PLAN` + `PLAN_MD=0` → nothing
  to open.
- `STAGE=IMPL`: `CODE=1` or any md → `review`. Nothing → nothing to open.

**Neither mode writes code (MUST FOLLOW).** A review or annotate request is never
"implement the plan", "make the changes then review" or "approved, so proceed". If
opening plannotator would first need a diff or a plan, you are in the wrong phase: stop
and ask.

## A Multica task (MUST FOLLOW)

A task with `<worktree-base>/.task-delegation.json` (not taken over) runs on Multica
(`sadensmol-task` → `references/delegate.md`). Its agents commit and push, so the diff the
user reviews is **committed** on the task branch, not uncommitted. Everything else of this
file holds: the same launch helper, the same gate, the whole diff, the same delta guide.

- **The mode comes from the record's `phase`**, not from `plan-open`: `plan` → the plan gate
  (`references/plan-gate.md`); `impl`, `review`, `ship` → the code review.
- **Sync first**: `delegate.md` → *The flow*, step 6. Review only what the agents pushed.
- **Classify by the branch diff**: a repo has a change when `git -C <repo> diff --quiet
  <diff base>` fails, where `<diff base>` is `tb_diff_base` (`sadensmol-task` →
  `references/changes.md`, step 1). Skip *Drop go mod churn*: nothing is uncommitted.
- **Review view: make the commits uncommitted, locally.** A multi-repo `review` shows
  uncommitted changes only (`--diff-type` and `--base` are refused there). Per changed
  repo, on a clean tree: `git branch -f pre-review/<task> HEAD` (the restore point), then
  `git reset --soft $(git merge-base <diff base> HEAD)`, and check that `git write-tree`
  equals `HEAD`'s tree from before. Files stay as they are; nothing remote changes. Launch
  the plain review of *Launch*. Still no `--patch-file` and no `last-commit`.
- **Restore after the result, before any sync**: `git reset --soft <synced>` per repo (the
  record's sha), then check that the tree equals `git write-tree`. A sync on the review
  view would fail or stack commits.
- **The result goes to the agents**: annotations → `delegate.md` → *The flow*, step 7;
  `approved` → step 8.

## Drop go mod churn before a code review (MUST FOLLOW)

Before every code `review` launch (`CODE=1`), discard the `go.mod`/`go.sum` changes of each
repo that has no real change (`real_changes` prints nothing). They are `go get`/`go mod tidy`
churn with no code behind it, and must reach neither the review nor the final diff. A repo
with real changes keeps its `go.mod`/`go.sum` changes.

```bash
for d in "$base"/*/; do
  git -C "$d" rev-parse --git-dir >/dev/null 2>&1 || continue
  [ -z "$(real_changes "$d")" ] || continue
  mods=$(git -C "$d" diff --name-only HEAD -- '*go.mod' '*go.sum')
  [ -n "$mods" ] || continue
  printf '%s\n' "$mods" | xargs git -C "$d" checkout HEAD -- && echo "DISCARDED $(basename "${d%/}"): $mods"
done
```

## Launch

Check this worktree's slot first (instances of other worktrees do not count):

```bash
H=<sadensmol-review-skill-dir>/scripts/plannotator-session.sh
cd <worktree-base> && bash "$H" --status
```

- `RUNNING: …` → reuse it or follow the note-preservation rules in
  `references/plannotator.md` before replacing it.
- `NONE` → launch exactly one, in the background, from the worktree base. A
  `PLANNOTATOR_ALREADY_RUNNING` result (exit 4) means the slot was taken meanwhile:
  treat it as `RUNNING`.

```bash
cd <worktree-base> && pwd && PLANNOTATOR_PROMOTE=code bash "$H" review --gate --json   # CODE=1, NO_PREVIOUS (first review) or NO_DELTA
cd <worktree-base> && pwd && PLANNOTATOR_PROMOTE=code PLANNOTATOR_GUIDE=<worktree-base>/.scratch/review-guide.json bash "$H" review --gate --json   # CODE=1, DELTA
cd <worktree-base> && pwd && bash "$H" annotate PLAN.md   # STAGE=PLAN, PLAN_MD=1
cd <worktree-base> && pwd && bash "$H" annotate <chosen.md>   # STAGE=IMPL, markdown only
```

- **Every code review shows the whole diff (MUST FOLLOW).** Every file of the
  worktree diff stays in the file browser, also on a re-review. `DELTA` launches plain
  `review` with the guide, and the guide leads the user to the changes since the last
  review. Never launch a code review with `--patch-file` or `--diff-type last-commit`: it
  hides the files that did not change since the last review. `reviewc` is no diff review:
  its `--patch-file` launch is `references/reviewc.md`.

- `PLANNOTATOR_PROMOTE=code` on **every** code `review`: the helper stages a snapshot of
  every repo, and it becomes the baseline of the next `delta` only when the page opens. A
  failed start or `PLANNOTATOR_ALREADY_RUNNING` keeps the old baseline. Never run `save`
  by hand.

- Run from the base (not a repo subdir), so `review` aggregates every nested repo
  (plannotator ≥ 0.21 discovers them) and `PLAN.md` resolves. Verify `pwd` first.
- `annotate` takes exactly one `.md` path, relative to the base (`PLAN.md`, or
  `<repo>/docs/…/report.md`). Remember it — the stale-`annotate` rule needs it.
- `review` shows the **uncommitted** diff only, so always review before committing.
- A completion or `failed` notification usually means the user closed the tab, not that
  the cwd was wrong. Do not relaunch.
- When it returns, address each annotation (keyed `<repo>/<path>` in a multi-repo
  `review`) and re-run if needed. Consume the JSON `decision` as
  `references/plannotator.md` specifies. `approved` advances the owning pre-PR workflow;
  never ask the user to repeat that approval. An empty annotation set alone is not approval.
- When it finishes, the next step is `finish` or more work — see `sadensmol-task` → `SKILL.md` → *Never
  suggest cleanup while work remains*.

## Changes since the last review (MUST FOLLOW)

A code `review` (not `annotate`, not the plan gate) that follows changes since the
previous one explains them — after annotation fixes, local code-review fixes, CI or
PR-review fixes — as text, never as a diff, so a re-review starts from the reasons. The
first review and an unchanged review open without a guide. Right before every code
`review` launch:

```bash
S=<sadensmol-review-skill-dir>/scripts/review-snapshot.sh
cd <worktree-base> && bash "$S" delta
```

- `delta` compares every repo with what the last code `review` showed (commits in between
  do not matter), writes `<base>/.scratch/review-delta.patch` and prints a `--stat`. The
  plan gate keeps its own baseline (`references/plan-gate.md`).
- The baseline is the last code review that **opened**, not proof of approval.
- Before a `DELTA` launch: if any repo has `refs/worktree/task-review/last`, every changed repo must
  have its own — `delta` silently skips a repo without one. A repo without it → name it
  and stop. Never fall back to the full diff.
- `NO_PREVIOUS` → first review: no guide, no notice. Launch the full diff without
  `PLANNOTATOR_GUIDE`. `NO_PREVIOUS` after a known earlier code review → report the lost
  baseline and stop.
- `NO_DELTA` → say "No changes since the last review. Plannotator shows the whole worktree
  diff." Launch plain `review` with `PLANNOTATOR_PROMOTE=code`: no `PLANNOTATOR_GUIDE`, no
  `--patch-file`, no notice.
- `DELTA` → read the patch, then write the guide to `<base>/.scratch/review-guide.json`
  (plannotator's Guided Review schema) and install it with `bash "$S" guide
  <base>/.scratch/review-guide.json` (expect `GUIDE_SAVED`):

  ```json
  {"title": "Changes since the last review (2 annotations, 1 code-review P1)",
   "intent": "What changed after your last review, and why.",
   "sections": [{"title": "Return the save error instead of logging it",
     "overview": "**Your annotation on `core/internal/usecase/bet.go`:** the usecase logged and returned, so a cancelled request produced an error line. It now wraps with `%w` and returns; the boundary logs it once, at warn.",
     "diffs": [{"file": "core/internal/usecase/bet.go", "summary": "Drops the log line; returns the wrapped error."}]}],
   "unplacedFiles": []}
  ```

  One section per reason (an annotation, a finding, a CI failure, a PR comment, or a
  change nobody asked for). `overview`: 2–6 sentences of markdown on what was wrong,
  what changed and why. Paths exactly as the `--stat` prints them; every delta file in
  exactly one section. `guide` refuses a missing, extra or duplicated file — fix the
  JSON, never drop a file to make it pass. A plan delta holds only `PLAN.md`: write one
  section with it, and list each reason in that section's `overview`. Launch with `PLANNOTATOR_GUIDE` (see *Launch*).
- Post in chat, before the launch, a short text summary (one line per section: its
  title and reason) and this notice:

  > Changes since the last review: plannotator shows the whole diff, and the Guided
  > Review *Changes since the last review* leads you to these changes.

- Plannotator shows the whole diff. The guide places only the delta files, and explains
  them.
- `plannotator-session.sh` wraps the opener with `guide-open.sh`, which loads the guide
  into the server before the page opens (`review-snapshot.sh inject`). After the launch,
  read `<base>/.scratch/review-guide.status` (it appears within seconds):
  - `GUIDE_INJECTED …` → done. Each `DROPPED: <file>` (not in the review's diff) or
    `UNPLACED: <file>` (a delta file in no section) is a guide mistake: say so in chat.
    Files of the diff that did not change since the last review are in no section by
    design; `inject` does not list them.
  - `GUIDE_INJECT_FAILED: <why>` → report it in one line. The page opened without a
    guide. The guide is still in plannotator's saved guides (Guided Review → saved list).
  - `PROMOTE_FAILED: …` → report it in one line: the next `delta` compares with the old
    baseline.
