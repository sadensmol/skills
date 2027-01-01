# skills — repository rules

**This repository is PUBLIC.** It is the source of truth for the skills used by
Claude Code, Codex, OpenCode and Antigravity, and it also carries a Claude Code plugin
(`plugin/`) for the hooks, which the other harnesses cannot install.
Everything committed here is world-readable, forever, including git history.

Therefore every file in `skills/`, `agents/`, `commands/`, `harness/` and `plugin/` must be **generic**: usable by
a stranger who has none of the author's workspaces, machines, accounts, or tools.
Workspace-specific knowledge lives in the private namespace repositories, never here.

Layout and install instructions are in `README.md`. Two rules follow from the
layout and are easy to get wrong:

- A skill's frontmatter `name` carries its namespace (`name: sadensmol-router` in
  `skills/router/SKILL.md`), because Codex, OpenCode and Antigravity have one flat namespace.
- `plugin/` holds no `skills/` and no `agents/` directory. Anything there is copied
  into Claude Code's plugin cache at install time, so it goes stale; skills and agents
  are linked from this repository instead, and the plugin carries only hooks.

## 1. Never commit secrets

Not now, not "temporarily", not in an example.

- No tokens, API keys, passwords, cookies, session ids, private keys, `.env`
  contents, or `kubeconfig`/`sops` material.
- Reference secrets **only by env-var name** (`$JIRA_API_TOKEN`, `$SLACK_TOKEN`).
  Show the shape (`ATATT3x…`), never a real value.
- Skills must never echo, print or log a secret. A skill that sets up a secret moves it
  unseen into its target (clipboard or file → pipe → an env file with mode 600), as
  `sadensmol-slack` → *Set up a Slack app for a bot* step 5 does. The user types only
  their own password or 2FA code.
- Placeholders only in examples: `you@example.com`, `yourorg.atlassian.net`,
  `<LIST_ID>`, `<paste your token>`.
- A leaked secret is not fixed by a follow-up commit — it stays in history. Rotate
  it, then rewrite history.

## 2. No workspace-specific knowledge in `skills/`, `agents/`, `commands/`, `harness/` or `plugin/`

The full layer model — dependency direction, hooks, where a rule goes, how a workspace skill
pairs with a generic one — is the `sadensmol` skill. Load it before any skill edit.
A workspace is one company context (its own Linear and Slack workspace and `.workspace/`
folder); a project is a project inside a workspace.

A `sadensmol-` skill is the **generic layer**. It must not contain:

- Workspace, company, project, repo, or service names.
- Workspace names, plugin namespaces of private workspaces, or branch/issue prefixes
  (`ABC-\d+` as a *pattern* is fine; a real workspace's prefix is not).
- Tracker sites, team names, status names, CI workflow names, environment names.
- Domain vocabulary that identifies the business (entities, currencies, partners).
- Repo layout facts ("workspace X is single-repo, workspace Y is multi-repo").

No exception, not even for the author's own workspace. A defaults section reads every workspace
fact from the workspace registry (`.workspace/`). The `sadensmol` skill owns that model: see its
*Defaults come from the workspace*, *Hooks* and *Where does a rule or learning go?*.

**Secrets, settings and personal data never enter this repository.** MCP server names and
settings, tokens, emails, full names, user ids and home paths belong in the workspace's local
`.workspace/` folder (never committed, mode 700), next to the workspace's own folders.
Skills read them from there at runtime.

Write `<workspace>` / `<workspace>-task` / `<workspace>-<workspace>` instead. If an example
needs a name, invent a neutral one (`acme`, `myproject`, `org/…`).

**Dispatch, don't special-case.** A top-level skill resolves which workspace skill to call (the
agterm workspace name, then the local, unpublished `~/.agents/sadensmol-router-routes.json`,
which keeps names off GitHub) and forwards the request verbatim. Logic for one workspace goes
into that workspace's plugin, never into an `if <workspace>` branch here.

## 3. No local or machine-specific paths

Never write `/Users/<name>/…`, `/home/<name>/…`, or `~/work/…` — the home directory
layout is as identifying as a username, and `~/work` is a leak just like the absolute
form. Resolve values at runtime, in this order:

1. **Derive** — from the cwd (walk up to the marker directory), `$HOME`,
   `command -v <tool>`, `git rev-parse --show-toplevel`.
2. **Env var**, override first: `TOOL="${TOOL:-$(command -v tool || echo "$HOME/.local/bin/tool")}"`.
3. **Ask the user.** Never guess a path.

