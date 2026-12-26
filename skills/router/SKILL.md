---
name: sadensmol-router
description: "Sadensmol skill router — loads the downstream skills the session needs (languages, tests, git, trackers, local workspace skills) and resolves skill names shared across the personal plugins. Use immediately when the UserPromptSubmit hook says so, or at session start when personal or work skills might apply."
---

# Sadensmol skill router

Detect the working context and load the matching downstream skills BEFORE real work.

## ⚠️ ALWAYS-ON RULES (every turn, every project)

- **Worktree confinement (MUST FOLLOW).** Cwd under `…/.worktrees/<branch>/` → every path and
  command stays under that worktree base; NEVER `cd` to or edit a primary checkout. Read
  `references/worktree.md` once per such session.
- **Scratch dir.** Temporary files go in `.scratch/` at the session base, never `/tmp` or the
  harness scratchpad. Read `references/scratch-dir.md` before the first temporary file.
- **Companion pages only on request.** Open a local page companion only when the owner
  explicitly asks for that page; else answer in chat. Never reopen a closed page. Read
  `references/companion-page.md` before the first page.
- **Browser gate.** Read `references/browser-gate.md` before the first browser tool call of a
  task; use only the server it selects, else stop and say so. A LinkedIn or Upwork change: plan
  first, owner approval, then act (`references/browser-gate.md` → *Profile sites: plan first*).
- **Docker credentials.** In a workspace session, never use the default Docker keychain, never
  `docker login`, never push. Read `references/docker-credentials.md` before the first `docker`
  command or image-building test run.
- **Planning model.** Plans and pre-approval `PLAN.md` changes run in the harness
  `planner-subagent`, never the main model. Read `references/planning.md` before one.

## Routing pass

Run it at session start, and re-check on every drift signal below. Do not narrate it.

**Step 1 — run the FULL block in one call, every session**, also when the cwd looks familiar.
Another router having run is NOT this router having run.

```bash
echo "--- cwd ---"; pwd
echo "--- agterm workspace ---"; [ -n "${AGTERM_WORKSPACE_ID:-}" ] && command -v agtermctl >/dev/null && agtermctl tree --json 2>/dev/null | python3 -c "import sys,json,os;d=json.load(sys.stdin);w=os.environ.get('AGTERM_WORKSPACE_ID');print(next((x.get('name') for x in d.get('result',{}).get('tree',{}).get('workspaces',[]) if x.get('id')==w),'(unknown)'))" 2>/dev/null || echo "(unknown)"
echo "--- direct files ---"; ls -1 2>/dev/null | head -30
echo "--- project markers (up to 3 levels) ---"; find . -maxdepth 3 \( -name 'go.mod' -o -name 'tsconfig.json' -o -name 'pubspec.yaml' -o -name 'Package.swift' -o -name '*.xcodeproj' -o -name 'pyproject.toml' -o -name 'setup.py' -o -name 'requirements*.txt' \) -not -path '*/node_modules/*' -not -path '*/vendor/*' -not -path '*/.git/*' 2>/dev/null | head -10
echo "--- *_test.go presence (up to 3 levels) ---"; find . -maxdepth 3 -name '*_test.go' -not -path '*/vendor/*' -not -path '*/.git/*' 2>/dev/null | head -3
```

For a `pubspec.yaml`, also run `grep -l '^\s*flutter:' <path>`. Evaluate Step 2 against the
literal output, not against what you assume.

**Step 2 — invoke every match, unless already loaded,** with the runtime file's `load-skill`
(the hook injects that file or names its path). No runtime file → say so; never guess a tool.

**A. Workspace routes.** `cat ~/.agents/sadensmol-router-routes.json 2>/dev/null || cat ~/.claude/sadensmol-router-routes.json 2>/dev/null`
(a JSON array of `{cwd, skill}`; skip if absent): invoke each `skill` whose `cwd` substring is
in `pwd`. A match is additive — it never excuses B–I. Workspace detection and the defaults
session: `references/shared-names.md`.

