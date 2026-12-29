# Dispatching the reviewers — Antigravity

**Full multi-agent review only.** The default is `compact.md`, including in pair mode.
Name the lint owner in every brief. With `lint owner: gate`, reviewers read its receipt
or log and never run lint. Send the pair reviewer one batch after all reports return;
send an urgent P0 immediately.

Read this only in Antigravity (`agy`). The neutral instructions live in `SKILL.md`; this file is
one harness's answer to `fan-out` from the runtime contract.

You are the orchestrator. `run_workflow` could script the fan-out, but like Claude Code's
`Workflow` it needs the user's explicit opt-in: without it, issue the calls yourself.

The reviewers are the subagent types `documentation`, `implementation`, `quality`,
`security`, `simplification` and `testing`, generated from the shared
`agents/code-reviewer/*.md` by `harness/antigravity/install.sh`. They inherit the session's
model by default; when dynamic routing is active, evaluate each concern through
`harness/model_eval.py` (`scope: "subagent"`) and pass only its returned `agy_model` alias
(`flash` for `documentation`/`simplification`, `pro` for `critique`/`security`, or `inherit`
in shadow mode) as `Model` on `invoke_subagent`. Never add `model:` to the shared agent files.

1. Build each reviewer's brief exactly as `brief()` in `dispatch-claude-code.md` builds it
   from `REVIEWERS`: its area, its focus, its
   P0/P1/P2 definitions, the skills it must load, and the **diff command** — never the diff
   text. A child does not see your conversation, so the brief must stand alone.
2. Issue one `invoke_subagent` call per reviewer (`TypeName` = the agent id, `Role` such as
   `Quality Reviewer`, `Prompt` = the brief), plus two `security` calls built by
   `securityBrief()` (one per `SECURITY_HUNTERS` entry), all in one turn. Every call runs in
   the background and returns at once; end the turn after the last call and continue on the
   children's messages. You need every result before you can write the report. Do not sleep
   or poll.
   With `"docs": "skip"` (`task finish` §4) leave out the `documentation` call.
   With `"security": "audit"` skip the two hunters and run the audit yourself
   (`references/security.md` → *Full security audit*).
3. Ask each reviewer to end with a findings block in the `FINDINGS_SCHEMA` shape of
   `dispatch-claude-code.md` —
   priority, title, file, line, issue, fix — one block per finding, and an explicit "no
   findings" when it has none. The security hunters use the `SECURITY_SCHEMA` shape instead.
   No schema enforces it here, so state the shape in the brief and reject a reply that
   ignores it (`send_message` to that child with what is missing).
4. **Verify the security candidates.** When both hunters are back, deduplicate their
   findings by `fingerprint` and issue one more `security` call with `verifierBrief()`. End
   the turn and continue on its message.
   Apply `securityReport()` by hand: drop the rejected candidates, keep the rest with the
   verifier's corrections, and set each priority as `references/security.md` → *Priority*
   says.
5. A reviewer that fails or returns nothing usable is recorded as failed for its area, and
   said so in the report. Do not silently drop an area, and do not re-run the whole fan-out
   to paper over one branch.
6. Assemble the tables yourself, in the order and format `SKILL.md` requires, plus the Security
   sections of `references/security.md` → *Report*.

**In pair mode (you are the pair WRITER)**, collect every area's findings and security
verification into one batch, then send its path once (`pair.md`). An urgent P0 goes
immediately. Do not send an individual completion or empty report per area.
