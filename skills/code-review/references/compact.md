# Compact review

One primary reviewer owns the whole change. All coverage remains mandatory; separate
agents for every concern do not.

## Dispatch

- **Pair mode:** send the existing read-only reviewer one `QUESTION:` with the inputs
  below and ask for its final review. Its landed-code checks are prior context, not a
  reason to skip the final pass. Do not start Quality, Implementation, Simplification
  and Testing agents alongside it.
- **Single mode:** start one `quality` reviewer in a fresh context (evaluating its model via
  `harness/model_eval.py` with `capability: "critique"` when dynamic routing is active).
  Explicitly assign implementation, quality, simplicity, test coverage and the security screen
  below.
- **Specialists:** start one only for a named unresolved question, with file paths and
  the primary reviewer's evidence (evaluate `security` specialists as high-risk `critique`).
  Assign that question only, not the whole diff again. Reuse its context for follow-up fixes.
  An explicit full multi-agent review uses the harness dispatch reference instead.

## Brief

Supply commands or file paths, never inline the complete diff:

- Changed-file and diff commands, including new files and the correct stacked base.
- The goal, acceptance criteria and relevant accepted decisions.
- The language and workspace skills required by the changed files, resolved once.
- Testing conventions for changed test files, and the relevant documentation paths.
- Existing test/build/lint receipts and log paths. Name the lint owner: `gate` when
  another check already owns it; otherwise `reviewer`. Never run it twice.
- Previous findings, their decisions, the last reviewed content and the new delta.

Ask for one final report: findings with priority, area, title, file:line, evidence and
fix; coverage for implementation, quality, simplicity, tests, docs and security; and
checks that failed or could not run. With `docs: skip`, record that the caller owns the
later docs step. Otherwise the primary reviewer checks the affected docs too. Empty
findings still require the coverage lines.
Do not return progress summaries, a narration of the diff, or repeated skill text.

## Security screen

The primary reviewer identifies changed trust boundaries: external input to commands,
files or queries; authentication/authorization; credentials; tenant isolation; or money
and state transitions controlled by a lower-trust actor.

- No affected boundary: record `security: no affected trust boundary — <paths and reason>`.
- An affected boundary or uncertainty: start one `security` specialist in hunter mode,
  covering all relevant attack classes for that boundary. It loads `security-audit` in
  guidance mode and returns findings and coverage using `references/security.md`.
- Candidates require an independent `security` verifier. Start it only when candidates
  exist. A failed specialist or verifier is incomplete coverage, never a clean result.
- A full security audit follows the existing opt-in audit procedure.

## One review round

Collect all findings before editing. Send specialist findings to the pair reviewer in
one batch (`sadensmol-task` → `pair.md` → *Code review*). An urgent P0 goes immediately.
Keep every finding and decision in the final report, including rejected findings.

Fix the accepted findings in one pass. Continue the same primary reviewer with the
delta, affected callers/tests and previous finding ids. Recheck the changed behaviour
and whether each fix holds. Do not repeat the full review of unchanged files or reopen
an accepted decision without new evidence. Required gates and P0/P1 handling stay intact.