Do not invent a new contract for the workspace plugins to satisfy just to obtain a
value ("every workspace skill must declare X"). Either derive it generically, or hand
the whole request to the workspace skill and let it do the work with its own knowledge.
The generic layer routes; it does not interview.

Acceptable, because they are conventions rather than identities: `$HOME/.local/bin`,
`~/.claude`, `$CLAUDE_PLUGIN_ROOT`. Remember shell state does not survive between
`Bash` calls — repeat a resolution snippet in each command instead of relying on an
earlier assignment.

## 4. Before every commit

Run the sweep, and read the hits — do not trust a clean exit code alone:

```bash
grep -rnE '(/Users/|/home/[a-z]|~/[A-Za-z])' skills/ agents/ commands/ harness/ plugin/   # local paths
ws=$PWD; while [ "$ws" != / ] && [ ! -d "$ws/.workspace" ]; do ws=$(dirname "$ws"); done
grep -rniE -f "$ws/.workspace/private-names.txt" skills/ agents/ commands/ harness/ plugin/   # other private names
grep -rnE '[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[a-z]{2,}' skills/ agents/ commands/ harness/ plugin/   # emails
grep -rniE '(xoxb-|xoxp-|ghp_|github_pat_|ATATT|AKIA[0-9A-Z]{16}|sk-[A-Za-z0-9]{20,}|BEGIN [A-Z ]*PRIVATE KEY)' skills/ agents/ commands/ harness/ plugin/
git log --all -p -G'(xoxb-|ghp_|ATATT|AKIA[0-9A-Z]{16}|BEGIN [A-Z ]*PRIVATE KEY)' --oneline   # history too
```

The private names are listed one per line in `.workspace/private-names.txt`, never in this
repository. Read every email hit: `you@example.com` is fine, a real address is not. Check
MCP server names by hand too: they belong in `.workspace/`.

Then check the things grep cannot: does any example, failure story, or table imply a
real workspace? A skill that says "this happened — don't repeat" is valuable; write it
without naming who it happened to.

## 5. When a rule gets violated

Fix the **rule**, not just the line. If a workspace name or path slipped into a
`sadensmol-` skill, remove it *and* strengthen the guidance that let it in — the same
hole otherwise reopens in the next session.

## Conventions

- The user decides when to commit and merge. Never commit, push or merge on your own. When
  a task leaves skill changes, end with one line: the skills have uncommitted changes. When the
  user says commit (or merge), do it then, with only the paths of this session (never
  `git add -A`), and list other sessions' dirty paths without touching them.
- "Commit and merge" (or "commit and push") means the commit lands on `origin/main`: push it,
  or merge its PR. Report the pushed SHA or the PR URL. A local-only commit or merge is
  `not done:`. "Commit and merge all" (or "commit all") covers every dirty path of the repo, other
  sessions' included, once the checks pass; without "all" only this session's paths.
- Never edit `.secret-scan-allow` or another guard's configuration without the user's consent.
  When a guard blocks a commit, ask first.