**B. Project type.**

| Signal | Skill(s) |
|---|---|
| `*.go` in cwd, OR `go.mod` anywhere (cwd → 3 levels) | `sadensmol-programming-go` |
| `*.ts` / `*.tsx` in cwd, OR `tsconfig.json` anywhere | `sadensmol-programming-typescript` |
| `pubspec.yaml` with a `flutter:` dependency | `sadensmol-programming-flutter` **and** `sadensmol-programming-dart` |
| `pubspec.yaml` without `flutter:`, or `*.dart` in cwd with no `pubspec.yaml` | `sadensmol-programming-dart` |
| `*.swift` in cwd, OR `Package.swift` / `*.xcodeproj` / `*.xcworkspace` anywhere | `sadensmol-programming-swift` |
| `*.py` in cwd, OR `pyproject.toml` / `setup.py` / `requirements*.txt` anywhere | `sadensmol-programming-python` |
| Any row above matched | `sadensmol-programming` too — the language-agnostic principles every language skill builds on |

Skip B on a task's plan stage (`task plan`, discussion or review of its `PLAN.md`) and for
no-code work (story split, config or docs only); drift rules still apply to code you touch.

**C–G. Prompt intent.**

| Signal | Skill |
|---|---|
| B matched Go AND (the prompt references integration tests, `tests/`, `_integration_test.go`, or a test task pointing at them; OR a `tests/` subdir holds `*_test.go`) | read `sadensmol-programming-go` → `references/integration-tests.md` (tests under `tests/` only; unit tests beside the code and a generic "test" mention need only the Go skill) |
| Test work: writing, reviewing, running, pruning or deleting tests; a test plan or QA step; "cover with tests", "full coverage", "integration and e2e tests"; a coverage, mutation or test-count gate; a slow, flaky or red suite | `sadensmol-tests` — before the first test file is read or written; the language skill's test mechanics still apply |
| `linear`, a `linear.app/…` URL, a `[A-Z]+-\d+` key, or ticket intent (my tasks, assigned to me, in progress, update ticket/issue, add subtask, reassign, change status, mark done, in review) | `sadensmol-linear` |
| `jira`, an `*.atlassian.net/…` URL, a key in a Jira project, or Jira ticket intent (move to in progress, sprint, backlog, JQL) | `sadensmol-jira` — before any Jira action, even when Jira is not set up; never raw REST `curl` |
| `multica`, a Multica issue link, "delegate to a Multica agent", or the state, run, log or comments of a Multica issue | `sadensmol-multica` |
| `metabase`, a Metabase link, or a Metabase question, card, dashboard, dashboard filter, collection or alert | `sadensmol-metabase` — before the first Metabase tool call |
| A bare `[A-Z]+-\d+` with no other signal | the tracker the workspace uses; unknown → ask |
| `jetson`, `orin`, JetPack / L4T, `tegrastats`, `runtime: nvidia` on aarch64, `sm_87`, `compose.jetson.yaml`, `make run-jetson`, "on the jetson" / "the board", or the board hostname a workspace skill defines | `sadensmol-jetson-orin-nano` — before any Jetson deploy, debug or SSH work |
| The stated goal is designing NEW functionality or a LARGE restructuring refactor — never debugging, tests, bug fixes, small edits, review | `sadensmol-programming-patterns` — read `references/patterns-gate.md` first; its negative list wins |
| Database work: a `*.sql` or migration file, schema / table / column / constraint / FK / index, partitioning or pg_partman, writing or tuning a SQL query or query-builder code, an `EXPLAIN` plan, a slow query, transaction scope or row locks | `sadensmol-programming-db` — a project's own DB guide still wins over it |
| API work: designing or reviewing an endpoint or contract (paths, methods, status codes, errors, pagination, versioning), or an OpenAPI / Swagger spec — an `api.yaml` / `openapi.yaml` / `swagger.yaml` file, an operation, schema, request body, response or property, its `description`, or a spec that feeds oapi-codegen; a gRPC service or a `*.proto` file | `sadensmol-programming-api` — a project's own API guide still wins over it |

