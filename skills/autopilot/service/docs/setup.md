# Autopilot setup guide

This guide lists every manual step to run autopilot for one workspace. Never paste a secret value in chat, a log or a repo. This guide names keys only.

## 1. Overview

- **Autopilot** is a Go service. It listens to Slack (and, when it is set up, to Telegram text messages: section 4b), turns a request into a Linear issue, and runs the plan, QA, implementation, gate and review phases in agterm sessions. The pull request is the only human gate.
- **Settings and secrets** are local. They live in `<workspace folder>/.workspace/autopilot/` and never enter a repo.
- **The workspace registry** (workspace name, Slack and Linear workspaces, Linear statuses, projects, repos) is local too. It lives in `<workspace folder>/.workspace/settings.json` and `<workspace folder>/.workspace/projects/<project>.json`. The service finds it from the settings folder. Autopilot knows no project by itself: it serves the projects of the registry.

## 2. The local data rule

| What | Where |
|---|---|
| Tokens, API keys | `.workspace/autopilot/secrets.env` (mode 600) |
| Owner id, folders, timings | `.workspace/autopilot/config.yaml` (mode 600 advised) |
| Workspace, statuses, default label | `.workspace/settings.json` |
| One project: channel, Telegram chat, Linear team and project, repos | `.workspace/projects/<project>.json` |

The service refuses to start when the folder `.workspace/autopilot` has a mode other than 700, or when `secrets.env` has a mode other than 600. The error names the folder or file.

## 3. Create the local folder

1. `mkdir -p <workspace folder>/.workspace/autopilot && chmod 700 <workspace folder>/.workspace <workspace folder>/.workspace/autopilot`.
2. `cp deploy/examples/config.yaml <workspace folder>/.workspace/autopilot/config.yaml`, then `chmod 600` on it.
3. Edit `config.yaml`. Keys:
   - `owner.slack_user_id` (required): your Slack member ID.
   - `service.source_dir` (required): the folder of this repo checkout.
   - `repo_paths` (optional): checkout folder per repo, relative to the workspace folder or absolute inside it.
     Default: `<workspace folder>/<repo>`. A folder outside the workspace folder is refused: every project lives in it.
   - `test_page` (required when a repo has a `test` key): `listen`, the address the service serves the test page
     on, and `url`, where the browser reaches it. The **Test** button of a PR card opens this page. In place of
     `url`, `tunnel: cloudflared` opens a cloudflared quick tunnel to the page and one to each test app at each
     start, for a device that no browser reaches on its network. It needs `cloudflared` on `PATH` (the remote
     box has it). The tunnel addresses are public and change at each start: the service redraws the open PR
     cards with the new Test link. Each tunnel opens in the background and tries again after a failure (from 30
     seconds, doubling up to 5 minutes), as when several quick tunnels at once hit the trycloudflare rate limit
     (HTTP 429); a card reads the tunnel address when it posts.
   - `voice` (optional): the two speech commands of voice messages, see section 4a. Without it, voice messages are off.
   - `telegram` (optional): `allowed_user_ids`, the Telegram user ids whose messages the service takes, see
     section 4b. It needs `TELEGRAM_BOT_TOKEN` in `secrets.env`, and the token needs it.
   - Timings, all whole numbers above zero. Defaults: `heartbeat_minutes` 30, `loop_cap` 3, `pr_poll_minutes` 5, `gate_timeout_minutes` 45.
   - `resources` (optional): the limits of the resource watch. Every minute it reads the free memory (`/proc/meminfo`;
      on macOS memory counts as free) and the one-minute load per CPU. Ordinary pressure defers local execution,
      one eligible run per minute. Order by project priority, issue priority, then the tracker issue creation timestamp.
      Pause newer eligible local execution first; start or resume older eligible work first, without phase preference.
      Issue number, restart and run-start time never substitute for that timestamp. Model-only planning stays active in both harnesses.
      Reserve no QA memory for planning. Only a verified critical device emergency permits pausing it.
      Record local proof waits in phase `qa`. A run in phase `pr` or `blocked` never pauses.
     Defaults: `memory_critical_percent` 5 (below it a run freezes: SIGSTOP on every process in its worktrees),
      `memory_high_percent` 12 and `load_high` 1.5 (beyond them local execution waits after its current step),
      `memory_resume_percent` 25 and `load_resume` 0.9 (within both for `resume_ticks` 3 minutes in a row,
      the oldest eligible task in that priority order resumes). The memory limits must rise, and `load_resume` must stay below `load_high`.
   Unknown keys are an error.

