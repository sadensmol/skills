# Plannotator — launch, one instance per worktree, stale annotate

Read this before every `plannotator …` launch (`review`, `annotate`, the `PLAN.md` gate,
`reviewd`, `reviewq`), and when you edit a `.md` or `.html` that an open `annotate` shows.

Every `plannotator …` launch — `review`, `annotate`, `annotate PLAN.md --gate` — goes
through the helper with completion delivery (MUST FOLLOW). Use a notifying background
run when the harness provides one; otherwise use the runner below:

```bash
cd <worktree-base> && bash <sadensmol-review-skill-dir>/scripts/plannotator-session.sh <plannotator args…>
```

`<helper>` below = `<sadensmol-review-skill-dir>/scripts/plannotator-session.sh`.

- **Version check first** — before the slot check and the launch, follow *Version check
  before launch* below.
- The helper resolves the binary (`PLANNOTATOR` env, else `command -v plannotator`, else
  `~/.local/bin/plannotator`; never type a bare `plannotator`). On
  `PLANNOTATOR_NOT_FOUND`, tell the user to install it or export `PLANNOTATOR`, and stop.
- It opens plannotator in its own agterm session `review <task ID>`, a companion of the
  task session (`--no-select`, through `child-session.sh`), runs it at the worktree base, prints its output, exits
   with its status and closes that session. A notifying harness returns the result to
   the main session; a plain detached shell does not. Outside agterm it runs directly.
- The page opens as an agterm HTML overlay inside that review session (via
  `PLANNOTATOR_BROWSER`, default `~/.local/bin/plannotator-agterm-open`) — never on the
  task session, never in a browser. `PLANNOTATOR_OVERLAY_OPENER_NOT_FOUND` or
  `OVERLAY_OPEN_FAILED` → report it; never fall back to a browser.
- Never use a bare binary launch. Never leave `&`, `nohup`, or `disown` without a live
  result-delivery path. Do not wait in a foreground shell in the main session; use the
  runner fallback when notifications are unavailable. Launch once and do not relaunch
  while it runs. `REVIEW_SESSION_CLOSED` means closure, not approval; do not relaunch.
- **One live instance per worktree (MUST FOLLOW).** `review` and `annotate` share one
  slot per worktree base; the helper holds it as `<base>/.scratch/plannotator.lock`.
  Other worktrees (other tasks) run their own instance and review session in parallel —
  never wait on them. Check this worktree's slot with
  `cd <worktree-base> && bash <helper> --status` (`RUNNING: <args> (session <id>)` or
  `NONE`). A launch while the slot is held prints `PLANNOTATOR_ALREADY_RUNNING` and
  exits 4 without launching. Never `pgrep`/`pkill` plannotator by name: that matches
  other tasks' instances.
- **Two review baselines.** Code `review` compares with `refs/worktree/task-review/last` in each
  repo (`references/diff.md`). The `PLAN.md` gate compares with
  `<base>/.scratch/plan-review/last.md` (`references/plan-gate.md`). Each one's first
  review and an unchanged one open without a guide. `PLANNOTATOR_PROMOTE=code|plan` makes
  the helper stage the matching baseline under the lock; `guide-open.sh` promotes it only
  when the opener returns 0. A failed start or `PLANNOTATOR_ALREADY_RUNNING` moves
  nothing. A launch without it (plain `annotate`, the plan diff view) moves nothing.
- **Reuse a current instance; protect review notes.** Reuse the live instance when it
  shows the required unchanged content. A different file does not make its review
  disposable. Close a superseded task-owned instance with `bash <helper> --close` only
  after preserving submitted annotations and unsent drafts. If preservation cannot be
  proved, ask before closing it. Losing notes is a critical destructive action. Never
  treat a forced close as approval.
- **Stale annotate.** Finish the edits, then refresh the same file under the rule above.
  Do not change review mode to refresh. No open annotate means no refresh.

## Service-owned Slack document review

