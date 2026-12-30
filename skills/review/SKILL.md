---
name: sadensmol-review
description: "Plannotator reviews: the PLAN.md plan gate, a code diff review or the pre-PR diff gate, task review, reviewc (whole codebase, not a diff), reviewd, reviewq, reviews, review documents opened with annotate, 'open plannotator', 'open annotate', plannotator launch, update or version check, stale annotate, Guided Review since the last review, plannotator theme for a page."
---

# Review — plan gate, diff review, review documents, plannotator

Every review the user does in Plannotator runs through this skill: what opens, how it
launches, and how its result comes back. The task flow (`sadensmol-task`) decides when a
review happens; this skill does the review.

For service-owned Slack document reviews, follow `references/plannotator.md` → *Service-owned Slack document review*.
Use the service's headless process and feedback delivery. Post its verified link in Slack; never open, reopen, or reload a page automatically.
The companion helper and interactive version-choice rules below govern task-flow reviews, not this service-owned delivery mode.

`<sadensmol-review-skill-dir>` is this skill's base directory ("Base directory for this
skill" in the loaded header). `<sadensmol-task-skill-dir>` is `sadensmol-task`'s; the
stage, the decision logs, the Q&A log and `pair.py` belong to it.

## Pick the reference

| You need to… | Read |
|---|---|
| launch plannotator (`review`, `annotate`, a gate), including service-owned Slack delivery | `references/plannotator.md` — before every launch; select the correct delivery section |
| open `PLAN.md` for approval (the plan gate), with the plan baseline and its delta | `references/plan-gate.md` |
| show a code diff or a docs change (`task review`, the pre-PR diff gate), the delta since the last review, its Guided Review | `references/diff.md` |
| open the whole codebase for line comments, then rework (`task reviewc`) | `references/reviewc.md` |
| review the logged decisions (`task reviewd`) | `references/decisions.md` |
| review the questions and answers (`task reviewq`) | `references/questions.md` |
| walk the plan steps with the user (`task reviews`) | `references/plan-steps.md` |

## Rules for every review (MUST FOLLOW)

- **Version check first.** Before every launch, run
  `bash <sadensmol-review-skill-dir>/scripts/plannotator-update.sh check`. When a newer
  release exists, ask the user once per release: update now, or keep the installed version
  for the whole workspace (`references/plannotator.md` → *Version check before launch*).
- **Task-flow launches use the helper.** Each task-flow launch goes through
  `bash <sadensmol-review-skill-dir>/scripts/plannotator-session.sh <args…>` from the
  worktree base, with a result path back to the main session. Never a bare binary.
- **Own the gate through its result.** Opening the page is not completion. Read the whole
  result, and act on it without another user message.
- **Consume the decision, not its wording.** Run approval gates with `--gate --json`
  and read `decision`: `approved`, `annotated` or `dismissed`. Continue the owning
  workflow on `approved`; never ask the user to approve it again. For an older plaintext
  result, `Code review completed — no changes requested.` means approval. A closed page,
  an empty result or an exit code alone does not. See `references/plannotator.md`.
- **A review writes no code.** A review request never means "implement" or "proceed".

## Scripts

| Script | Does |
|---|---|
| `scripts/plannotator-update.sh` | `check` for a newer release; `install` it (only after the user says yes); `skip <v>` for the workspace (only after the user chose to keep the installed version) |
| `scripts/plannotator-session.sh` | launch in a review companion session; `--status`, `--close` |
| `scripts/review-snapshot.sh` | code and plan baselines, `delta` / `plan-delta`, guide check and inject |
| `scripts/guide-open.sh` | opener wrapper: loads the guide, promotes the baseline |
| `scripts/plannotator-theme.sh` | prints the plannotator theme mode for a generated page |
| `scripts/plannotator-palette.css` | the plannotator palettes to inline in a generated page |
| `scripts/reviewc-patch.py` | build the whole-codebase patch that `reviewc` opens: every file unchanged, no added or removed line |
| `scripts/qa-export.py` | `normalize` a transcript and `render` the `reviewq` page |

The scripts call `sadensmol-task`'s `pair.py` and `child-session.sh`, so both skills are
installed side by side.