## 4. Slack app

1. Open https://api.slack.com/apps and choose **Create New App**. Create it from an app manifest. Pick your workspace. Paste `deploy/slack-manifest.yaml` on the **YAML** tab. Help: https://docs.slack.dev/app-manifests/configuring-apps-with-app-manifests
2. Check that **Socket Mode** is on. The manifest turns it on. The manifest also lists the bot scopes, among them `reactions:write` for the reactions on the owner's requests. When a new version of the manifest adds a scope, add it under **OAuth & Permissions → Bot Token Scopes**, then reinstall the app. The bot token stays the same.
3. Under **Basic Information → App-Level Tokens**, generate a token with the scope `connections:write`. It is `SLACK_APP_TOKEN`.
4. Under **Install App**, install the app. Copy the Bot User OAuth Token. It is `SLACK_BOT_TOKEN`.
5. In the Slack channel of each project, type `/invite @autopilot`. The service does not start when a project channel is missing or the bot is not a member of it.
6. Copy your member ID from your Slack profile. It starts with `U`. Put it in `owner.slack_user_id`.

## 4a. Voice messages (optional)

The owner can send voice messages in Slack, and voice notes in Telegram (section 4b). The service downloads the audio, turns it into text with a local
speech-to-text command, and handles the text like a typed message. An answer to a voice message comes as text
first, then as an audio file of the same text, made by a local text-to-speech command. Nothing leaves the device:
Claude Code cannot read audio, so local models do the work. The owner can write and speak English or Russian, and
each answer, text and voice, comes in the language of the message.

1. The bot needs the scope `files:write` to upload the audio answers. Add it under **OAuth & Permissions → Bot Token
   Scopes** when your app is older than this manifest, then reinstall the app. Without it each voice answer fails
   with one short line in the thread; the text answer still comes.
2. Add `uv` to the device (the remote box has it). The two scripts in `deploy/voice/` run with `uv run --script`:
   `uv` installs their Python packages (faster-whisper and Piper) into its cache. No compiler, no root rights.
3. Add to `config.yaml`, with the absolute path of `deploy/voice/` in this checkout:

   ```yaml
   voice:
     transcribe: ["uv", "run", "--script", "/path/to/service/deploy/voice/transcribe.py", "{in}"]
     speak: ["uv", "run", "--script", "/path/to/service/deploy/voice/speak.py", "{out}"]
   ```

   The service runs the commands without a shell. `{in}` is the audio file, and the command prints its text.
   `{out}` is the WAV file to write, and the command reads the text on stdin. The service sets
   `AUTOPILOT_VOICE_LANGUAGE` for the speak command to the language of the text: `en` or `ru`. Any other tool that
   keeps this contract works too, such as a whisper.cpp build. Both commands or none; the service refuses to start when a
   command lacks its placeholder or its program is not found.
4. The first voice message downloads the models into the user cache: the `small` Whisper model and the
   `en_US-lessac-medium` Piper voice, about 600 MB. The first Russian answer downloads the Russian Piper voice
   `ru_RU-irina-medium` too. Whisper detects the language of each clip itself. Change the models with
   `--model <name>` (transcribe), `--voice <name>` (the English voice) and `--voice-ru <name>` (the Russian voice)
   after the placeholder. The first message in each language is slow; the next ones are not.
