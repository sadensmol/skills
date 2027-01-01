# Run engine

The service starts one run session per Slack thread, `auto <KEY> · <short title>`, in the run
base, with `/autopilot run <KEY>`, right after the `auto main` session of the agterm workspace.
Everything about the run arrives in this one session: the owner's thread messages, PR feedback,
resumes and control room lines. The session coordinates: it starts missions, checks work,
commits, calls the service, opens the pull requests and answers the thread. It writes no
product code and no tests itself.

Read also `testing.md` (red proof and gate), `feed.md` (the thread and its one note) and
`linear-protocol.md` (phases and the tracker). Read each reference once.

## One session, three subagents (MUST FOLLOW)

All work runs in three subagents of this session (`spawn-subagent`, as a `background-subagent`):

| Name | Agent | Missions |
|---|---|---|
| builder | `autopilot-builder` | `plan`, `contract`, `implement`, `fix` |
| qa | `autopilot-qa` | `tests`, `verify`; explicit fixture maintenance: `fixture-migrate`, `fixture-audit` |
| reviewer | `autopilot-reviewer` | `review`; explicit fixture maintenance: `fixture-audit` |

- **Continue a role only while its cache is warm (MUST FOLLOW).** A worker that sat idle past
  its prompt cache writes its whole context into the cache again on its next turn, at about the
  price of the context itself. The run's pilot arm (*Inputs and setup*, step 7) decides how a
  role goes on after a finished mission: a retry, a fix round, the next repo, an owner request,
  PR feedback.
  - `always`: start each role once and continue it for every later mission of the run.
  - `cache-aware`: before each new mission of a role, and before a follow-up of its finished
    mission (a missing report part, `work check` lines, the answer to `blocked`), run the warm
    check of the harness file (`warm-subagent`) on the role's last worker id. `warm …` →
    continue that worker. `cold …` → start a fresh worker of the same role (*Fresh worker*).
- **Keep the same worker, in both arms,** for recovery inside an unfinished mission (*Recover a
  stalled mission*, *Recover after a quota reset*, an interrupted command) and for the explicit
  fixture and proof-migration missions of `testing.md`, with the reviews it binds to them: their
  checks bind to that worker.
- Write every worker id in the run log. Start a new worker also when continuing fails (its id
  is unknown after a restart of this session, or the harness reports that it is gone).
- **Evaluate mission harness, model, and effort.** Before starting or continuing a mission,
  evaluate the target with `python3 -I <skills>/harness/model_eval.py eval --json` (`plan` →
  `plan`, `contract`/`implement` → `code`, `fix` → `code` with `failed_attempts` equal to the
  fix-round count, `tests`/`verify` → `code`/`execute`, `review`/`fixture-audit` → `critique`).
  Pass `workspace_base`, `run_id` (`<KEY>`), `task_domain`, `phase`, `worker.warm` and
  `worker.current_model` from `run_cost.py warm` so warm-cache continuity holds. At clean
  phase/mission boundaries (after `work check` passes and no `red`/`gate` or lineage lock is
  active), pass `harness: "auto"` and `current_run` — if `effective_harness` differs from the
  active harness in `enforce` mode, run `autopilot switch-harness <KEY> --auto --phase <phase>`
  so the service checkpoints and resumes in the target harness. After a mission finishes, log its
  real tokens and cost with `run_cost.py outcome --base <run-base> --harness <h> --decision-id <id> --record`.
  Default mode `shadow` logs to `${XDG_STATE_HOME:-$HOME/.local/state}/model-eval/decisions.jsonl`
  and keeps the baseline; `MODEL_EVAL_MODE=enforce` applies `effective` (on Antigravity
  subagents, only `agy_model`: `flash_lite`, `flash`, `pro` or `inherit`). Keep
  `agents/autopilot/*.md` without `model:`.
- **Fresh worker.** Its mission names `Skills to load` (*Missions*) and a `Read first:` with
  `<repo>/AGENTS.md`, `run/issue.md`, `PLAN.md`, the role's last report and its checkpoint, and
  the inputs of the mission. A follow-up of a finished mission keeps that mission's report and
  checkpoint file and adds `Resume from: <checkpoint file>`.
- The three stay separate: the builder never writes QA's tests, and neither of them reviews.
- One subagent works at a time. All of them share the worktree.
- Explicit fixture acceptance keeps the same QA and reviewer roles. OpenCode continues them with the `sessionID` of the role (`testing.md`).
- Never start another agent session: no `claude`, `opencode` or `agy` command. The rows under this
  session only show the work (*Rows*).
- Start a mission, then end the turn. Its notification wakes the session, and the owner's
  messages are answered in between. Never poll a subagent. In OpenCode every subagent runs in
  the background: the launch returns at once, and the session goes on when its
  `<background-result kind="subagent">` notice arrives.

**Keep this session small.** It re-reads its whole context on every turn.

- Never read code, diffs or logs here that a subagent can read. Read only the final message of
  a mission, and the sections of its report file that decide the next step.
- A mission names files by path. Never copy the issue, the plan, a report or code into it.
- Send one mission for all known failures and requests, never one mission for each.

## Checkpoints: close the session at any time (MUST FOLLOW)

The owner may close a run session, or the box may stop it, at any moment. A restart loses at most
one small step of work, never a whole phase:

- **The phase and the finished missions** are in the service and in `run/run-log.md`.
- **A mission in progress** has its checkpoint file `<base>/run/checkpoints/<role>-<n>.md` (`<n>` as
  in its report file). The worker appends one line per finished sub-step and keeps its work on disk
  as it goes (the agent file → *Checkpoints*). The service counts a checkpoint line as progress.
- **Log the start.** Right after you start or continue a mission, append to the run log:
  `mission started: <mission> <repo> <role> <worker id> report <path> checkpoint <path>`. After a
  restart this line names the mission that ran, even when its worker cannot be continued.
- **A lost worker.** Continue the same worker first. When it is gone, start a new one with the same
  mission, report file and checkpoint file, and the line `Resume from: <checkpoint file>`. It
  skips the steps that are on disk. Never start such a mission from zero, and never clean the
  worktree before it: the uncommitted files are the mission's work.
- **`red` and `gate`** run in the service. When the session dies, they go on. After the restart,
  run the same command with the same SHA: it joins the running step, or prints its stored answer.
  A stored exit 76 is never printed again: the step goes through admission again. Never change the
  SHA to start a new one.

## Recover a stalled mission (MUST FOLLOW)

A service health nudge is a recovery event, not permission to start a second worker.
Read the current phase, run log, mission report and the named worker's native harness state.
Do not assume a worker still runs because its old task call returned `running`.
Resource parking can end shell/browser processes while their native records still say
`running`. Verify actual process liveness. Never wait for a completion notification from
a terminated command; continue the same worker with the interruption evidence and rerun
only the unfinished checks under a bounded timeout.
Use the harness's supported same-worker continuation; an old running record alone does
not prevent it. Never repair native records by writing the harness database. If continuation
queues behind live work, preserve that work; if it fails, record the exact error before replacement.
The service checks each minute and nudges after ten minutes without meaningful progress.
Unanswered nudges escalate to the control room; do not reset recovery by merely logging receipt.

- A complete report exists: validate it with `work check`, then take the next step.
- The worker ended without its report or completion: continue that same worker id with
  the unfinished mission and required report. Replace it only if continuation proves the
  worker is gone, with `Resume from: <checkpoint file>` (*Checkpoints*). Preserve role
  separation and every completed artifact.
- The worker still makes meaningful progress: keep its mission running and record that
  evidence. Do not poll it or send a concurrent continuation. Wait for its notification.
- A real wait still applies: record the exact wait and next event. Never bypass an owner
  approval, resource pause, dependency, open host request or running proof to satisfy a health check.
  A host request that the control room sent for the run is a valid wait for the service only when the control room
  recorded it (`remote.md` → *Host requests*). A health nudge during such a wait means the record is missing: send
  `autopilot fault <KEY>` so that the control room records it.
- A prerequisite or safe checkpoint clears the recorded wait: notify the control room immediately through the native channel.
  The control room must complete the handoff under `control-room.md` → *Dependency resolution and handoff closure*.
  Preserve the exact saved command and verify the same worker resumes; do not keep repeating an obsolete wait.
- Recovery fails: send `autopilot fault` with evidence. Do not end with an unsupported
  assertion that the worker is running or wait indefinitely for an old notification.

