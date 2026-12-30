# Changing the task stage

Read this when you change the task stage (`pair.py stage … impl`), or start, restart or
configure a task session, a pair role or its provider (*Stage models and harnesses*).

A running session cannot change its model, so a stage change restarts the sessions: run
`python3 <sadensmol-task-skill-dir>/scripts/pair.py stage --base <worktree-base> impl`
(add `--single` in a single session opened beside a pair). It records the stage, respawns
the writer terminal with `--resume` of its conversation on the stage model, and in pair
mode starts the reviewer again in the new split (`launch --reopen`). The restart runs
detached: tell the user in one line that both sessions restart and continue, then end
the turn. It refuses with exit 5 while a pair thread is open: close the thread first.
It also refuses with exit 5 while the task session has a companion, because closing the
task session closes its companions: wait for the companion or close it, then run it again.
`stage` always resumes. A restart in new conversations is `pair.py fresh`
(`references/fresh.md`): it runs after the user explicitly approves `PLAN.md`
(`--then impl`) and at the start of `finish` (`--then finish`, the writer only).

The stage goes one way (`references/task-session.md` → *Stages*). On IMPL, `stage plan` refuses with
exit 1, before any write or restart, and before the exit 5 check. No flag overrides it. The one way back is `fresh --then reviews`, run only for the user's
`reviews` (`sadensmol-review` → `references/plan-steps.md`): it clears `impl` in both records, after the exit 5
checks, and restarts on PLAN. `impl` in either record (`.pair/config.json` or `.task-stage`) counts for
both modes, so a stale record never reopens the plan. A task never on IMPL keeps its plan
stage: `stage plan` changes nothing.

The plan discussion never restarts: it stays in one session until the approval. The record
is `.pair/config.json` (`stage`) in pair mode and `<worktree-base>/.task-stage` in a single
session. A session older than the record counts as PLAN: its hook says so. Run `fresh …
--then impl` only when the user has explicitly approved `PLAN.md`; never infer it from the
file. Subagents follow the stage: in PLAN the planner and the liaisons run on
`planner-subagent`; in IMPL builders, fixers, code-review agents and liaisons run on
`main-subagent`; runners run on `cheap-subagent` in both stages
(`references/session-branches.md`).

## Stage models and harnesses

Both main sessions (the writer and the pair reviewer, or the single session) run on the
stage model (`references/task-session.md` → *Stages*):

| Stage | Claude Code | Antigravity (`agy`) | OpenCode, OpenAI (default) | OpenCode, Google (`google-opencode`) |
|---|---|---|---|---|
| PLAN | `claude-opus-5-6`, effort `high` | `gemini-4-carbon-high` | `openai/gpt-6.3-astra`, variant `medium` (agent `planning`; reviewer `review`) | writer `google-ai-plan/gemini-4-carbon`, variant `high` (agent `planning`); reviewer `google-ai-plan/gemini-4-neon`, variant `high` |
| IMPL | `claude-opus-5-6`, effort `medium` | `gemini-4-neon-high` | `openai/gpt-6.2-sol`, variant `high` (agent `main`; reviewer `review`) | `google-ai-plan/gemini-4-neon`, variant `high` (agent `main`; reviewer `review`) |

A task session, a pair writer and a pair reviewer each run in Claude Code, Antigravity
(`agy`) or OpenCode. An `agy` session gets its model from `--model` at start, and resumes
its conversation from the id its hook wrote (`references/pair-mode.md` → *The agy start
line*). It gets peer messages the way Claude Code does: through `pair.py wait` as a
background command, and the pair hooks.

An OpenCode session gets its agent and model when it is created, not from start flags:
`pair.py` takes them from the stage profile (`profile(stage, role, provider)`), and
switches a recorded session to the new stage's agent and model before it resumes. The
provider (`openai` or `google`) is chosen once, when the pair or the session is created
(`--provider` of `pair.py init`, `launch` and `opencode-args`), and stored in the record
(`opencode_provider`): every later launch, stage change, reviewer and thread of the task
uses it. **Google runs on Antigravity (the user's decision):** `--provider google` starts
the role in `agy` instead of OpenCode, so a Claude Code writer gets an Antigravity
reviewer. OpenCode on Google stays reachable only by name: `--provider google-opencode`.
`--provider claude` makes the reviewer Claude Code, also beside a Claude Code writer. **A
Claude Code reviewer runs `claude-opus-5-6`, effort `high`, in every stage (the user's
decision)**; the Claude Code column above is for the writer and the single session.
Before an OpenCode Google session is created, `pair.py` checks that `opencode auth list`
has a `google-ai-plan` sign-in; without one it stops with the `opencode auth login
google-ai-plan` hint and never falls back to OpenAI. It also checks that the OpenCode server
lists the `provider-follow` plugin at the worktree; without it, it stops with one line that
names `harness/opencode/install.sh`.
The Google models come from `harness/opencode/provider-models.json`, which is generated from
`harness/model-policy.json` (`harness/model_policy_sync.py --check`). Task launches and stage
restarts consult `harness/model_eval.py` (baseline = the table above; default mode `shadow`
logs decisions without altering live choices until promoted to `enforce`), keeping the Claude
pair reviewer hard floor (`claude-opus-5-6`, effort `high`) and never auto-restarting an active
main session mid-turn. OpenAI task sessions run the stage models of `pair.py`, and their
subagents keep the user's config. A subagent of any OpenCode session runs on its parent's
provider: the `provider-follow` server plugin picks its model from that table. Known limits: a
single-agent Google session without a pair has no task overlay, so OpenCode titles it with the
user's own `small_model`; a re-open that keeps the reviewer session refuses another `--provider`.