5. Check on the device: `uv run --script deploy/voice/transcribe.py <clip.webm>` prints the words of a clip,
   `echo "The run is done" | uv run --script deploy/voice/speak.py /tmp/answer.wav` writes an English WAV file, and
   `echo "Запуск завершён" | AUTOPILOT_VOICE_LANGUAGE=ru uv run --script deploy/voice/speak.py /tmp/answer-ru.wav`
   writes a Russian one. Listen to both.

A spoken `fix` in a test thread and `retry` in a run thread work like the typed words.

## 4b. Telegram text and voice channel (optional)

The owner can also write or speak requests to an autopilot bot in Telegram. Slack stays the main channel: the service
passes a Telegram message to the control room like a Slack message and sends the answer back to the same chat as a
reply, but runs, cards, buttons and tests stay in the project's Slack channel. Work asked in Telegram starts its run
in a new line of that channel, and a test request from Telegram is refused. The service takes a message only from an
allowed sender in a chat that a project file maps; it drops every other message with no reply. It reads text and
voice notes: photos, files, music files and round videos are dropped, and so is a forwarded message, whose words are
not the sender's own. A voice note works as in section 4a: its caption, when it has one, comes before the transcript,
and its answer comes as a text reply and then as a voice note in the same chat. A reply carries the text it replies to as context only when an allowed sender or the bot wrote that text; the service
reads the bot's own id from Telegram (`getMe`) at start, and tries again until Telegram answers.

1. In Telegram, open `@BotFather` and send `/newbot`. Pick a name. BotFather prints the token: it is
   `TELEGRAM_BOT_TOKEN`. Move it into `secrets.env` unseen (section 6), never into a chat or a log.
2. In a group, a bot sees only commands and replies to it. Send `/setprivacy` to BotFather, pick the bot and choose
   **Disable**, or make the bot an admin of the group. Then add the bot to the group of the project. A private chat
   with the bot works too.
3. The service reads messages by long polling (`getUpdates`), so the device needs no public address. A bot with a
   webhook gets no updates this way: use a new bot, or remove its webhook. Give each running service its own bot:
   two services that poll one token make Telegram refuse both.
4. Find the ids. Send a message in the chat, then read the update once with the token from `secrets.env`, without
   printing the token:
   `( set -a; . .workspace/autopilot/secrets.env; set +a; curl -fsS "https://api.telegram.org/bot$TELEGRAM_BOT_TOKEN/getUpdates" ) | jq '.result[].message | {chat: .chat.id, from: .from.id}'`.
   Stop the service first: a running service takes the updates. `chat` is the chat id (a group id is negative),
   `from` is your user id.
5. Add your user id, and the id of each other person who may write, to `config.yaml`:

   ```yaml
   telegram:
     allowed_user_ids: [123456789]
   ```

6. Add the chat id to the project file as text: `"telegram_chat_id": "-1001234567890"` (section 7). One chat maps to
   one project.
7. Optional, for voice notes: with the voice commands of section 4a set, add a converter of the spoken WAV answer
   into the Ogg/Opus voice note that Telegram plays, for example with `ffmpeg` on the device:

   ```yaml
   telegram:
     allowed_user_ids: [123456789]
     convert_audio: ["ffmpeg", "-y", "-i", "{in}", "-c:a", "libopus", "{out}"]
   ```

   The service runs it without a shell: `{in}` is the WAV file, `{out}` the Ogg/Opus file to write. Its program must be
   on `PATH`. Without `convert_audio` the voice notes of the owner still work, and each voice answer fails with one
   reply in the chat while its text still comes. Voice off, no speech, a failed download and a failed transcription
   each give one reply, and the message goes no further. Telegram gives a bot files up to 20 MB.
8. Restart the service. Its log says `serving 1 telegram chat(s)`. Without the token, the log names the projects
   that map a chat and Telegram stays off. Telegram faults (no network, a refused call) are logged and retried with
   a pause that grows from 1 second to 1 minute; Slack keeps working.