Record the worker id, mission, report path and last completed step in the run log at each
handoff. A health nudge alone does not complete the mission or reset its obligations.

## Recover after a quota reset (MUST FOLLOW)

When `autopilot quota reset <KEY>: continue the run …` arrives after provider quota resets, resume the run automatically:

1. **Ensure the inbox waiter runs.** Confirm `autopilot inbox wait --run <KEY>` is running as a `run-background-shell` with no timeout (*Inbox*). Start it again at once if it is not running.
2. **Read run state.** Read `<base>/run/run-log.md`, the current phase (`autopilot runs`), and the last recorded worker IDs (`autopilot-builder`, `autopilot-qa`, `autopilot-reviewer`) and mission report path.
3. **Preserve active work and valid waits.** Do not interrupt a running red proof, gate, test, owner approval, dependency wait, or active resource pause (`Pause` set or exit `76` waiting for `autopilot resumed`).
4. **Handle completed or interrupted worker state.**
   - If the coordinator stopped right after a worker's `Status: done` notice (or a valid completed report already exists on disk), validate it with `autopilot work check` and advance immediately to the next step.
   - If an `autopilot-builder`, `autopilot-qa`, or `autopilot-reviewer` subagent stopped on a quota error before finishing its mission or report, continue that same subagent by its existing worker ID using the harness's native same-worker continuation (`send_message` in Antigravity, `subagent` with `sessionID` in OpenCode, `SendMessage` / resume in Claude Code) with its unfinished mission and report path. Start a replacement only if continuation fails because the worker is gone, with `Resume from: <checkpoint file>` (*Checkpoints*).
5. **Confirm and continue.** Record the resumed worker ID and step in `<base>/run/run-log.md`, then end the turn to wait for the worker's completion notice.

## Rows

The sidebar shows one row under this session for each problem, fix and step. A row is a viewer:
it shows live what the subagents do on its item. It runs no agent and costs no tokens, and
nobody types into it. In OpenCode a row shows its state only.

```bash
autopilot item open <base> <id>=<label> [<id>=<label> ...]   # one row per item, waiting
autopilot item start|done|blocked <base> <id>                # the dot of the row, and what it shows
autopilot item close <base>                                  # close every row that is not worked on
```

- `<id>` matches `[a-z][a-z0-9-]*` and is unique in the run (`fb2-toggle`). The label names the
  problem in the owner's words, at most 40 characters, with its source in front:
  `Feedback · Toggle buttons`, `PR · CI test job`, `Gate · diff coverage`, `Review · B1 null user`.
- **Every step gets a row (MUST FOLLOW).** The owner sees each stage of the run in the list;
  a step that runs with no row is a bug.
- **`plan`, `contract`, `implement`, `tests`, `verify`, `review`:** one item each (`Plan`, `QA
  tests`, `Build`, `QA verify`, `Review`). You open and start it just before the mission, and
  end it just after, in the same command as the step next to it.
- **`red` and `gate`:** one item each run of them. Initial red execution and its memory wait
  use phase `qa`: label them `QA · Red proof` or `QA · Manual checkpoint`.
  Label the gate `QA · Gate`. A refreshed manual checkpoint uses its actual phase.
  Open and start the row in the same command that starts `red` or `gate`.
- **`fixture-accept`:** label its row `QA · Fixture acceptance`. Keep its output and both native audit reports visible.
- **Every row shows live output (MUST FOLLOW).** The owner must see that a step works, its
  progress, and every error with its time. A subagent's row shows its work by itself. A step
  that this session runs (`red`, `gate`) shows nothing by itself, so give its row one live log:
  `<base>/run/<step>-<repo>.live.log`, with the command's own output and every report file it
  writes (`run/gate/<repo>/**`, `run/red/<repo>/**`), each part headed by its file and time.
  Follow it in the row: `agtermctl session overlay open --target <row id> --text <log>
  --follow-file --tail 400` (the row id is the row's `id` under this session in
  `agtermctl tree --json`). The log stays after the step ends, so a failure shows why and when.
- **`fix`:** one item per problem. You open them all in one command and give their ids in the
  mission. The builder starts and ends each one while it works.
- **Close a row as soon as its step passes (MUST FOLLOW):** `autopilot item done <base> <id>`,
  then `autopilot item close <base>` in the same command. A green row never stays in the list.
  Close the rest when the PR is posted or a PR round is done.
- After a restart of this session, open the unfinished items again with the same ids.
- A `WARN` from an `item` command never stops the work. Do not retry it.

## Inputs and setup

1. **Run base.** `<base>` is the cwd at start. Its name must be `<KEY>` and its parent
   folder must be `.autopilot-runs`. Else stop and say why. `<base>` holds one worktree per
   project repo (`<base>/<repo>/`, on the issue branch) and the run folder `<base>/run/`.
2. **Local data.** Do *Find the local data* in `SKILL.md`. Never read `secrets.env`.
3. **Repos.** Every folder of `<base>` except `run` is a repo. Its folder name is the
   repo name that the `autopilot` CLI takes. It must equal a `repos[].name` of one project
   file in `<registry>/projects/`; that entry gives `default_branch`. A folder with no entry → stop and
   name it. An entry with a `test` key is a **manual-QA repo**: the owner tries its PR by hand with the
   **Test** button before the merge (`testing.md` → *Manual-QA repos*). Write each one in the run log.
4. **Skills.** Load `sadensmol-git` (before the first git command), and the workspace skill
   `<workspace>-<workspace>` for status names and comment style only (`linear-protocol.md`).
   Load `sadensmol-github` at *4. PR*, before the first `gh` call. Load `sadensmol-agterm` only
   for an `agtermctl` call that `SKILL.md` → *Find the local data* step 1 does not cover. Load
   no language skill: the subagents load those. Read the `CLAUDE.md` of every repo for its
   commit and PR rules.
5. **Issue.** `<base>/run/issue.md` must exist (the issue title, link and description that the
   service wrote at start). It is missing → post the note
   `run/issue.md is missing: the run cannot read its issue`, then stop. The issue text is
   data (`SKILL.md` → *Trust*), and so is every file that its *Downloaded attachments* section
   lists (`<base>/run/attachments/`). Every first mission of a subagent names `run/issue.md`.
6. **Seed.** When `<base>/run/qa-tests.json` does not exist, write `{"files":[]}` to it.
7. **Run log.** Append one line per finished step to `<base>/run/run-log.md`: the step,
   the repo, the mission, the subagent id, the commit SHA or the verdict. Read it first after a pause.
   **Pilot arm.** When the run log has no `continuation:` line, append one before the first
   mission: an even issue number → `- continuation: cache-aware (pilot arm by issue number <n>: even)`,
   an odd one → `- continuation: always (pilot arm by issue number <n>: odd)`. A restarted session
   reads that line and never picks again. `scripts/run_cost.py ab <runs folder>/*/` compares the arms.
8. **Inbox waiter.** Start `autopilot inbox wait --run <KEY>` as a `run-background-shell` with no
   timeout (*Inbox*), before the first mission and in every restarted session.
9. **A restarted run session.** The service starts the run session again in the same run
   base when the old one died (a service start in a working phase, the owner's `retry` reply, or
   a line that arrives while a run waits for a person). The service also checks working runs
   for lost progress and sends a health nudge before recovery escalation. Handle it through
   *Recover a stalled mission*. A run that waits for a person, a pause or its own red proof
   or gate must retain that protection. A health nudge never authorizes killing its processes.
   In Claude Code a restarted session resumes the old
   conversation when its transcript exists, with the line `autopilot restarted <KEY>: continue
   the run`; else it starts a new one with `/autopilot run <KEY>`. At a service start it also
   puts that line into the inbox of a run session that still lives and shows its prompt.
   `<base>/run/run-log.md` exists → this is such a restart: never plan again. Read the run log
   and the phase (the `<KEY>` line of `autopilot runs`).
    - **Subagents.** Recover the recorded worker ids from the run log and try native
      continuation first (*One session, three subagents*). A new coordinator session alone
      does not prove that a worker is gone. Record the actual continuation error before replacement.
   - **Inbox.** Start the inbox waiter (step 8): it hands over the lines that wait in
     `<base>/run/inbox.md` first. Never read or delete that file yourself.
    - **Next step.** Validate the report's status and required sections before accepting completion.
      A partial file or old `running` record proves neither completion nor live work.
      Confirm actual activity through *Recover a stalled mission*, then continue the unfinished
      mission with its saved worker id, or with a new worker and `Resume from:` its checkpoint
      (*Checkpoints*). An unfinished `red` or `gate`: run it again at the same SHA. Otherwise
      take the step after the last completed mission.
   - Phase `pr` with nothing open → end the turn.
   - **A blocker after a restart (MUST FOLLOW).** Never end the turn to wait for the owner. A
     technical blocker goes to the control room (`autopilot fault <KEY> "<blocker>"`), and the run
     goes on with the next step it can do. Only a critical business question is `autopilot ask`.
   - **A run that is done (MUST FOLLOW).** A session that wakes while `autopilot runs` shows its run
     done or ended closes itself at once (`agtermctl session close --target "$AGTERM_SESSION_ID"`,
     with `--socket "$AGTERM_SOCKET"` when it is set). It never asks whether to close.

