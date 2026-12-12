# Plan gate — open `PLAN.md` for approval

The task flow reaches this file from `sadensmol-task` → `references/plan.md`, step 6, and
from `references/plan-steps.md`. Settle the questions there first; this file opens the
gate, checks the plan baseline and reads the result. `<helper>` and the version check are
in `references/plannotator.md`.

Open the gate through the helper with result delivery
(`references/plannotator.md` → *Own the gate through its result*).
Keep ownership until the result arrives, then act on it without another user message.
The plan gate keeps its own baseline, apart from the
code `review` one. Check it first:

```bash
H=<sadensmol-review-skill-dir>/scripts/plannotator-session.sh
S=<sadensmol-review-skill-dir>/scripts/review-snapshot.sh
python3 <sadensmol-task-skill-dir>/scripts/pair.py plan-log-flush --base <worktree-base>
cd <worktree-base> && bash "$S" plan-delta
```

`plan-log-flush` moves the entries an older `pair.py` held for `PLAN.md` into the
standalone logs, so the planner's next copy carries them (`sadensmol-task` → `SKILL.md` →
*Q&A log*); it never writes `PLAN.md`. Then check the item links,
read-only: `python3 <sadensmol-plan-skill-dir>/scripts/plan-links.py
<worktree-base>/PLAN.md check`. Exit 1 → send its lines to the planner (`sadensmol-task` → `references/plan.md`, step 5), which
runs `fix`, before the gate opens. The main session never runs `fix` on `PLAN.md`.

- `NO_PREVIOUS` (first gate) or `NO_DELTA` (`PLAN.md` unchanged; say "No changes since
  the last review.") → open the gate, no guide:

  ```bash
  cd <worktree-base> && PLANNOTATOR_PROMOTE=plan bash "$H" annotate PLAN.md --gate
  ```

  `PLAN.md` follows `references/plannotator.md` → *Theme*.

- `DELTA <patch>` → read the patch. Post a change summary in chat: one line per reason
  (a gate annotation, a pair objection, a user request), with the item ids and what
  changed. Then open the gate, no guide, with the same `annotate` command as above. No
  separate diff view: it costs the user one more round. Open the guided diff view
  (guide checked with `bash "$S" guide --plan <guide>`, then `PLANNOTATOR_GUIDE=<guide>
  bash "$H" review --patch-file .scratch/plan-review/delta.patch`) only when the user
  asks for it.

The baseline moves only when the gate page opens (`PLANNOTATOR_PROMOTE=plan`); the
diff view never moves it. `--gate` adds an Approve button. Address every annotation
and re-open when needed. Editing `PLAN.md` while the gate is open makes it stale:
follow the stale-`annotate` rule in `references/plannotator.md`; preserve review notes
before closing or relaunching.

**Verify the visible result.** A launch message alone does not prove the page opened.
Check the task's review companion in `agtermctl tree --json`: its overlay must show
the plan review URL with `state: loaded`. Only then report that the review is open.
If opening fails, read the helper's output and recover within this task. Reuse an
existing current review; never discard notes or launch a duplicate. Report a concrete
unresolved blocker only when recovery cannot continue. Never wait for "and then?"
before opening the plan gate.

**Approval is explicit, never inferred (MUST FOLLOW).** `Resolved: PLAN.md`, a closed
window, an empty annotation set, or a completed background notification only mean the
session ended. Approved = the tool reports an explicit Approve, or the user says so in
chat ("approved", "lgtm", "implement"). "Go" or "go ahead" is not approval, and a reply
that answers an open question approves nothing (ENG-3108: "skil last question go ahead"
was taken as approval, and code was written on an unapproved plan). Unsure → it was not
approved; ask.