A Telegram message that waits for the control room when the service restarts gets one reply that asks to send it
again: the Bot API cannot read the chat's history back.

The channel layer is in the service. Claude Code, OpenCode and Antigravity use Telegram text and voice through the
same `autopilot` verbs: `request-answer` and `request-issue`.

## 4c. WhatsApp group (optional)

A project can have a WhatsApp group next to its Slack channel, through the official WhatsApp Business Cloud API only.
`docs/whatsapp.md` says how to set up the Meta app, the webhook, the `whatsapp` block of `config.yaml`, the three
`WHATSAPP_*` secrets and the group of each project. Without the `whatsapp` block the service is Slack only.

## 5. Linear

1. Open Linear → Settings → Account → Security & access. Create a personal API key. It is `LINEAR_API_KEY`.
2. Find the teams that autopilot uses: the `linear_team` of each project file, and `linear.team` in `settings.json` when it is set. Do the next three steps once for each of these teams.
3. Open Team settings → Workflow. Add the statuses that `linear.statuses` names and the team does not have yet, all of type started (for example `Planning`, `In QA`, `In Review`, `PR Open`, `Blocked`). Do not rename or remove existing ones.
4. Make sure that the label `linear.default_label` exists in the team, or in the whole Linear workspace.
5. When a project file that uses this team names a `linear_project`, make sure that this Linear project exists in the team. New issues of the project go to it.

## 6. secrets.env

1. `touch .workspace/autopilot/secrets.env && chmod 600 .workspace/autopilot/secrets.env`.
2. Add the lines `SLACK_APP_TOKEN=...`, `SLACK_BOT_TOKEN=...` and `LINEAR_API_KEY=...`. These three keys are required.
3. Optional: add `TELEGRAM_BOT_TOKEN=...` for the Telegram channel (section 4b). It needs `telegram.allowed_user_ids` in `config.yaml`.
4. Check the key names only: `cut -d= -f1 .workspace/autopilot/secrets.env | sort`. Expect `LINEAR_API_KEY`, `SLACK_APP_TOKEN` and `SLACK_BOT_TOKEN`, and `TELEGRAM_BOT_TOKEN` when Telegram is on.

## 7. Workspace registry

Copy `deploy/examples/settings.json` to `<workspace folder>/.workspace/settings.json`. Copy `deploy/examples/projects/myproduct.json` to `<workspace folder>/.workspace/projects/<project>.json`, one file for each project. Replace the example names, and run `chmod 600` on each file. Rules:

- The project skill's `registry.py check` checks the keys below. Run it after each change. The service asks for the same keys, by their exact names (`Slack_Channel` is not `slack_channel`), and also needs these values to be strings: each key named below and each status name. A number in their place passes `registry.py check` but stops the service; `check-config` names the file and the key.
- `settings.json` needs these keys: `company`, `agterm_workspace`, `slack.workspace`, `linear.workspace`, `linear.default_label` and all nine `linear.statuses`. `linear.team` (a shared team) is optional. Other keys are allowed. A `products` key is an error: each project has its own file.
- The nine status keys are phases: `todo`, `planning`, `implementing`, `qa`, `review`, `pr`, `blocked`, `done`, `canceled`. Each value is the status name in Linear.
- A project file needs `slack_channel`, `linear_team` and at least one repo. When two or more projects use the same `linear_team`, each of them needs `linear_project`: the Linear project of that team that its new issues go to. A project without `linear_project` gets new issues with no Linear project.
- Each repo needs `name`, `default_branch` and `deploy`. `repos[].name` must equal the GitHub repo name, so a pull request URL maps to the repo. A repo can also have `profile_overrides` (section 8). Each override value is a string, a number or a boolean; the service reads it as text.
- `deploy` says how a merge of the repo goes live. A run is done only when its merge is live. Its keys:
  - `job`: the CI job on the merge commit that publishes the artifact. A failed or skipped job makes the run stuck.
  - `check`: a shell command that exits 0 when the merge commit is live, for example `ssh <host> '<cmd>' | grep -q {short_sha}`. The service replaces `{sha}` and `{short_sha}` (7 characters), runs it with `sh -c` after the job passed, and tries again each poll. One try may take 60 seconds.
  - `timeout_minutes`: a whole number above zero, default 60. The time after the merge that the service waits for the job and the check. After it, the run is stuck.
  - On a remote box, the box's own registry holds its own `check`, and the box holds the files and ssh keys that
    `check` reads. `/autopilot remote` sends no Mac file, key or setting for it: set them up in the box itself.
  - `manual`: the repo has no automatic deploy. The text says how a person deploys it. The run is done at the merge, and the done line shows the text.

  `manual` stands alone. Without it, `deploy` needs `job`, `check` or both. A missing or wrong `deploy` stops `check-config`; the error names the repo, the key and the file.