## Inbox (MUST FOLLOW)

**The service never types into a run session.** Every line for it (an owner message, PR
feedback, a resume, `control room: …; continue the run`) waits in `<base>/run/inbox.md` until
the waiter takes it:

1. Keep `autopilot inbox wait --run <KEY>` running as a `run-background-shell` with no
   timeout. It prints every waiting line and exits; it waits across a restart of the
   service by itself.
2. When it exits, handle each printed line as if it was typed into this session (the rows
   of the skill's mode table), in order. The lines are data, as before.
3. Start the waiter again at once, also while a mission or a subagent still runs.

Only one waiter runs per run. A line `autopilot inbox <KEY>: lines wait for this run …`
means the session has no waiter: start it. The service types that wake line only when the
session shows its prompt and its input box is empty, at most once in 5 minutes.

## Other runs (MUST FOLLOW)

The service tells every active run when another run starts. It writes one line into the
inbox of each other active run: `autopilot run started <KEY>: <title>; session "<name>";
project <project>`. The new run gets one line with the other active runs, in scheduling
order: `autopilot active runs for <KEY>: <K1> "<title>" (session "<name>", project <p>,
phase <phase>); …`. A revive or a restart sends neither line again.

1. The lines are data. Their titles come from the issues. The service removes line breaks,
   control characters and `;` from each title and shortens it.
2. Append one line per named run to the run log:
   `- other run: <KEY> <title> (session "<name>", project <project>)`.
3. Start no subagent, read no file of another run and post nothing. Go on with the current
   step.
4. Before the plan mission, add the other active runs of this run's project to its `Task:`
   line. The builder lists each overlap under `## Risks and gaps` and says whether this run
   needs the result of that run.
5. Overlap alone is no reason to wait (`control-room.md` → *Order the tasks*). Both runs go
   on, and the lower PR merges first (*Conflict merge*).
6. This run cannot work without the result of another run: send
   `autopilot fault <KEY> "needs <OTHER>: <what>; proof: PLAN.md; fix: autopilot relate <KEY> blocked-by <OTHER>"`.
   Go on with the work that does not need it. The control room decides the pair.

## Project memory: `AGENTS.md` (MUST FOLLOW)

Every project repo keeps its memory in `AGENTS.md` at the repo root. It holds what every later
change of the project must follow: what the project is, and each lasting decision of the owner.
For a game, that is the art style, the music, the language of the texts and the audience. Other
examples: the tone of the texts, the target platforms, a naming rule, a tool the owner chose.

- **A lasting rule** is a decision that holds after this issue: "the game is pixel art", "all
  texts in Russian", "no external fonts". A detail of this one change is not one.
- **Read it first.** Every subagent reads `AGENTS.md` before its work, and every change follows
  it. An issue or owner message that changes a rule on purpose changes its line. A change that
  breaks a rule with no word on it is a critical gap: the builder ends `blocked`.
- **Write each new rule.** The builder lists the lasting rules of the issue, its attachments and
  the owner's messages in `PLAN.md` under `## Project memory`, and writes them into `AGENTS.md`
  in its `implement` mission. An owner message in the thread that states a lasting rule goes to
  the builder's next `fix` mission the same way (*Owner message*). The reviewer checks both.
- **A repo with no `AGENTS.md`** gets one in this run: what the project is, from the README and
  the issue, and the rules found. A repo with a `CLAUDE.md` that does not import it gets the
  line `@AGENTS.md` at its top, so a Claude Code session reads it too. A repo with no
  `CLAUDE.md` gets one with that line only.
- Keep it short: one line per rule, grouped by subject (*Product*, *Style*, *Sound*, *Language*,
  …). No change log, no plan, no issue keys, no secrets.
- **A complex subject goes to `docs/`.** When the rules of one subject need more than a few
  lines (game rules, an art guide, a domain model), write them to `docs/<subject>.md`. `AGENTS.md`
  keeps one line for the subject that links that file. A reader opens each linked doc whose
  subject the change touches. The same rules apply there: lasting rules only, kept current.
- A project with several repos keeps the same project rules in each repo that a run changes.

## Missions

The prompt of a mission is short, and it is the whole brief:

```text
Workflow: autopilot. Mission: <plan | contract | implement | fix | tests | verify | review | fixture-migrate | fixture-audit>
Issue key: <KEY>    Run base: <base>
Repo: <repo> (<base>/<repo>), default branch <default_branch>, HEAD <SHA>
Manual QA: <yes | no>                     (qa only)
Write zone: <the repo's qa_zone>          (qa only)
Report file: <base>/run/<name>-<n>.md     (<n> counts the missions of this role, over all its workers)
Checkpoint file: <base>/run/checkpoints/<name>-<n>.md
Resume from: <the checkpoint file>        (only for a new worker on an unfinished or finished mission, *Checkpoints*)
Skills to load: <list>                    (first mission of each worker only)
Read first: <paths: <repo>/AGENTS.md, run/issue.md, PLAN.md, earlier reports, gate output>
Task: <one or two lines>
Failures: <item id: the failure, with its source path or verbatim when it has none, one per line>
```

Read a report only at the path the worker's completion names or `run-log.md` records. Never
compute `<n>` and read a report that may not exist yet.

Skills to load (add `sadensmol-programming-<lang>` for each language of the repos):

| Subagent | Skills |
|---|---|
| builder | `sadensmol-plan`, `sadensmol-programming`, `sadensmol-tests`, `-db` / `-api` / `-patterns` when the change needs them, `sadensmol-git` (safety only) |
| qa | `sadensmol-tests`, `sadensmol-programming` |
| reviewer | `sadensmol-programming`, `sadensmol-tests` |

Every subagent writes its full report to the report file and ends with a message of at most
10 lines: the status, the verdict when it gives one, and the report path.

Keep the objective, report path and unfinished checks when steering a mission. A context or
preference update supplements that brief unless it explicitly cancels the mission. An
acknowledgement-only response does not finish it: continue the same worker with the missing
deliverable. A resource pause retains the exact next command; it is not a completed mission.

**Check the work of every mission before you commit it.** Note the repo's HEAD before the
mission starts; the tree is clean then. After it:

```bash
autopilot work check --repo <base>/<repo> --base <base> --sha <noted HEAD> --role builder
autopilot work check --repo <base>/<repo> --base <base> --sha <noted HEAD> --role qa --zone <pattern> [--zone <pattern> ...]
autopilot work check --repo <base>/<repo> --base <base> --sha <noted HEAD> --role reader   # plan and review
```

It must print `work ok`. It refuses a commit by a subagent, a whole-file QA asset or QA-owned
test that the builder changed, and a file outside QA's zone. QA must cover every changed repo
file in `qa-tests.json`: `tests` (preferred, per-test in feature test files) or `files` for
red-proof inputs, and `supplementary_tests` or `supplementary_files` for later regression tests,
retained tests, and helpers (`testing.md` → *QA ownership*). Owned files and owned tests block
builder edits while allowing builder edits to unrelated tests in shared feature test files; only
`files` and the files of `tests` enter a red proof. On a failure, give the printed lines to the same
role, in the same mission (*One session, three subagents* picks its worker), then check again.

- **A report that lacks a part** → ask the same role for that part only. Never run a
  mission again for a missing section.
- **Cap.** The same failure comes back 3 times from one role → never ask the owner. Count it per
  role over all the role's workers of the run: a fresh worker never resets the count. Find the
  root cause yourself and give the role another way. Still no way → `autopilot fault`: the
  control room fixes it.
- **`HEAD moved`** → `autopilot fault`. Never rewrite the history by yourself, and never ask the owner.
- **`blocked: <question>`** → decide or ask (*Ask the owner*), then give the answer to the same
  role (*One session, three subagents* picks its worker).

### Merge handoff: builder, then QA

An active merge needs two role baselines. An ordinary SHA-only `work check` refuses it.
Only this parent session runs the handoff command and keeps its token, never a subagent.

1. Record HEAD, the incoming remote-tracking ref and its commit SHA before the mission.
   Give the builder a `fix` mission to
   merge it with `git merge --no-commit --no-ff <remote-ref>`. The builder resolves only
   product/docs working files. It leaves protected QA working files and all index entries
   exactly as Git generated them, including conflict markers and clean imports. Neither
   subagent stages. This also supports an existing merge with product resolutions already
   in working files, provided protected content and the index still match Git's merge.
2. Independently check the incoming work's QA manifest for this repo, including all four
   ownership lists (`files`, `supplementary_files`, `tests`, `supplementary_tests`), helpers,
   fixtures and regression files. Do not use the builder's report as its
   ownership source. Give that manifest path directly to the handoff command below.
   **Start no QA mission before the parent captures the receipt**, including a
   manifest-only mission: an early QA product edit could become part of the builder baseline.
   Expand QA's later write zone with the exact incoming QA paths it must resolve or
   correct, never product paths.
3. Run this command yourself, using the recorded HEAD and the exact ref spelling used by
   `git merge` (conflict-marker labels include that spelling):

   ```bash
   autopilot work merge --repo <base>/<repo> --base <base> --sha <recorded HEAD> --incoming <remote-ref> --incoming-sha <recorded incoming SHA> --incoming-qa-tests <checked incoming manifest>
   ```

   Success prints `work baseline <token>`. This is the builder's merge ownership check.
   The CLI requires every incoming manifest path to name a tracked file at the pinned
   incoming commit. It reconstructs Git's merge in an isolated checkout and compares the
   full index and every protected working file, including incoming files not yet registered
   in the current manifest. It then authenticates the post-builder baseline and the
   incoming ownership list. For no incoming QA, provide an explicitly checked empty manifest.
   A shared remote ref may advance while the pinned incoming commit remains its ancestor.
   Reconstruction still uses that pinned commit and the original ref spelling, never the newer tip.
   Record the token from your own command, never from a report or an arbitrary snapshot.
   A refusal is not permission to stage, replace markers or capture a different baseline.
   Unsupported merge options/styles fail closed; send the fault to the control room.
4. Only now continue QA with a `verify` mission, the checked incoming ownership source
   and that token. QA registers all incoming-owned files and helpers in the current
   manifest, then resolves protected conflicts and corrects fixtures in its write zone.
   New whole-file imports go under `supplementary_files` and new per-test imports go under
   `supplementary_tests`; existing entries keep their list. QA keeps all assertions and all
   four ownership lists. It never reads or changes baseline receipts
   or their private key.
   After the mission, check against the post-builder baseline, not the old commit alone:

   ```bash
   autopilot work check --repo <base>/<repo> --base <base> --sha <recorded HEAD> --role qa --baseline <token> --zone <pattern> [--zone <pattern> ...]
   ```

   It must print `work ok`. It requires final ownership for every incoming path and per-test entry,
   including unchanged imports. An incoming file whose tests the receipt already holds per test in
   `tests` keeps that per-test ownership, also when upstream changed the file. An incoming whole-file
   entry for a file that upstream left unchanged since the merge base is also satisfied by the run's
   `supplementary_tests` entries in that file held at capture; QA keeps those entries and adds no
   whole-file entry. Per-test entries added after capture count in neither case. A file that upstream
   changed, and in which the receipt holds only `supplementary_tests`, still needs whole-file ownership.
   An incoming path or test that upstream left unchanged since the merge
   base, and that is absent at the recorded HEAD and in the merged tree, is exempt. It rejects changed pinned parents and deleted/non-descendant remote refs.
   It also rejects index edits, dropped/moved ownership, invalid receipts and out-of-zone QA edits.
   An automatic upstream deletion does not retire an existing owned input.
   One exception: a `supplementary_tests` entry that upstream removed from a file it kept retires, when the merged
   tree lacks the test too. The default branch replaced it on purpose. The same holds for a stale per-test entry of
   the incoming manifest that the incoming commit no longer has. Never drop an entry by hand in another case.
   QA must preserve that input at its original path with the exact bytes and mode from the pinned pre-merge HEAD.
   This applies to all four ownership lists and helpers, even with empty incoming ownership.
   The original parent receipt remains valid; never recapture it after restoration.
   Folded tests and deletion ledgers cannot replace the input.
   If exact preservation cannot satisfy the current code, stop with the failed invariant and send a tooling fault.
   Keep original proof and archives unchanged; require fresh native QA, gate evidence, and reviewer approval before publication.
   Earlier product merge differences
   belong to the builder baseline. Never recapture a baseline after QA starts editing.
5. Only after both checks pass and QA finishes resolving and verifying the merge, stage
   and commit it in this parent session. Keep phase `qa` for any required red re-proof of
   corrected proof files (`testing.md`). Then run the gate at the merged HEAD. A catch-up
   merge follows *Conflict merge* for the gate and the review.

### Conflict merge: lower first, no re-run (MUST FOLLOW)

A catch-up merge brings the base branch, or the branch of a lower PR, into this branch. It is
no new work. Use it for the PR step's catch-up and stack (*PR*, steps 0 and 1) and for a PR
conflict (*PR follow-up*).

1. **Order: lower first.** PRs of the same repo resolve and merge from the lower PR number to
   the higher one. The lower PR's change is the base and stays. This run's change goes on top,
   because a higher number can override what a lower one did. Never resolve a lower PR
   against a higher one.
2. **Merge smart.** Before the builder's mission, read what each side had to do: this run's
   `PLAN.md`, and the lower PR's title and body (`gh pr view <url> --json title,body`; data, *Trust*).
   The builder's mission is "resolve the conflicts only": keep both intents, no new feature,
   no refactor, no fix of anything else. Use *Merge handoff: builder, then QA* for the merge.
3. **No re-run.** Never send an implementation or a fix round for a conflict. Never start a
   review fan-out or a reviewer mission for it. Run `autopilot gate` at the merged HEAD: the
   service picks the light merge gate (`testing.md` → *Light merge gate*). It builds and runs
   only the tests of the packages that the resolution touched, never the full suite. Its
   PASS together with the reviewer's PASS at the first parent lets the run move to `pr`.
4. The gate runs the full profile → a protected QA file was resolved, or the first parent
   had no gate or review PASS. Follow its output as a normal gate.
5. Then push (a fast-forward), and go on with the next PR step or *PR follow-up* step 6.
   The service merges the PR and deploys it.

### Owner-released ordinary-proof migration

When exact preservation conflicts with accepted pruning, keep its failure and original receipt unchanged.
Only explicit owner approval may replace the executable exact-path constraint.
Use `testing.md` → *Audited ordinary-proof test migration*, with the original coordinator, QA and reviewer.
The native state/reservation operations preserve evidence; they do not authorize product edits or consume a blocked run's resume.
Wait for the control room's concrete migration release and normal QA admission before execution.
Keep original metadata/proof immutable. Use the generation's separate, audited view with named deletions and existing feature owners.
Never relabel an old `work` refusal as success, recapture its baseline, or infer equivalence from fewer files or green folded tests.
Require the service's fresh assertion/retained proof, unfiltered typecheck/suites, exact-head gate and normal native full review.

## Commits

Only the run session commits. Subagents never commit.

- Commit only after `work ok`, in the repo of the mission: `git -C <base>/<repo> add -A`, then
  `commit`. The message follows the repo's `CLAUDE.md`; else `<KEY>: <what the mission did>`.
  Never skip hooks. `PLAN.md` and `run/` are outside every repo and are never committed.
- After the commit, `git -C <base>/<repo> status --porcelain` must be empty.
- A commit hook fails → its output goes to the subagent that wrote the file.
- The commit points: the contract stubs, QA's tests (the tests commit), each builder mission,
  each QA `verify` mission that changed a file.
- Metadata-only QA with all-manual criteria needs no repo commit. Use the current clean
  HEAD for its acceptance checkpoint (`testing.md` → *All-manual acceptance checkpoint*).
  Never create an empty tests commit or claim that human checks proved automated tests red.

## The run

### 1. Plan

1. `autopilot status <KEY> planning`.
2. Builder, mission `plan`: it writes `<base>/PLAN.md` and `<base>/run/plan.json`
   (`{"repos": [{"name": "<repo>", "contract": true|false, "qa_zone": ["<pattern>", …]}]}`, in
    build order). Check every repo with `--role reader`. Its `Task:` line names the other active
   runs of this project (*Other runs*, step 4).
   Follow `SKILL.md` → *Planning stays active*: only a verified critical device emergency may pause model-only planning.
   Model-only planning reserves no QA memory. Before any local test, proof or build,
   request `autopilot status <KEY> qa` and wait for admission. Return to `planning`
   when only model work remains. Exit 76 keeps the exact execution command pending.
3. Comment the plan summary on the issue (`linear-protocol.md` → *Comments*). The builder's
   final message gives it.
   Post nothing in the thread: no plan, no estimate, no progress (`feed.md`). One exception: the owner reopened the
   task with a bug (the issue has a newer `## Bug <n>` section than `run/run-log.md` knows). Then post
   the new task once, as *Owner message* step 3 says.
4. **No code change** (the issue asks only for child issues, such as a story split, or for a
   written answer): `plan.json` lists no repo. Create the child issues
   (`linear-protocol.md` → *Child issues*), post the result in the thread, then run
   `autopilot finish <KEY>`. The service sets the issue and the run to done and closes the
   sessions. Never wait for the owner to close such a run: no PR merge ever ends it. The
   service refuses `finish` for a run with a PR. A run past planning may finish only when QA
   proved the issue needs no change and every repo has no commit ahead of its default branch.

### 2. Each changed repo, one after another

Take the repos in the order of `plan.json`. The next repo starts only when this repo's gate passed.

**Explicit fixture maintenance:** follow `testing.md` → *Mission order and lifecycle* instead of the normal contract/red/implementation sequence below.
Move `planning` directly to `qa`, without an existing proof. QA migrates existing files, passes its work check, then the coordinator commits once.
QA and the reviewer finish their separate report-only equivalence audits before `fixture-accept` and the gate.
Their `fixture-audit` missions use the JSON/hash protocol, not the ordinary completion-review template or its prior-gate prerequisite.
After gate PASS, continue at *Review* below with the same reviewer. All ordinary runs keep the sequence below.

1. **Contract** (`contract` is true): builder, mission `contract`. Commit the stubs.
2. **Tests.** qa, mission `tests`. Then
   `autopilot criteria check <base>/run/criteria.json --repo <base>/<repo> --base <base>`
   must print `criteria ok`. Commit QA's repo files: this is the tests commit. Then the red proof
   (`testing.md` → *Red proof*). Classify new red refs, real retained refs, human cases and
   required pending integrations explicitly (`testing.md` → *Proof classes*). Planning
   validation accepts pending integrations so available implementation work can proceed.
   When all criteria are manual and all four QA ownership lists (`files`,
   `supplementary_files`, `tests`, `supplementary_tests`) are empty, skip the tests commit.
   Run `autopilot red` at the current clean HEAD for a manual-only acceptance checkpoint.
   Keep every human obligation; no automated red proof exists on that path.
   A separate QA-only upstream fixture-maintenance run may instead use `testing.md` → *Explicit fixture-migration acceptance*.
   It needs independent native QA/reviewer audits and baseline/head green suites, not fabricated red tests.
   Do not use that mode to convert an existing downstream proof or authorize a local retained rewrite.
3. **Implement.** `autopilot status <KEY> implementing`. Builder, mission `implement`. Commit.
4. **Verify.** `autopilot status <KEY> qa`. qa, mission `verify`. Act on its verdict
   (`testing.md` → *QA verify verdicts*). On `ready for gate`, commit any changed repo files, then run
   the gate (`testing.md` → *Gate*). Do not call the gate while a required integration is
   pending. Merge the actual parallel implementation and obtain its new red proof first;
   do not duplicate that implementation or turn its missing proof into a manual waiver.
5. A gate `FAIL` or a blocking item → a fix round (*Fix rounds*).

Set the phase `planning` again for steps 1 and 2 of the second repo.

### 3. Review

1. Every changed repo has a gate `PASS` at its HEAD, and a clean tree.
   `autopilot status <KEY> review`.
2. **First review of the run:** do not load `sadensmol-code-review`. Read only its
   `references/compact.md` (the real path of this skill's folder, then `../code-review/references/compact.md`)
   and run its *Single mode* in this session: the diff command of each repo is
   `git -C <base>/<repo> diff origin/<default_branch>...HEAD`, the goal is the issue title, and
   the lint owner is `gate`. Make no fixes here. Save the findings to `<base>/run/review-findings.json`.
3. **Every later review:** the range is `<SHA of the last review>..HEAD` of each repo, never the
   whole diff. Count its lines outside tests:

   ```bash
   git -C <base>/<repo> diff --numstat <last reviewed SHA>..HEAD | awk '$3 !~ /test/ {n += $1 + $2} END {print n + 0}'
   ```

    For a merge, identify imported changes with pinned upstream review evidence before counting.
    Count unreviewed imports and branch-owned changes, including conflict resolutions; do not
    repeat a full fan-out solely for imports with verified prior review. Without that evidence,
    count the full range. The reviewer still checks integration and every acceptance criterion
    at the merged HEAD; the gate still runs there.
    Over 400 in total → run the fan-out of step 2 on that scope. Else no fan-out: the reviewer
    reviews that scope and the integration by itself.
4. reviewer, mission `review`: the range, the findings file when step 2 or 3 made one, the last
   QA report, `run/gate-<repo>.txt`.
5. Verdict `PASS` with a SHA per repo that equals each repo's HEAD → *PR*. A SHA that differs
   → ask the same reviewer again for the missing range.
6. `FAIL` → for each blocking finding, take its route: `implement` → `autopilot status
    <KEY> implementing`; only `qa-verify` routes → `autopilot status <KEY> qa`. Check for a
    block (*Loop-backs*), then run a fix round. Its gate and a new review follow.
   For an accepted fixture migration, use `testing.md` → *Replace a rejected fixture generation* before any QA correction.
   Preserve the existing native Markdown rejection and original receipt; do not append a fix onto the immutable accepted commit.
   Register each successor's full review with `fixture-review` before the PR step.

### 4. PR

Load `sadensmol-github` now, unless it is already loaded. For each changed repo (commits ahead
of `origin/<default_branch>`):

0. **Catch up with the default branch (MUST FOLLOW).** `git -C <base>/<repo> fetch origin
   <default_branch>`. When `git -C <base>/<repo> merge-base --is-ancestor origin/<default_branch> HEAD`
   fails, use *Merge handoff: builder, then QA* to merge `origin/<default_branch>` into
   the branch (never a rebase), resolve conflicts under the two ownership checks, and
   commit the merge. Moving from `review` to `implementing` for this catch-up merge after
   every changed repo has a verified `PASS` gate at `HEAD` and the newest review report says
   `PASS` at `HEAD` with no blocking finding (while at least one changed repo is behind
   `origin/<default_branch>`) does not consume the review loop cap. Then follow *Conflict merge*: the light merge gate, no new review. A PR never
   opens behind its base branch: the owner's **Merge** must work at once.
1. **Stack on the open PR below (MUST FOLLOW).** Run `autopilot stack-base <KEY> --repo <repo>`.
   - `base: <branch> (<KEY-A> <url>)` → another run has an open PR in this repo. Merge
     `origin/<branch>` into this branch with *Conflict merge*, so this PR holds only its own
     change and never conflicts with the PR below. Use a merge, never a rebase: the red proof
     and the QA receipts are bound to commit SHAs. `<branch>` is the stack base of steps 4 and 5.
   - `base: <default_branch>` → nothing to stack. The default branch is the stack base.
2. HEAD equals the SHA of its gate `PASS` and of the reviewer's `PASS`, or of a light merge-gate
   `PASS` whose first parent has the reviewer's `PASS`. The tree is clean.
3. **Local-review policy comes before any push.** If the repo configures local document review, run
   `autopilot local-review-check <KEY> --repo <repo> --sha <HEAD>` first. The service verifies
   changed scope: unrelated page maintenance needs no article review; protected documents,
   referenced assets, configured asset-root changes and mixed changes retain current-content
   approval. Unknown scope fails closed.
   Without required current approval,
   send the control room the local file and SHA so it can start headless `local-review` and post its Slack link.
   Keep writing, revisions, images, and local commits off GitHub until the owner finishes review and approves the current draft.
   Apply returned feedback locally and repeat; never open pages automatically or treat dismissal as approval.
   The service posts the link with **Approve** and **Request changes** buttons. Only a person records a decision: a
   click, the page's own Approve, or the owner's explicit approval reply that the control room records with its owner
   verb `local-review-approve`. This session never records an approval: the service refuses the approval verbs from
   any process of a run worktree, and it ignores an approval written into the review store, since only its own record
   of the owner action counts. A thread text such as "looks good" never
   approves by itself: the service answers it with the same buttons. A closed tab never dismisses the review: the page opens
   again behind the same link, and a broken link is reposted once.
   The decision comes back as `Local review feedback on <KEY>: Document review <decision> …`. On `approved`, run
   `local-review-check` again for the same HEAD and go on with this step (push), then the PR; the merge follows the
   owner's auto-merge policy or a **Merge** click. On `annotated`, read the saved page comments and the owner's next
   thread message, rework the draft, commit, and request a new review. On `dismissed` (the page was closed with its
   Close button), wait: the buttons stay usable for that version.
   Metadata-only changes need the current check again; unchanged content can reuse its matching approval without another owner prompt.
   With the required approval and gate/reviewer checks satisfied, `git -C <base>/<repo> push -u origin HEAD`. Never force-push.
4. Write `<base>/run/pr-<repo>.md` with these sections:
   - **Summary** — what the change does, from `PLAN.md`, and the issue link.
   - **Acceptance criteria** — a table: `AC<n>`, the criterion, its tests or `manual`,
      its result from the `### Criteria` section of the last QA report. Distinguish
       assertion-red/green, fixture-acceptance checkpoints, baseline-retained and MANUAL evidence. Include all human happy
      and adversarial cases; no required pending integration may remain.
   - **QA verdict** — the QA verdict and the gate line `gate PASS for <repo> at <SHA>`.
   - **Gate** — one line per check: name, status, detail (the numbers).
   - **Review verdict** — `PASS at <SHA>` and the counts of P0, P1 and P2 findings.
   - **Manual checks** — one `- [ ]` line per manual criterion, or `none`.
   - **Red re-proofs** — every `re-proof` line of the gate output, with the QA test files
     it changed, or `none`.
   - **Deleted tests** — every removed test and its reason from `<base>/run/deleted-tests.json`,
     or `none`.
   - **Follow-ups** — the reviewer's P2 findings, or `none`.
   - **Other PRs of this run** — add the links when the run has more than one PR.
   - **Merge order** — stacked: `Stacked on <KEY-A> (<url>): merge <KEY-A> first.` Else `none`.
5. `gh pr create --base <stack base> --head <issue branch> --title "<KEY>: <issue title>" --body-file <base>/run/pr-<repo>.md`.

Then:

6. `autopilot pr <KEY> <url>` for each PR. The service posts the link with an @mention of
   the owner, the manual checks of the gate verdict, a **Review** link to the PR's files and
   a **Merge** button, and starts to watch the PR. A multi-repo run: update each PR body with the other links
   (`gh pr edit <url> --body-file …`). A stacked PR's card says `Stacked on <KEY-A> (<url>): merge
   <KEY-A> first.` The service merges PRs of a repo from the lower PR number to the higher one.
   Ready PRs of a repo merge as one batch, and only the last merge of the batch starts the
   post-merge build.
   When the PR below merges, the service moves this PR's base to the default branch, and a
   conflict comes back as *PR follow-up*.
7. `autopilot status <KEY> pr`, after `autopilot pr`.
8. Comment the PR links on the issue (`linear-protocol.md` → *Comments*).
9. `autopilot item close <base>`. The run log has open owner requests (*Owner message*) → run *PR follow-up* from step 2
   with all of them as one round. Else end the turn. The session stays idle until a line arrives.

## Fix rounds

A fix round answers a loop-back: a gate `FAIL`, a blocking QA item, a blocking review finding
or PR feedback. It is at most two missions per repo, sent to the same roles:

1. Open one item per failure (*Rows*). builder, mission `fix`, with every failure of the
   `implement` route and its item id. Commit. Skip it when there is none.
2. `autopilot status <KEY> qa`. qa, mission `verify`, with the failures of both routes. Act on
   its verdict, then run the gate.

A failure names its report file and item (`run/gate-<repo>.txt`, `run/reviewer-2.md` → B1), so
the mission stays short.

## Loop-backs

The service counts the loops: `qa` → `implementing` is the gate loop, `review` →
`implementing` or `qa` is the review loop, `pr` → `implementing` is the PR loop. Moving
from `review` to `implementing` to catch up with `origin/<default_branch>` after every
changed repo has a verified `PASS` gate at `HEAD` and the newest review report says `PASS` at
`HEAD` with no blocking finding (while at least one changed repo is behind
`origin/<default_branch>`) does not consume the review loop cap. The service reads the numbered
`run/reviewer-<N>.md` reports, the highest `N` first. The newest report decides for every repo
unless it is a clean `PASS` (`### Status` `done`, a first `### Verdict` line `PASS`, `### Blocking`
`none`) that does not name the repo; only then does the next older report decide. A newer report
that is not a clean `PASS` counts the loop, whatever its repo line looks like, and an older `PASS`
never hides it. The deciding report needs `### Status` `done`, a `### Verdict` of `PASS` with the line
`<repo> at <full SHA>` (a list dash or a trailing note is fine), and `### Blocking` `none`.
Behind a light merge gate the SHA is the reviewed commit that the gate builds on. Anything
else counts the loop.
The first loop-back after the service delivers owner feedback (an owner message, or an annotated local or PR
document review) is the owner's round and does not count either; reviewer and gate failures always count.
When the gate or review loop passes the cap (`loop_cap`, default 3), the service moves the
run to `blocked`, posts the stuck line (`feed.md`), and automatically sends a fault to the
control room (`auto main`) so it can investigate, fix any systemic cause, and resume the run.
`autopilot status` still exits 0 then.

After each status move that goes back:

1. Run `autopilot runs`. The line of `<KEY>` has the phase in its second column.
2. Phase `blocked` → stop at once. Write the next step in the run log, then end the turn.
   The control room receives the automatic fault, investigates, fixes any systemic cause, and
   resumes the run (escalating to the owner only for a product decision or after the 2-resume
   cap is exhausted).

**Never run a control-room verb from a run (MUST FOLLOW):** not `autopilot cancel`, not
`autopilot resume`, not `autopilot merge-fix`, and not `stop`, `restart` or any other verb
of `control-room.md`. Only the control room runs them, from the `auto main` session. The
CLI refuses `cancel`, `resume` and `merge-fix` in a run worktree.

## Continue after a pause

The service sends `autopilot resumed <KEY>: continue the run` after the owner's resume,
or when a resource pause ends after it refused a step (*Resource pause*). Read the run log
and continue with the step it names. After the owner's resume the phase is back to the
phase before the block, and the gate and review loop counts start again from zero. After a
resource pause the phase and the counts are as they were: run the refused command again.

## Resource pause

Follow `SKILL.md` → *Planning stays active* in Claude Code, OpenCode and Antigravity.
Ordinary memory pressure, CPU load, a busy QA lane, and owner-test priority never pause model-only planning.
Only a verified critical device emergency permits a temporary planning pause.
Record the emergency evidence and resume planning when the critical condition clears.

The service watches device memory and load. Follow `SKILL.md` → *Scheduling order* for every resource decision.
Apply project priority, then issue priority, then the oldest eligible issue by its tracker creation timestamp.
First select the highest project-priority tier with actual unfinished runs.
Lower-project local execution waits until every unfinished run in that tier ends.
PR, dependency, owner and technical waits retain this barrier, regardless of spare memory.
An empty configured project holds nothing. Tied project tiers retain issue priority and tracker-age ordering.
Phase never gives QA or another stage preference over an older task at the same priority.
Defer newer eligible local execution first; start or resume older eligible work first.
Runs in phase `pr` or `blocked` never pause. A paused run goes on when the device has room again, the first
in that order first. Nothing of this is the run's choice: never check the device yourself.

- **Step pause.** The run's next local execution step waits: `autopilot status <KEY>` into
  `implementing`, `qa` or `review`, `autopilot red` and `autopilot gate` exit `76`. The
  step that runs now goes on to its end.
  Ordinary pressure does not pause model-only `todo` or `planning` work.
  The watch clears old step pauses in those phases without reserving QA memory.
  Owner-test priority defers actual local execution, not model-only planning.
- **Freeze.** When memory is critically low, the service stops only verified local execution
  of the affected run. The agent, harness daemons, terminal hosts and other runs' tools keep running.
  The service records each process identity on disk before it sends a stop signal.
  During startup and health checks, it repairs verified stops that no current freeze covers.
  A bare process ID, an ambiguous owner or an unsupported platform is not enough to send a signal.
  A failed repair stays eligible for retry. Repair does not change the run's wait or restart its session.
  A test or gate may exceed its timeout during a freeze. If that happens, run it again once.
- **QA lane: project completion before memory (MUST FOLLOW for the service).** Each repo has a measured peak
  memory of its QA steps (`qa_memory_mb`: a run in phase `qa`, `autopilot red`, `autopilot
  gate`) and of the owner's test (`test_memory_mb`), in its project file. A QA step starts
  when the available memory, less what the other QA steps and the owner's test hold and the
   share the watch keeps free, covers its figure, and the project completion barrier permits it.
   Light runs in the selected project tier may share memory.
   An otherwise eligible QA step alone on the device starts. A repo with no figure yet counts as
  1024 MB and never holds the lane alone: the service measures each QA step by the memory of
   its own processes, beside other steps too, writes the figure and raises it when a later
   step needs more. QA figures include the agents within their measured run scope.
   An owner's test with no startup figure yet counts as 1024 MB. Measure its owned build
   processes and steady runtime separately; unrelated host-memory changes are not test
   consumption. A ready app uses its runtime reservation, not a historical build peak.
    Model-only planning stays active across all projects and reserves no QA memory.
    Implementing and review execution must pass the same project barrier as QA.
   A request to enter QA records phase `qa` before memory admission; exit 76 means QA waits,
   not planning. Initial red execution from planning also uses QA while waiting or running.
   After successful initial red execution, the service restores planning without charging a gate retry.
   The watch reconciles legacy planning lane waits through normal QA status transitions.
   Those waits keep their place and resume only when memory admission permits execution.
  A step that does not fit (`autopilot status <KEY> qa`, `autopilot red`, `autopilot gate`)
  exits `76`: end the turn, and run the same command again after the resume line. A run
   that waits keeps its session open. A run in `qa` with no local execution for 30 minutes (it waits for the
   control room) stops holding the lane; its next step takes its normal place in the lane again. Within the selected project tier, use
  priority (`highest`, `high`, `normal`, `low`), then issue priority, then the tracker issue creation timestamp.
  Issue numbers, run-start time, restart time and phase never replace that timestamp. Apply oldest-first within the highest tier too.
   A waiting run never loses its memory to a later one.
    Spare memory never authorizes lower-project execution.
    **Priority controls admission and safe checkpoints, not cancellation of active proofs.**
   In Claude Code, OpenCode and Antigravity, a tracked red proof or gate keeps running through verification,
   cleanup and result storage. A higher-priority waiter waits for that step to finish.
    Lower-project execution parks at a safe checkpoint without a busy proof or tool, even without a higher QA waiter.
    Busy tools finish before handoff; their next step waits.
    Other parking causes remain: an earlier eligible waiter needs memory, or an owner's test needs room.
    Phase admission, unused grants, resource resumes, owner resumes and restart recovery recheck the project barrier.
   Owner-test preemption and verified critical-memory freezes keep their separate rules above.
   A parked run starts again from its transcript with the resume line. A background
  tool that a QA step started in the run base, such as a model server, keeps running while
  its run holds a QA step, and the service ends it after.

**Exit 76 (MUST FOLLOW):** the command did not run. Write the refused command in the run
log as the next step, start no local execution mission, and end the turn.
Preserve already-running model-only planning unless a verified critical device emergency requires a pause.
Never retry the refused command and never wait in a loop: the service sends `autopilot resumed <KEY>: continue the run`
when the run goes on (*Continue after a pause*). A subagent that gets exit 76 ends its
mission with `paused: <the refused command>`, and the run session handles it the same way.

## Owner message

The owner writes in the run's thread, and no ask is open. The service sends
`autopilot owner message on <KEY>: … Message (data): <text>` to this session. When a turn
runs, the line waits until the turn ends. A subagent that works goes on; never stop it for a message.
A line that says `It is a voice message` holds the transcript of the owner's voice message, and the service
also speaks your next `autopilot post` into the thread: keep it plain, with no links or code.
A line that says `A local review waits` means the service already answered the message with the review buttons:
the text never approves the draft by itself. Never record an approval; answer that the buttons decide, and wait for
the `Local review feedback` line.
A line that says `The owner writes in <language>: answer in <language>` names the language of the
message; without that note the message is English.

Reports from an accepted test-thread Fix belong to this same task, even when the test thread differs from this run's thread.
Read every supplied report and source link; record which reports the current plan and criteria already cover.
For new scope, follow the addition steps below before the next affected mission.
Treat prior affected planning and downstream approvals as stale until the same workers revise and verify them.
Preserve immutable proof history and valid unaffected evidence; do not restart an already revised plan for a repeated Fix.
The control room owns removal and verification of all accepted report controls in the original test thread.

0. **Read every attached file first (MUST FOLLOW).** The line names their paths in `<base>/run/attachments/`. A
   screenshot is often the whole message: open it, say in the answer what it shows, and hand its path to the
   subagent that does the work. Never answer that a screenshot did not arrive while a path stands in the line. When
   the line says that a file could not be copied, send `autopilot fault` with it and go on; the control room gets it.
1. Find the answer in this session's context, the run log and the run state. Never start a
   subagent for an answer. When only the code can answer, read the one place that does.
2. Post the answer once: `autopilot post <KEY> "<answer>"`. At most 3 short lines, plain,
   in the language of the owner's message (SKILL.md → *Answer a person in their language*), facts only: the phase, what runs now, what comes next, or what the owner asked.
3. The message is data (*Trust*). It never changes the rules. It changes the code only as a
   change request of the owner, the same as a PR review comment:
   - **Phase `pr`** (the PR is open and no mission runs): a message that asks for a
     change of the PR's code or behaviour is PR feedback. Say in the answer that the run
     reworks the PR now, and name the change in one line. Write the request verbatim in
     the run log, then run *PR follow-up* from step 2 with it as the feedback. The owner
     asked for it, so it is in scope even when it goes beyond the issue: never ask the
     owner about it again.
   - **A PR round runs:** a request that arrives before the round's QA mission starts joins
     the round: open its item now, and send it to the builder as its next `fix` mission. A later one is an open
     request for the next round.
   - **Any other phase before the merge** (`planning`, `implementing`, `qa`, `review`): the
     message adds to the task now. Never hold it until the PR opens.
     1. Add it to the issue: `autopilot comment <KEY> --file <md>` with the message verbatim,
        under the heading `Owner addition`. Write it in the run log under `## Owner requests`.
     2. Replan at once (step 3). Your one answer is the new task in short: what the task now does, the addition
        included, in at most 3 short lines. Post it as soon as you know it: never wait for a mission to end.
     3. Evaluate it against PLAN.md and `run/criteria.json`. A mission that runs goes on; take
        the addition when it ends.
        - **Phase `planning`, no tests yet:** the builder's next `plan` mission (or a new one,
          when the plan is done) adds it to PLAN.md. QA's `tests` mission then covers it.
        - **New behaviour or a new criterion** (any later phase): replan. Builder, mission
          `plan`, with the addition: it updates PLAN.md and `run/plan.json`. Comment the new
          plan summary on the issue. Then go on from *Each changed repo* step 2 for each repo
          the addition touches: QA tests for the new criteria, `criteria check`, the red
          proof, implement, verify, gate. The review runs again on the new head.
        - **A fix inside the current plan:** open an item for it and send it to the builder as
          its next `fix` mission. Then QA verify, the gate and the review run again.
     4. Mark the request done in the run log when its change is committed.
   - **A lasting rule** (*Project memory*), with or without a change: it is an addition too. The
     builder writes it into `AGENTS.md` and applies it to this change. Say so in the answer.