- A skill never names a harness's tool. Write the intent (`fan out`, `run in the
  background`, `ask the user`) and let `harness/<harness>.md` translate it. When a harness
  gains or loses a capability, that file changes and no skill does.
- Agent files need `name` (matching the filename, and kept short — the folder already
  says what they are), `description` and `mode: subagent`.
  Never add `color:` with a named value — OpenCode rejects it and refuses to load any
  config at all.
- `commands/<name>.md` is a short slash-command alias: the filename is the command, the
  body invokes a namespaced skill and forwards `$ARGUMENTS`. **Frontmatter is `description`
  plus `disable-model-invocation: true`** — every harness reads `description`; the second key
  keeps the thin alias out of the model's skill listing (Claude Code, OpenCode skills), and
  the OpenCode command parser and the Antigravity command generator ignore it. A command names a skill,
  never a harness tool, and must never claim a bare name that more than one namespace
  defines (`linear`, `router`); the routers decide those per session. `README.md` →
  *Adding a command* is the procedure.
- Skills are markdown with YAML frontmatter (`name`, `description`); keep the
  description trigger-rich, since it is what routes work to the skill. Quote any
  description containing a colon followed by a space — unquoted, it is invalid
  YAML and tools skip the skill silently.
- Prefer editing an existing skill over adding a near-duplicate one.

# Repository instructions

- Classify every completed-thread reply by intent before changing an issue or run; questions, status requests, and reminders never automatically create bugs or reopen work.
- Monitor every active Autopilot run and its worker progress; ping stalled coordinators, confirm recovery, and escalate failed recovery without disturbing valid waits or running proofs.
- Count a live command under a run's worktree whose CPU time keeps growing as run progress in every harness, never the session program or its inbox waiter; keep the thirty-minute read-only liveness audit for commands whose CPU time does not grow.
- Apply local document approval to verified changed protected content and its assets; unrelated page maintenance needs no article approval, and unknown scope must fail closed.
- Limit every Autopilot owner-test session to one hour from its original start; stop expired tests automatically and release resources through the normal guarded lifecycle.
- Owner test requests take priority over development and QA execution; defer local execution as needed, keep model-only planning active, start and verify the requested test first, and keep technical recovery with the control room.
- Treat the owner's closure of an HTML report or companion page as deliberate; never reopen it, or replace it with the same report, unless the owner explicitly asks.
- Never open or restore report/page sessions automatically; require an explicit current owner request and keep closed pages closed.
- Record every reported test bug and answer it in the owner's chat promptly; queue Fix until pending reports are classified, and never tell the owner no bug exists while their reports await processing.
- Run automated browser and visual QA headlessly in the remote run environment for both harnesses; never request a host session for those checks.
- Remove actionable Slack controls when a run ends; failed card updates must remain repairable without reopening work or discarding review details.
- Never pause model-only planning in Claude Code or OpenCode except during a verified critical device emergency; reserve resources only for actual local execution and record its real phase.
- Within equal project and issue priority, schedule by the tracker issue creation timestamp, oldest eligible issue first; never substitute issue numbers, phase, run-start, restart, or resume time.
- Finish unfinished higher-priority projects before admitting lower-priority project execution; enforce this project barrier independently of spare capacity while preserving active proofs, owner tests, and model-only planning.
- Preserve explicit project priorities across restart, migration, and synchronization; defaults or older replicas must not silently overwrite owner-set values.
- Keep non-secret project Autopilot policy in the project's version-controlled `.autopilot/` directory; keep credentials, machine paths, and runtime state local.
- An issue-specific priority request must not change another project's durable policy; require explicit project-change intent and audit every project-priority mutation.
- Check every active session and dependency at the ten-minute stuck check and after events; immediately release cleared handoffs through native admission and verify the same worker starts or resolve the exact refusal.
- Keep one native ten-minute control-room reminder beside the inbox waiter, never a faster one; on each wake recover stuck runs or cleared handoffs, else end the turn with no chat text and no subagent.
- Clean the control-room context after each finished request: end the turn so the idle session is compacted, and do long work in a subagent.
- Authenticate existing native Markdown full-review rejections for fixture replacement; preserve their reports and the same native QA and reviewer lineage.
- Keep Go source compileable between atomic edits; update each file’s imports and dependent code together before concurrent workers run checks.
- Ordinary project or issue priority may reorder admission and safe checkpoints, but must preserve tracked running red proofs and gates in both harnesses.
- Every OpenCode subagent runs on its parent session's provider, with that provider's model for its role; never fall back to another provider inside a session. Cross-harness selection happens at Autopilot run start, clean phase/idle boundaries, and quota stops via `harness/model_eval.py` and `autopilot switch-harness`.
- Keep Autopilot gates fast through native parallel tests and scoped repeat checks; measure live wall time without weakening proof, coverage, or admission.
- Run Autopilot assertion-red checks on the base only for owned, selected red cases, without coverage or a whole-suite fallback; keep retained, fixture, and head verification unchanged.
- Run work on the Google provider through the Antigravity CLI (`agy`) by default and as the tie-breaker in cross-harness Autopilot evaluation; keep OpenCode's Google provider in place as a fallback when Antigravity is low or clearly outscored.
- Follow `sadensmol-tests` in the Autopilot gate and agents: allow lower test counts with named deletions while blocking new skips, cap diff-coverage at 80% (50% for manual-QA), report mutation as a non-blocking diagnostic on configured critical modules, and track QA ownership per test inside feature test files.
- Re-escalate blocked Autopilot runs with no open ask or Linear blocker while resumes remain below the cap, and auto-start unblocked Backlog and Todo Linear issues of served projects in scheduling order.
- Use only the official WhatsApp Business Cloud API for WhatsApp channels; never automate a normal WhatsApp account.
- Keep Slack the main Autopilot channel; store each project's other channels in its local workspace registry.
- Send general run events to every channel of the project; send each answer only to the channel where the owner asked.
- Reuse the shared voice transcription and speech service for chat voice input and output.
- Keep channel behavior shared across Claude Code, OpenCode, and Antigravity.
- Treat a test thread's Fix command as approval for every report in that thread; close all report controls, update its existing task, and invalidate affected planning and downstream work before continuation.
- The Mac owns Autopilot remote row restoration; every `autopilot remote` start must restore and verify live run rows and companions before reporting success.
- Keep every Autopilot run safe to close at any moment: each mission records a checkpoint per finished sub-step and a restart resumes from it, and red proofs and gates survive their session and answer the next request at the same SHA.
- Autopilot is fully autonomous: no run or control-room session asks the owner to choose, approve or push; only a critical business-logic question goes through `autopilot ask`, and a hook refuses the harness question tool inside run worktrees in every harness.
- Fix routine QA failures inside Autopilot; never wait for owner approval to repair test setup or renew proof without changing its assertions or acceptance criteria.
- Record a local review approval only from a person for the exact reviewed commit and digests: an Approve click (the Slack button or the review page), or the owner's explicit approval reply in the run thread that the control room records with the owner-only `local-review-approve` verb after the service verifies it; never infer approval from a reaction or a vague reply, and never let a run session record it.
- Keep a local review page open until a decision, a draft change or the run end; a closed tab never dismisses it, and a broken link is reposted once with its buttons.
- Slack is the main channel of the Autopilot service; Telegram is a secondary text and voice channel, and adding to it never changes Slack behaviour.
- Accept Telegram messages only from allow-listed sender ids in chats that a project maps in the workspace registry; ignore every other message without a reply.
- Continue an Autopilot role worker only while its prompt cache is warm (the measured window of its harness); otherwise start a fresh worker of the same role from its checkpoint, last report and `PLAN.md`, in Claude Code, OpenCode and Antigravity.
- Every GitHub token is a fine-grained personal access token for only the named repositories, with minimum permissions; never a classic token or a widened `gh` OAuth scope.
- Only a verified owner action records a document-review approval: the service refuses approval verbs from run worktree processes and accepts a stored approval only when its own record of the owner action matches, in every harness.
- When the Autopilot box lacks a permission, ask the parent session to grant it for good (one fine-grained token per repository, which it creates with its browser tools); never ask it to do the one action, and never send the owner a setup step.
- Resolve and merge Autopilot PRs of one repo from the lower PR number to the higher one; stack a new PR on the newest open PR's branch by a merge (never a rebase), and say in Slack which PR merges first.
- Merge ready Autopilot PRs of one repo as one batch, lower PR number first: every merge but the last carries `[skip ci]` in its merge commit, so the post-merge build runs once, after the last merge; a fresh merge waits at most a 2-minute batch window, and only while an open PR sits above it.
- Resolve an Autopilot conflict with a smart catch-up merge only: no implementation round, no full test suite and no new review; the light merge gate (build plus the tests of the resolved packages) is enough, then push, merge and deploy.
- Keep the full Autopilot service test suite within five minutes and code coverage at or above 80%; remove duplicate cases and use fast fakes.
- Never grind on an Autopilot run that cannot finish now: set it aside (`autopilot aside`) for 8 to 24 hours when the cause looks temporary, or until the owner replies when only the owner can clear it; a run set aside holds no project barrier, QA lane place or session, and the next eligible task goes on.
- Announce every new Autopilot run (key, title, session, project) to every other active run session through its inbox, and give the new run the list of the other active runs; overlap alone never makes a run wait, only a missing result does, through the control room.
- Every Slack card close backs off per card with a pause that survives a restart, and stops after a fixed number of failures with one warning and one control-room fault; no Slack write ever retries in a fast loop.
- A gate or red proof refused with exit 76 always leaves a recorded pause that the service resumes, also across an owner test; the stall watch resumes a run whose last step got exit 76 with no pause.
- Autopilot freezes stop only the affected run's verified execution processes, never harness daemons, agent programs, or another run's tools.
- Autopilot records each process before stopping it; startup and health resume verified stops that no current freeze covers, without signaling a reused process ID.
- Count only review loop-backs caused by blocking review findings; a catch-up merge after a review that passed at HEAD never consumes the review loop cap.
