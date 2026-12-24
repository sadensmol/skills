# Codebase review — `task reviewc`

**Triggers:** "task reviewc", "reviewc", "review the codebase", "review the code, not the
diff", "open the codebase in plannotator".

`reviewc` opens the **whole codebase of the workspace root** in plannotator: every file, in
full, in the file list. The user comments on any line. The comments become rework, inside the
current task or in a new task.

## Rules (MUST FOLLOW)

- **Always the whole codebase.** The user's rule (2026-12-21): "even if we have diff already
  'reviewc' should open THE WHOLE CODEBASE (workspace root) no need to choose what folder to
  review." Never ask for a folder, never narrow to the diff, never switch to `review` because
  a diff exists. The stage (PLAN or IMPL) does not change what opens.
- **It is not a diff review.** Each file shows unchanged, with its current content,
  uncommitted changes included: no line is marked as added or removed. The user's rule
  (2026-12-21): "it should not show anything as the new file. i should see no diffs at
  all". `reviewc-patch.py` writes each file as one context-only hunk. No code baseline
  moves: no `PLANNOTATOR_PROMOTE`, no guide, no `delta`. It is the one launch that uses
  `--patch-file` (`references/diff.md` forbids it for a diff review only).
- **Opening writes no code.** The rework runs only through the task flow (*Feedback*).

## 1. Build the codebase patch

```bash
python3 -I <sadensmol-review-skill-dir>/scripts/reviewc-patch.py
```

Run it from the session cwd. It resolves the workspace root (the worktree base inside a task;
else the folder above the cwd that holds `.workspace/`; else the git toplevel) and writes
`<root>/.scratch/reviewc.patch`. Read `ROOT`, `PATCH` and the counts, and post the counts line
in chat. Skipped files (binary, lockfiles, `vendor/`, `node_modules/`, `.env`, over 1 MB) are
by design. `NO_REPOS` or `NO_FILES` → say so and stop.

## 2. Launch

Version check and slot check first (`references/plannotator.md`). From `ROOT`, in the
background, with result delivery:

```bash
H=<sadensmol-review-skill-dir>/scripts/plannotator-session.sh
cd <ROOT> && bash "$H" --status
cd <ROOT> && pwd && bash "$H" review --patch-file .scratch/reviewc.patch --title "Codebase review" --gate --json
```

`RUNNING: …` → the slot rules of `references/plannotator.md` apply; never close a live review
without preserving its notes.

## 3. Result

Consume the JSON `decision` (`references/plannotator.md` → *Own the gate through its result*):

- `approved` with no annotations → say "No feedback." and stop.
- `dismissed` → stop.
- `annotated`, or `approved` with notes → write `<ROOT>/.scratch/reviewc-feedback.md`: one
  numbered item per annotation with `<file>:<line>`, the code line it marks, and the comment
  verbatim. Then follow *Feedback*.

## Feedback

Which path runs depends on where the session is:

- **Task worktree, PLAN stage** (`pair.py plan-open --base <base>` exits 0): the
  `planner-subagent` adds each feedback item to `PLAN.md` (`sadensmol-plan`), then the plan
  gate opens with the plan delta (`references/plan-gate.md`).
- **Task worktree, IMPL stage:** the feedback is implementation work (`sadensmol-task` →
  `references/task-session.md` → *After the approval*, rule 3): the decision loop, a builder,
  then the pre-PR diff gate with the code delta. The delta guide gets one section per feedback
  item.
- **Outside a task:** create the task first.
  1. Draft a tracker issue from the feedback: a title, and the feedback items as the
     description. Use the workspace's tracker skill (`sadensmol-linear`, `sadensmol-jira`, or
     the workspace's own) and its defaults for team and project.
  2. Ask the user to confirm the draft (`ask-user`): creating an issue is an outward action.
  3. Create it, then run `task new <issue key>` through the `sadensmol-task` dispatcher. The
     plan of the new task is built from the issue.
  4. The workspace has no tracker → say in one line that the task needs a tracker issue to
     plan from, give the feedback file path, and stop.