An Autopilot project can require a Slack-linked review of a local, unpublished document.
Use that service's review lifecycle instead of the task-flow companion helper above. Keep the review local to the service host.
Local-first article review starts from the local checkout and revision, without a pushed branch or registered pull request.
Keep article text and images off GitHub until the owner approves the current draft. Local commits are allowed.
The service owns its process, tunnel, exact document version, and feedback delivery to the owning run.
Post the verified review link in the document's Slack thread. Never use a cloud-share or upload feature.
Run headlessly for Slack delivery. Never open, reopen, or reload any browser tab or companion page automatically.
Post one ready link; the owner opens it when convenient. Keep the unchanged review available without repeated launches or announcements.
Apply annotations, update the document, and start the next review round until the owner approves its current version.
Preserve unsent comments and completed results. A stale approval, dismissed page, or closed tab never approves newer text.
The normal task-flow review helper and approval rules still apply to task-flow reviews.

## Version check before launch (MUST FOLLOW)

Before every launch, check for a newer release:

```bash
bash <sadensmol-review-skill-dir>/scripts/plannotator-update.sh check
```

- `UP_TO_DATE` or `SKIPPED` → launch. `SKIPPED` means the workspace skips `LATEST`.
- `UPDATE_AVAILABLE` → ask the user, with the `CURRENT` and `LATEST` versions in the
  question. Give two options:
  1. **Update now** → run
     `bash <sadensmol-review-skill-dir>/scripts/plannotator-update.sh install`, wait for it,
     and launch after `INSTALLED <v>`. On `INSTALL_FAILED`, report it in one line, then
     launch the installed version.
  2. **Keep `CURRENT`** → run
     `bash <sadensmol-review-skill-dir>/scripts/plannotator-update.sh skip <LATEST>`, then
     launch the installed version. It writes `plannotator.skip_version` to the workspace's
     `.workspace/workspace.json`, so no session of this workspace asks for that version
     again (retro 2026-12-27: a keep for one session asked 13 times for 2 releases). A newer
     release asks again. On `SKIP_FAILED`, report it in one line and launch.
- `CHECK_FAILED` → report it in one line and launch. A failed check never blocks a gate.
- The main session asks, never a runner subagent. A relaunch for a stale `annotate`
  needs no second check in the same turn.

## Review documents (MUST FOLLOW)

In the task flow, open a review document only when the user asks for it: the user sees
only the plan gate and the diff gate (`sadensmol-task` → *The user sees two things only*).
Code-review findings and finish reports go in the chat reply.

Write review documents as Markdown under the task scratch dir. Open them with
`annotate <file.md>` through the helper, with the result delivery described below.
This includes code-review findings, finish reports and review summaries.
Never generate custom HTML for a review document or open it as a passive page companion.
The general HTML-page rule does not apply to review documents.
Use plain `annotate` for feedback; add `--gate --json` only when approval is required.
Use `review` for code diffs. A report never replaces the exact-diff approval gate.

## Own the gate through its result (MUST FOLLOW)

Opening the page is not completion. Before launch, choose a delivery method the harness
actually supports. Never assume a background shell sends a completion notification.

**Use structured gate results.** Launch a code approval gate through the helper with
`review --gate --json`. Read the returned JSON record's `decision`, never infer it from
`message` wording or the process exit code:

| `decision` | Action |
|---|---|
| `approved` | Record the approval and continue the owning workflow immediately. Read and honor any notes in `message`. Never ask for the same approval again. |
| `annotated` | Read every annotation in `message`, apply the owning workflow's feedback steps, then reopen its gate. |
| `dismissed` | The user closed the review without approval. Do not advance. |

The `message` field contains rendered text, not the decision itself. An approved result
need not contain the literal word `Approve`. For a saved older plaintext result,
`Code review completed — no changes requested.` is a completed approval, not an empty
annotation set. Consume that result without reopening the review or asking again.
`Review session closed without feedback.`, `REVIEW_SESSION_CLOSED`, empty output and an
exit code alone never mean approval.