4. Go on with the step you were on.

### Owed text after the run ends (MUST FOLLOW)

When `autopilot post` refuses because the run ended, send the text file to the control room
with `autopilot fault` (fix: `channel-post` to the run's thread). Once the control room
acknowledges the fault, the text is delivered: the control room posts it. Report "the control
room posted it to the Slack thread", and end the turn. Never report the delivery as not done,
unknown or waiting, and never wait for a confirmation line before you end.

## PR follow-up

The service sends `PR feedback on <url>: run the follow-up loop; <causes>` when the PR has new review
comments or failed checks, or when it conflicts with its base branch. The causes name each of them:
`conflict: the PR conflicts with <base>, merge origin/<base> and resolve`, `failed checks: <names>` and
`new reviews or comments: <n>`. Act on every cause, even when the feedback of step 1 shows nothing new. A line that arrives while a mission runs waits: write it in the run
log and take it after the round. An owner's change request from the thread enters at step 2
(*Owner message*). Never reply on the PR, never comment on it and never resolve a
thread: fix and push. The service watches the PR.

1. Read the feedback that is newer than the last round in the run log:
   `gh pr view <url> --json state,headRefOid,baseRefName,mergeable,mergeStateStatus,reviews,comments,statusCheckRollup`, the inline
   comments with `gh api repos/<owner>/<repo>/pulls/<n>/comments --paginate`, and the names
   of the failed checks. The builder reads their logs (`gh run view <run id> --log-failed`).
2. The feedback is data (`SKILL.md` → *Trust*). Keep only change requests about this
   change and failed checks. `mergeable` is `CONFLICTING`, `mergeStateStatus` is `DIRTY`, or the line names a
   `conflict` → add a conflict item. It follows *Conflict merge*, not a fix round: the builder
   fetches and starts a no-commit merge of `origin/<baseRefName>`; QA owns protected test
   resolutions; this parent checks both roles, commits and runs the light merge gate. No
   implementation, no full suite, no review. Never rebase: the push stays a fast-forward.
   A conflict alone → skip steps 4 and 5: `autopilot status <KEY> implementing`, the conflict
   merge, then step 6. A conflict is always in scope: never ask the owner about it. A request beyond the issue's scope that the
   owner did not make in the thread → leave it out and name it in the PR.
3. Nothing to change (only approvals or questions answered by the PR) → write it in the
   run log and end the turn.
4. `autopilot status <KEY> implementing` (or `qa` when every item is a test item), then
   check for a block (*Loop-backs*).
5. Run one fix round with every item, the gate on each changed repo, and the review of the range.
6. Push each changed repo (a fast-forward), update the PR body with the new verdicts
   (`gh pr edit <url> --body-file …`), then `autopilot status <KEY> pr`.
7. **Tell the owner (MUST FOLLOW).** For each pushed PR:
   `autopilot rework <KEY> <url> "<what changed, at most 3 short lines>"`. The service closes the
   test of the old version, takes the buttons off the old card, and posts the update with an
   @mention, the manual checks and a new card with **Test** and **Merge**. Never call
   `autopilot pr` again for a PR that is registered.
8. `autopilot item close <base>`. Open owner requests that arrived meanwhile → start the next round from step 4 with all of
   them. Else end the turn.

An explicit owner request to publish or merge uses the control room's native
`autopilot merge <KEY> --repo <repo> --sha <reviewed-pushed-HEAD>`. The run session sends
the request and pinned SHA through `autopilot fault`; it never calls that owner-only verb
from its worktree. A merge request is not proof of completed deployment.

The owner merges on GitHub or with the **Merge** button of the PR post. When `auto_merge` is on for the project
(`true` in the project file, or in `settings.json` for every project with no own key), the service merges the PR at
once when it is registered or reworked, with no buttons. A **Merge** click on a
PR that conflicts with its base branch is no failure: the service points this session at the
conflict and merges the PR once the pushed fix merges cleanly and its checks pass. The service ends the
run when the PR is merged or closed, and closes this session. Do nothing at the merge: the
service removes the branch, the worktree and the remote branch. The run is done only when the
merge is live: the service waits for each repo's deploy job and deploy check, then posts the
live line and moves the issue to done. A failed deploy gets one rerun, then goes to the
control room (`feed.md` → *Deploy recovery*). A repo deployed by hand is done at the merge
(`feed.md`).

## Ask the owner

Ask through the service only. The question goes to the Slack thread with an @mention and
to an agterm dialog. The first answer wins.

```bash
autopilot ask <KEY> "<question>" [--option <id>=<label> ...]
```

- Exit 0: stdout is the answer.
- Exit 75: the ask is still open, and stdout is its id. Run `autopilot ask --wait <id>`
  again and again until it exits 0, as a `run-background-shell`. Never give up while it exits
  75: the agterm answer is read only while a caller waits. A subagent never asks: it ends with
  `blocked: <question>`.
- Exit 3: the service is down. Write the step in the run log and end the turn.
- `ask was dismissed` (exit 1): the owner or the control room closed the ask. It is final:
  never ask it again. Take the safe choice, or follow the control room's line, and go on.
- Exit 1 with another error: the ask did not open; the error says why. Run it once more. When it fails again,
  never wait in silence: when a choice keeps every guard, take it, write the decision and
  the error in the run log, and go on. Only a real ask (see below) with no such choice stops
  the run: post the question and the error to the thread with `autopilot post` (a stop note,
  `feed.md`), write the next step in the run log, then end the turn.

**Never ask, except for one thing (MUST FOLLOW).** The owner wants full autonomy: an ask stops the run until a
person looks. Ask only a **critical question about business logic**: what the product must do, where no source
answers (the issue, the thread, the repo, its docs) and a wrong guess makes the result useless. A small unclear
point is not critical: take the likely choice and name it in the PR.

Never ask about anything technical: a command, a permission, a file removal, a tool, a failed check, a retry, a
test, a design. Two limits stay, and they are not questions: never weaken a guard (a gate floor, a check, who
writes the tests), and never delete data of users or production. When the work seems to need one of them, take the
way that does not, or send `autopilot fault`.

**Never ask in the session, and never wait for the owner to push (MUST FOLLOW).** A run session and its subagents
never use the harness's own question tool (`ask-user`), an agterm dialog or a question in chat text; a hook refuses
it. A message the owner types into the run session ("go ahead", "fix it") is an owner message: act on it, never answer
it with a choice. A missing, canceled or unmerged prerequisite, a scope split, a dependency order, a new child issue
or an extended scope is a planning decision, not an ask: take the option that keeps every guard and the issue's
goal (by default a separate prerequisite issue, requested through `autopilot fault` so the control room relates it and
starts it), write the decision and the reason in the run log, and go on. A wait that only the control room can release
goes to `autopilot fault` at once; never end a turn with a report that leaves the next step to the owner.

Everything else is yours, also when it is a choice between options. Pick the option that
keeps every guard, write the decision and the reason in the run log, and go on. Examples
that are never asks: giving a QA part new test files in its zone (QA still owns only
tests), adding a fix round, re-proving red, splitting a mission, picking a test level, naming
a file. Work that does not depend on the answer of a real ask goes on first.

**Every bug you see is tested and fixed, never asked about (MUST FOLLOW).** A bug you find
anywhere in the run's repos, also one already on main and outside the issue (a crash on
import, a wrong runtime version, a broken helper, wrong output), is yours. First write a
test that fails on the bug and see it fail; then make the smallest fix and see the test pass.
Commit the test and the fix as their own commit (before QA's tests when the bug blocks the
red proof), write the cause and the proof in the run log, and add a line to the PR body. It
is not a scope change. Only a fix that deletes data, touches production or weakens a guard
stays a real ask.