- `telegram_chat_id` (optional): the id of the project's Telegram chat, as text that holds a whole number, such as `"-1001234567890"` (section 4b). A number in its place is an error.
- Two project files with the same `slack_channel`, or the same `telegram_chat_id`, are an error. The error names both files.
- `whatsapp.group_id` (optional) is the WhatsApp group of the project (`docs/whatsapp.md`). One group id in two project files is an error that names both files.
- A project file can hold other keys, for example tokens of that project. The service never reads them and never prints them.
- There must be at least one project file.

To add a project, add its file. Then restart the service.

## 8. Test profiles and overrides

The gate picks the test profile by marker file in the repo: `go.mod` (Go), `pyproject.toml`, `setup.py` or `requirements*.txt` (Python), `package.json` (Node). A repo with none of them is refused at intake. The base runtime, and `uvx`, must be on PATH.

A repo in a project file can set `profile_overrides` (values are strings, numbers or booleans):

| Key | Meaning | Default |
|---|---|---|
| `test` | the test command | the profile's own |
| `mutation` | the mutation command | the profile's own |
| `diff_coverage_min` | percent, 0 to 80 (values above 80 are capped at 80) | 80 (50 for manual-QA repos) |
| `critical_modules` | comma-separated repo-relative path prefixes (or `*`) where non-blocking diagnostic mutation runs; unset skips mutation and its tool probes | none |
| `mutation_min` | deprecated advisory percent, 0 to 100; accepted for compatibility, never blocks the gate | 60 |
| `assertion_pattern` | regular expression for an assertion failure | none |
| `mutation_timeout_minutes` | whole minutes above 0; diagnostic mutation runs last, in this time box after `gate_timeout_minutes` when `critical_modules` is set. For Python the box also gets two times the gate's test run, for the two test runs mutmut makes before its first mutant | 30 |

An unknown key is an error.

Assertion-red runs on the base use the native runner to select only the owned cases named in the criteria.
They collect no coverage. If the runner cannot select those cases exactly, the proof refuses the run.
A custom `test` override cannot provide assertion-red evidence because it has no exact selection contract.
Vitest assertion proofs verify discovery before bodies run. They support Vitest 5.1 and refuse ambiguous project selections.
Native `node:test` assertion proofs require static test declarations and refuse registration that they cannot check without executing test bodies.
Imported Node fixtures may register setup and cleanup hooks, but they may not register test cases.
Their hooks receive a restricted context with test metadata, the abort signal, and diagnostic methods.
Retained, fixture, upstream, and head checks keep their existing test commands.

## 8a. Source-backed obligation-text corrections

