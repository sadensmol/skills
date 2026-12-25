# Registry — the workspace data of `.workspace/`

Read this before you read or write a registry key: `sadensmol-project` Steps 2–7, and every
defaults section that reads the registry (`sadensmol-linear`, `sadensmol-slack`, the task
defaults, autopilot).

## Registry

Every workspace keeps its names in a local registry in `.workspace/` of the workspace folder.
It is local only and never committed (`.workspace/` is `chmod 700`, each file `chmod 600`).
`sadensmol-workspace new` sets it up once, when the workspace is created; `project new`
(`SKILL.md`) adds one project file.

```
.workspace/
├── settings.json             # the workspace
└── projects/
    ├── <project1>.json       # one file per project
    └── <project2>.json
```

| File | Keys |
|---|---|
| `settings.json` | `company` (the workspace name), `agterm_workspace`, `slack.workspace`, `linear.workspace`, `linear.team` (the shared team), `linear.statuses.<phase>`, `linear.default_label` |
| `projects/<project>.json` | `slack_channel`, `linear_team`, `linear_project` (required when projects share a team), `telegram_chat_id` (optional: the id of the project's Telegram chat as text, such as `"-1001234567890"`; autopilot then takes text requests from it, see the autopilot setup guide, section 4b; one chat maps to one project), `priority` (optional: see *Priority and memory*), `auto_merge` (optional `true` or `false`: merge each ready PR at once, with no buttons), `auto_fix` (optional: a bug that the control room files in a test thread starts its fix run at once, with no **Fix** click), `auto_test` (optional: when a run's merge is live, start the test of the default branch at once, with no **Test** click); the same three keys in `settings.json` are the defaults of every project, `repos[]` (`name`, `default_branch`, `deploy`: see *Deploy of a repo*; optional `test`, `qa_memory_mb`, `test_memory_mb`), `whatsapp.group_id` (optional: the project's WhatsApp group, made by `autopilot whatsapp-group <project>`; one group per project), and the project's own settings, tokens and secrets |

- `scripts/registry.py check` validates both. `registry.py products` / `repos` list the
  projects. `registry.py get <key>` reads `settings.json` only.
- Never print a project file whole, and never print a secret key's value. Read a secret key
  only for the step that needs it.
- A file or key is missing: stop, name the key and the file. Never guess a value.

## Deploy of a repo

Every repo needs `deploy`. It says how a merge of the repo goes live. Autopilot ends a run
only when the merge is live.

| Key | Meaning |
|---|---|
| `job` | The CI job on the merge commit that publishes the artifact. |
| `check` | A shell command that exits 0 when the merge commit is live. `{sha}` and `{short_sha}` (7 characters) are replaced first. Example: `ssh <host> '<cmd>' \| grep -q {short_sha}`, or `curl -fsS https://<host>/version \| grep -q {short_sha}`. |
| `timeout_minutes` | Optional, default 60. How long after the merge the job and the check may take. |
| `manual` | The repo has no automatic deploy. The text says how a person deploys it. |

`manual` stands alone. Without it, `deploy` needs `job`, `check` or both. Example:
`"deploy": {"job": "deploy", "check": "curl -fsS https://<host>/version | grep -q {short_sha}"}`.

## Test of a repo

Optional. A repo that must be installed and started before a person can try it gets `test`. Autopilot then
puts a **Test** button on the PR card of the repo. `start`, `stop` and `url` are required.

| Key | Meaning |
|---|---|
| `start` | A shell command, run in a checkout of the PR head. It builds and starts the app. |
| `stop` | A shell command, run in the same checkout. It stops what `start` started. |
| `url` | Where a browser opens the started app (`http://` or `https://`). Autopilot waits until it answers. |
| `check_url` | Optional. Where autopilot itself reaches the started app, when `url` does not route from the service (for example a service in a container on the host of `url`). Autopilot then waits on `check_url`, and the browser still opens `url`. |

Example: `"test": {"start": "make run", "stop": "make stop", "url": "http://<host>:18000"}`.

## Priority and memory

Autopilot decides from measured memory which QA steps and owner tests run at the same time.

| Key | Meaning |
|---|---|
| `priority` | Store this nonsecret project policy in its registered primary/default-branch repository's `.autopilot/config.json`: `{"priority":"normal"}`. Accepted values are `highest`, `high`, `normal`, and `low`. The local registry key is a visible migration fallback only; repository policy wins and adoption removes that legacy key. Change it with `autopilot project-priority <project> <level>`. Lowering requires explicit owner intent plus `--allow-downgrade --reason "<nonsecret reason>"`. An issue-only request never changes unrelated project policy. |
| `qa_memory_mb` | Optional, on a repo: the measured peak memory in MB of its red proof, gate and QA checks. |
| `test_memory_mb` | Optional, on a repo: the measured peak memory in MB of the owner's test of the repo. |

Repository policy uses the single registered repo's primary checkout on its declared default branch, never a run branch.
Multiple registered repos require an explicit source decision; never choose the first one.
Missing or invalid adopted policy retains the last proven priority and reports an error.
Keep credentials, machine paths, and measurements local.
New or changed policy remains pending publication until the owner authorizes its commit and push.

Autopilot measures and writes both memory keys itself. A QA step is measured by the memory
of its own processes, so a repo without a figure counts as 1024 MB and runs beside other
steps. An owner's test without a figure runs alone once. The service stores each peak and
raises a figure when a later run needs more. A higher priority always wins: a waiting run
parks lower runs, gates included, when it needs their memory. Set a figure by hand only
from a real measurement.