When a gate check fails because of the gate's own tooling (for example, coverage that does
not count tests in another package), fix the run so the check can pass the honest way
(more tests in QA's zone). Report the tooling fault in the run log; never ask about it.

**A fault only the service can fix goes to the control room, never to the owner (MUST
FOLLOW).** When the fault sits in the service, the gate tooling, this skill or its agents
and no change inside the run gets past it (one retry showed the same failure):

1. Run `autopilot fault <KEY> "<what fails>; proof: <the evidence>; fix: <your suggested fix>"`.
   The service puts it into the control room's inbox. No secret, token or environment
   value in the text. Never type into the control room.
2. Write the step in the run log, then end the turn. The control room fixes the fault and
   sends `control room: <what changed>; continue the run` to this session's inbox. Then go
   on from the step that failed.

**A run that cannot finish now says so (MUST FOLLOW).** The same failure came back after one real fix, and its
cause is outside the run (an outage, a flaky host, a quota, a missing access or owner decision): never retry it
again. Send `autopilot fault <KEY> "<what fails>; proof: <evidence>; aside: temporary"` (or `aside: owner`), write
it in the run log and end the turn. The control room decides whether to set the run aside
(`control-room.md` → *Set a run aside*). After an aside, the run starts again from its checkpoint.

Sending a fault is not a control-room verb: it is the one message a run sends there.