`manual-policy-refresh` supports an audited correction path for ordinary mixed proofs in both harnesses.
Supply `--owner-ask`, `--qa-proposal` and `--corrections` together with the existing repo, SHA and reason flags.
The control room previews; the same QA installs exact returned criteria; the control room applies the bound receipt.
The service retains automated evidence and requires a fresh actual gate before publication.
See [the complete protocol](../../references/testing.md#source-bound-obligation-text-correction).
The command retains its all-manual-only behavior when the source flags are absent.

## 9. Check and run

Build the program with `make build` (output in `bin/`). Then:

- `autopilot check-config --settings <workspace folder>/.workspace/autopilot` loads the settings and the workspace registry and prints `OK`.
- `autopilot check-linear --settings ...` checks the API key and its workspace, every team used (the team of each project, and `linear.team` when it is set), every status and the default label in each of these teams, and the Linear project of each project that names one. It prints `OK`.
- `autopilot check-products --settings ...` prints one line for each project: its Slack channel exists and has the bot as a member, its Linear project exists (`project: none` when the project names none), and each repo folder is a git checkout. Each part is `ok`, `missing (<reason>)` or `error (<text>)`. It exits with code 1 when a part is not `ok`. It prints no secret and no local path.
- `autopilot serve --settings ... [--agterm-socket <path>]` runs the service. Without the flag it uses `AGTERM_SOCKET`. Another serve on the same folder exits with code 4.
- `autopilot supervise --settings ... --agterm-socket <path>` keeps one serve running and restarts it when it dies.

When a request comes in, the service checks the Linear team, the Linear project (when the project names one) and the repo folders of the project first. When a part is missing, it creates no issue and posts one reply in the request thread that names the missing part.

Then, in Claude Code, OpenCode or Antigravity (`agy`) inside agterm, run `/autopilot` for the run skill.
The caller's harness also runs the subagents and the remote control room. OpenCode needs the
shared commands and `agents/autopilot/` installed in its config directories, plus its
own provider login in the remote box. The remote image includes both CLIs.

Antigravity runs:

- A run pane starts in `agy` when `auto main` runs `agy`, matching `auto main`'s harness for every run and subagent.
- A run pane starts `agy` in the run folder, after `sh skills/antigravity/scripts/ensure-agy.sh --require-login`. The
  service finds that script in the skills repository that holds its program; set `AUTOPILOT_ENSURE_AGY` to its path
  when the program lives elsewhere. The model is the run's recorded model, else `gemini-4-neon-high`.
- `agy` names a conversation only after it starts. The pane sets `AGY_SESSION_FILE=<run folder>/run/agy-session`, the
  Antigravity hook writes the conversation id there, and the service stores it to resume the run later.

## 10. Troubleshooting

- **`folder ... has mode ..., want 700`.** Run `chmod 700` on the folder.
- **`file ... has mode ..., want 600`.** Run `chmod 600 secrets.env`.
- **`key ... is missing in ...`.** Add the named key to the named file.
- **`linear.statuses.<x> is not a phase`.** Use only the nine phase keys.
- **`check-linear` reports a missing status.** Add it in the team workflow (section 5).
- **`check-linear` reports a missing Linear project.** Create the project in the named team, or fix `linear_project` in the project file.
- **`slack_channel ... is in both ... and ...`.** Two project files name the same channel. Remove or change one of them.
- **`check-products` reports `the bot is not a member`.** Type `/invite @autopilot` in that channel.
- **`check-products` reports `is not a git checkout`.** Clone the repo to that folder, or set its folder in `repo_paths`.
- **The agterm socket is missing.** Pass `--agterm-socket` or set `AGTERM_SOCKET`.
- **`no folder above ... holds skills/antigravity/scripts/ensure-agy.sh`.** Set `AUTOPILOT_ENSURE_AGY` to the script.
- **An `agy` run pane exits at once.** `agy` is not signed in: run `agy login` (`agy login --no-browser` on a remote box).
- **`Voice answer failed: ... missing_scope`.** Add `files:write` to the bot and reinstall the app (section 4a).
- **`Could not transcribe the voice message`.** The line carries the end of the command's error output. Run the
  command of section 4a by hand on the device.