**H. Git.** `sadensmol-git` before the FIRST `git` command (read-only too), a bulk automated
edit, or recovering lost work. Details: `references/rules.md` → *H*.

**I. Shared names.** A workspace plugin overrides `sadensmol` for a colliding name (`task`,
`linear`, `router`), on top of the `sadensmol-` base, which loads first. Read
`references/shared-names.md` before you resolve a bare colliding name or load such a skill.

**Step 2.5 — BLOCKING GATE (MUST FOLLOW).** No non-skill tool for the task (no code reads, greps,
reference docs, edits or subagents) until every skill Step 1 demands is loaded; a loaded
workspace skill does not end the gate. Cross-check against table B (unless skipped) and the
first C–G row; a skill you cannot account for means a skipped section. Re-running Step 1 is fine.

**Step 3** — continue with the request. Do not announce routing.

## Re-route on drift (MUST FOLLOW)

On every later turn, before the actions below, confirm the skill is loaded and load it if
not (no need to re-run Step 1):

- Reading, searching, editing or creating a `*.go` file — `sadensmol-programming-go`.
  "Only reading to understand first" is not an exemption.
- Any language skill loads → `sadensmol-programming` with it.
- Reading, writing, running or deleting a test file (`*_test.*`, `*.test.*`, `*.spec.*`, `test_*.py`, a `tests/` folder) → `sadensmol-tests`.
- Editing or creating a Go test under `tests/` — read `sadensmol-programming-go` → `references/integration-tests.md`.
- `*.ts`/`*.tsx` → typescript; `*.dart`/`pubspec.yaml` → dart (+ flutter); `*.swift`/`Package.swift` → swift; `*.py`/`pyproject.toml` → python.
- Reading or editing a `*.sql` / migration file, or writing or changing a SQL query → `sadensmol-programming-db`.
- Designing an API endpoint, or writing, editing or reviewing an OpenAPI / Swagger spec (`api.yaml`, `openapi.yaml`, `swagger.yaml`) or a `*.proto` file → `sadensmol-programming-api`.
- The prompt newly matches an intent row (Linear, Jira, Jetson, …) → that skill.
- The task turns into new design or a large restructuring → re-check `references/patterns-gate.md`.
  It runs the other way too: once design becomes debugging, testing or bug fixing, pattern advice stops.
- First `git` command or bulk edit → `sadensmol-git` (H), in every session type.
- A bare colliding name (`/task`, `/linear`, `/router`, …) → resolve per I first.
- Loading a workspace skill that has a `sadensmol-` base (a direct `<workspace>-task` too) → base first.

## Rules (apply to every router)

Full text of each: `references/rules.md`.

- Skip skills already loaded; no match → no action; no narration; do not ask permission.
- **Use the user's names (MUST FOLLOW):** a command, verb, file or flag gets the exact name the
  user gave. Never rename it on your own; when that name clashes with an existing one, ask first.
- **User message mid-turn → answer it NOW (MUST FOLLOW):** stop the old work at once; only the
  tool calls the answer needs; resume after, only if it still applies.
- **Repeated correction** (`again`, `we discussed`, `I told you`) → propose the
  `sadensmol-learn` edit in the same reply; edit only after the user says apply.
- **Task fresh start:** a prompt that says the context `was cleared on purpose` gets NO routing
  pass from any router; load only what it names, others when a step needs them.
- **Autopilot run worktree:** a cwd with a `.autopilot-runs` part gets NO routing pass from any
  router; load only the skills that `sadensmol-autopilot` and its `run.md` name.
- NEVER invoke `superpowers:test-driven-development` for new logic: TDD is for bug fixes only.
- **Skill edits (MUST FOLLOW):** load `sadensmol` before creating or editing ANY skill in any
  namespace, a hook, a shared name or a routing rule (router edits or a missed load: also
  `references/authoring.md`).