**Report the gate's decision as the gate's, with its times (MUST FOLLOW).** Write "the
Plannotator gate (opened 16:39) returned approved at 16:47", from the output's
`PLANNOTATOR_GATE_INSTANCE` and `PLANNOTATOR_GATE_DECIDED` lines; never "you approved". Accept
a decision only from the run you started for the current gate: after you close and reopen a
gate, the earlier run's result counts for nothing. The user can then catch a decision they did
not make before the next step runs.

- **With notifications:** retain the run id and output location. Handle its completion
  as task work, even when the user has sent another question meanwhile.
- **Without notifications:** use one `cheap-subagent` runner in the foreground. It runs
  the helper, waits for its result, and returns the complete JSON record and output path.
  Preserve `decision` and `message` verbatim; never replace them with a summary.
  The main session consumes the decision; the runner only transports the result.
  This runner exception replaces the usual background launch, not the review helper.
- **Already detached without a notifier:** attach one runner to that exact helper
  process and output file. It waits for process completion and reads the final output.
  Do not start a second review. A command timeout means keep watching the same run,
  not approval, cancellation, or permission to go idle.

On return, read the entire saved result before asking any approval question. Approval advances the owning workflow
immediately: plan → implementation; diff → the authorized next step. Handle annotations
through that workflow. A closed page, exit code, or empty result alone never means approval.
Do not end with an acknowledgement when the next authorized action can run.

After a side request or interrupted wait, inspect this task's saved result before going
idle. If the gate completed, process it now. Never make the user announce their approval
again in chat. Keep exactly one result consumer to avoid duplicate transitions.

## Theme (MUST FOLLOW)

Every user-facing HTML page you generate follows the plannotator theme: a page opened in
plannotator, a page companion, or a standalone page. Never hardcode a light or a dark
page: take the mode from the helper.

- Get the mode from the helper:
  `bash <sadensmol-review-skill-dir>/scripts/plannotator-theme.sh` prints `dark`, `light`
  or `system`. It reads `theme.mode` from
  `${PLANNOTATOR_CONFIG:-$HOME/.plannotator/config.json}`. A missing file, malformed
  JSON or unknown value prints `dark`.
- Do not style a generated page from the agterm `--agterm-*` variables. They are for host
  integration and external pages only.
- **Generated HTML** sets its colors for that mode only, with
  `<meta name="color-scheme" content="<mode>">`. Only `system` uses
  `prefers-color-scheme`. Use plannotator's palettes (`.theme-plannotator` and
  `.theme-plannotator.light`): inline `scripts/plannotator-palette.css` and set
  `<html data-theme="<mode>">`, as `scripts/qa-export.py` does.
  `qa-export.py render` takes the mode as `--theme`.
- **Embedded documents.** The theme covers the whole viewing surface: toolbar, scroll
  area, nested HTML and embedded viewer. `color-scheme` is only a hint; it recolors no PDF
  or image content.
  - A PDF shown to the user goes through `scripts/pdf-page.py`, which gives the theme,
    zoom and links. Never use a bare `<iframe>`, `<embed>` or `<object>`: in agterm that
    gave white pages, no zoom and no links.
    `python3 -I <sadensmol-task-skill-dir>/scripts/pdf-page.py <pdf> <out.html> --theme "$(bash <sadensmol-review-skill-dir>/scripts/plannotator-theme.sh)"`,
    then open the page with `--js`. In dark mode the PDF canvas is inverted, images
    included. For original colors, rebuild with `--theme light`.
  - Do not invert arbitrary images in a generated page. Use a dark reading treatment
    (`filter: invert(1) hue-rotate(180deg)`) only for a known light-only image of a text
    document. Keep the original image bytes. Never recolor photos or charts.
  - Run the theme helper before every page, one-off wrappers too. Never pick colors by
    hand.
- **Generated Markdown** holds no raw HTML colors (`style="color:…"`, `<font>`,
  `bgcolor`) and no mermaid `%%{init: {'theme': …}}%%`. Plannotator renders Markdown in
  its own theme.
