# Dispatching the reviewers — OpenCode

**Full multi-agent review only.** The default is `compact.md`, including in pair mode.
Name the lint owner in every brief. With `lint owner: gate`, reviewers read its receipt
or log and never run lint. Send the pair reviewer one batch after all reports return;
send an urgent P0 immediately.

Read this only in OpenCode. The neutral instructions live in `SKILL.md`; this file is one
harness's answer to `fan-out` from the runtime contract.

There is no orchestration script here, so you are the orchestrator.

The reviewers' baseline models live in **`opencode.jsonc`** (OpenAI) or generated
**`harness/opencode/provider-models.json`** (other providers, synced from
`harness/model-policy.json`), not in the agent markdown. When dynamic routing is active,
pre-evaluate each concern through `harness/model_eval.py` (`documentation`/`simplification` →
`summarize`, `implementation`/`quality`/`testing` → medium-risk `critique`, `security` →
high-risk `critique`) and pass its same-provider `provider/model#variant` in `model` on the
`subagent` call. Never spawn `opencode run` synchronously inside a server plugin. The shared
`agents/code-reviewer/*.md` files (the same directory Claude Code reads) carry no `model`,
because a frontmatter `model` overrides `opencode.jsonc` — never add one.

1. Build each reviewer's brief exactly as `brief()` in `dispatch-claude-code.md` builds it
   from `REVIEWERS`: its area, its focus, its
   P0/P1/P2 definitions, the skills it must load, and the **diff command** — never the diff
   text.
2. Issue one `subagent` call per reviewer, agent ids `documentation`, `implementation`,
   `quality`, `simplification`, `testing`, plus two `security` calls built by
   `securityBrief()` (one per `SECURITY_HUNTERS` entry), all in one turn. Every `subagent`
   call runs in the background and returns at once; end the turn after the last call and
   continue on the `<background-result kind="subagent">` notices. You need every result
   before you can write the report. Do not sleep or poll.
   With `"docs": "skip"` (`task finish` §4) leave out the `documentation` call.
   With `"security": "audit"` skip the two hunters and run the audit yourself
   (`references/security.md` → *Full security audit*).
3. Ask each reviewer to end with a findings block in the `FINDINGS_SCHEMA` shape of
   `dispatch-claude-code.md` —
   priority, title, file, line, issue, fix — one block per finding, and an explicit "no
   findings" when it has none. The security hunters use the `SECURITY_SCHEMA` shape instead.
   Structured output is not enforced by a schema here, so state the shape in the brief and
   reject a reply that ignores it.
4. **Verify the security candidates.** When both hunters are back, deduplicate their
   findings by `fingerprint` and issue one more `security` call with `verifierBrief()`. End the turn and continue on its
   notice.
   Apply `securityReport()` by hand: drop the rejected candidates, keep the rest with the
   verifier's corrections, and set each priority as `references/security.md` → *Priority*
   says.
5. A reviewer that fails or returns nothing usable is recorded as failed for its area, and
   said so in the report. Do not silently drop an area, and do not re-run the whole fan-out
   to paper over one branch.
6. Assemble the tables yourself, in the order and format `SKILL.md` requires, plus the Security sections of
   `references/security.md` → *Report*.

**In pair mode (you are the pair WRITER)**, collect every area's findings and security
verification into one batch, then send its path once (`pair.md`). An urgent P0 goes
immediately. Do not send an individual completion or empty report per area.
