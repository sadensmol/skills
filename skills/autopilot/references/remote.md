# Remote box

Autopilot can run in one Docker container, the box, on any Linux host with Docker and Docker Compose that
the owner reaches over ssh. The Mac's agterm shows each box session it needs as a new session right after
the calling one, attached to agterm-server in the box. The box image is
built from `remote/` in this skill; it holds no secret. Logins, workspaces and the box's own Docker data
live on an encrypted disk inside the box, opened with a passphrase that only the owner types.

**The harness of the box.** Without `--harness`, `remote` evaluates the control room harness
and model via `harness/model_eval.py` (`harness: "auto"`, `task_domain: "control-room"`),
falling back to the caller's harness (`scripts/harness.sh`) on evaluator error, or when
`harness_routing.mode` is set back to `shadow`. `remote --harness opencode`, `--harness antigravity`, or `--harness claude` overrides
evaluation from any caller. The owner's words ("start the remote on OpenCode", "on Antigravity",
"on Google") mean the option. The image includes all three harnesses, and box setup links and
trusts `~/.claude`, `~/.config/opencode`, and `~/.gemini` up front so switching works without
rerunning setup; the evaluator filters candidates to signed-in harnesses only. When `auto main`
moves to another harness (`autopilot switch` or `autopilot switch-harness auto-main`), `serve`
stays up so queued inbox items and active runs on other harnesses survive, and the Mac follower
(`scripts/follow.sh`) re-targets `remote-session.json` to the new live `auto main` without
closing attached run rows. The box records its choice in `.workspace/autopilot/harness`, and
`remote.yaml` records it for this Mac.

**The provider and model of the box.** These records are for OpenCode; an Antigravity box leaves them as they are.
An OpenCode caller gives an OpenCode box the provider and model of its own
session (`scripts/provider.sh`, the caller's session): the box records them in `.workspace/autopilot/provider` and
`.workspace/autopilot/model`, starts `auto main` on them, and every new run there takes them (or `auto main`'s live
session model if switched in OpenCode). Another caller keeps the box's provider and model. A new
provider or model moves `auto main` as a new harness does (`autopilot switch`); a run keeps the provider and model it
started on. Before it starts a control room on a provider other than the owner's config, the box checks that provider's
sign-in, and that its OpenCode server lists the `provider-follow` plugin at the workspace: without it, it stops with one line.

For OpenCode, the transfer uses `~/.agents/skills` and `~/.config/opencode`, including
commands, agents, config, and standing instructions. It runs `harness/opencode/install.sh`
and rewrites Mac paths. Skill sync uses those same locations and skips Claude plugins.
In autopilot, OpenCode runs in no permissions mode: `autopilot opencode` starts a private server with the
overlay `OPENCODE_CONFIG_CONTENT='{"permissions":[{"action":"*","resource":"*","effect":"allow"}]}'` and opens
the session in `opencode --auto`. This holds for the control room of the box, and every run session, here and in
the box. It overrides the permission rules of the owner's OpenCode config. The private server ends with its pane. The box accepts a stored OpenCode 2 sign-in (`opencode auth list --format json`) for the provider of the default model, OpenAI or `google-ai-plan`; without one the owner signs in inside the box, with a headless (device
code) method: a browser on the Mac cannot reach the box. OpenCode config and provider
credentials stay on the encrypted disk. The Mac does not copy its provider auth store.
For Antigravity, the transfer uses `~/.agents/skills` (the namespace links) and runs `harness/antigravity/install.sh`
of the mirrored skills repo, which registers the skill folders and writes the commands, the agents, the hooks and
`~/.gemini/GEMINI.md`. Nothing else of `~/.gemini` goes to the box, so the Mac's MCP servers stay on the Mac. The box
installs agy with Google's installer in the image, and each box session runs `skills/antigravity/scripts/ensure-agy.sh`
of the mirrored skills repo: it installs agy when it is missing and updates it at most once a day. agy keeps its
settings and conversations in `~/.gemini`, on the encrypted disk. Without a sign-in, the owner signs in inside
the box with `agy login --no-browser`: open the link it prints on the Mac, then paste the code in the box session.
In autopilot, the Antigravity control room runs in no permissions mode:
`agy --dangerously-skip-permissions --model gemini-4-neon-high -i /autopilot`, in the workspace folder, which the box
adds to `trustedWorkspaces` of `~/.gemini/antigravity-cli/settings.json`. `AGY_SESSION_FILE` names
`.workspace/autopilot/agy-session`, where `harness/antigravity/hook.py` writes the conversation id; a later start
resumes that conversation (`agy --conversation <id>`) while agy still stores it.
The remaining references to Claude files and plugins below apply to Claude Code callers.

These verbs run in a Mac session inside agterm (`sadensmol-agterm` for every `agtermctl` call).

**Everything runs in one agterm session of the box (MUST FOLLOW).** `/autopilot remote` creates a session
in the box's agterm-server, attaches it here as a NEW session with `agtermctl zmx attach`, and moves it right
after the calling session (`session move --after`). Every box step runs in that session, from
`scripts/box-session.sh` of this skill, sent as the session's command: nothing of it is stored in the box.
The owner types the passphrase and the sign-ins there, and the selected harness starts there at the end. Never run a box
step over a plain `ssh -t`, never copy a script into the box, never open an overlay on an existing session,
and never open a remote window (`window remote open`) or any other window: the calling Claude session stays
as it is. Plain ssh carries only data the box cannot read from the Mac, and the script's status reads.

**Every box session shows on the Mac, also after agterm restarts (MUST FOLLOW).** A quit or restart of agterm
drops every attached box session from the Mac, while they keep running in the box. `remote` stops any stale
follower (`follow.sh --stop`), writes `<registry>/autopilot/remote-session.json` (`box_alias`, `box_session_id`,
`after`: the calling session, `window_id`: the target Mac window), immediately attaches every already-live session
of the box workspace in that window (top-level runs first, then companions), starts `scripts/follow.sh` in the
background, and adds an `on app.launched` line to agterm's `hooks.conf` that runs `scripts/reattach.sh`, which
replaces any stale follower and starts a fresh one. The follower targets `window_id` (or whichever open window
holds `auto main`), passes `--window` on every tree, attach, close and select call, attaches top-level sessions
directly into that window's workspace (`--workspace`) and companions under their parent once the parent is shown,
and logs failed attach errors to `<registry>/autopilot/follow.log`. It closes a Mac row whose box session ended,
and never touches a box session. It attaches every live box session, also into a folded workspace or under a
folded row: the attach selects the row and the sidebar unfolds to show it. One follower runs per workspace (`follow.lock`) and stops when agterm stops. When
`auto main` starts inside the box and `agtermctl zmx list` shows live box run sessions stuck at `0 clients` while
`auto main` has a client, `auto main` sends a `scripts/host-request.sh` request so the Mac parent repairs
`follow.sh` / runs `bash <this-skill-dir>/scripts/reattach.sh` — never tell the owner to run Mac commands, and
never open the remote window for it.

**The Mac row of `auto main` owns every box row (MUST FOLLOW).** When the owner closes that row across every open
window while agterm runs, the follower closes the other rows of the box workspace on the Mac, writes `"closed": true`
to `remote-session.json` and stops. Focusing another window never hides `auto main` or writes `"closed": true`.
Nothing opens a box session on the Mac again, not after an agterm restart either, until the owner runs `/autopilot remote`,
which writes the file anew. The box sessions keep running in the box. An agterm quit writes no flag, so the next
start shows every box session again. When `auto main` ended in the box, the follower closes the rows and stops.
A box session marked `"ended": true` is gone: it never counts as the running `auto main`.

## Mac-owned restoration

The Mac owns attachment in Claude Code, OpenCode and Antigravity. On every `remote` start,
`remote.sh` restores every live run and companion in the caller's existing window, then reads
the Mac tree again. It refuses success if any live box session lacks a row in that workspace.
It starts the Mac follower for later sessions; `reattach.sh` restarts that follower after agterm
relaunches. The box never needs Mac attachment permissions.

When the running Mac app rejects `zmx attach --workspace` with
`zmx.attach --workspace is not supported on this platform`, the Mac retries without that option,
then moves the new row into the workspace through `session move`. Both startup restoration and
the follower use this compatibility path. Other attachment errors remain errors.

A box report of zero run clients goes to the Mac parent through *Host requests*. The Mac reads
`follow.log`, checks the follower process, repairs the exact fault, runs `reattach.sh`, and verifies
the live run rows, their companion parents, and nonzero box client counts. An accepted attach or a
running follower alone is not proof. Report the verified result back through an existing inbox channel.
Never open a window, type into a session, or restart the box service for a host-only attachment repair.

## Remote

`remote [--harness claude|opencode|antigravity] [--size SIZE]` is the one verb the owner needs, the first time and every time after. Run it from a
Mac session whose cwd is inside the workspace folder.

**A workspace has one remote, so `remote` takes no host (MUST FOLLOW).** Never ask for one and never pass
one. The box is the `box_alias` of `<registry>/autopilot/remote.yaml`; before the first run, it is the one
`# autopilot-remote` block that `remote setup <ssh-host>` wrote to `~/.ssh/config`. No block: tell the user
to run `/autopilot remote setup <ssh-host>` first. Several blocks and no `remote.yaml`: ask the user which
box this workspace uses, then pass `--alias NAME`. `--size` sizes a new disk only.

What one run does:

1. On the Mac (`scripts/remote.sh`): the box answers over ssh, else `remote-setup.sh` installs it again
   with the host and port of its `~/.ssh/config` block; agterm-server runs in it. Then the box's skill edits come
   to this Mac (`sync-skills.sh --confirm-in`: the owner confirms them in a dialog of the calling session).
   Then it compares the image fingerprint of the box (`/etc/autopilot-remote-image`) with this skill's
   `remote/` folder (`scripts/box-image.sh`). An older image is rebuilt with `remote-setup.sh`, by itself:
   the box restarts and its disk closes, and this run opens it again. The owner never runs `remote setup`
   to get a changed image. It refuses the first
   move while autopilot runs for this workspace on the Mac (one service per workspace).
2. On the Mac: it lists what the box must have, the same as this Mac:
   - every skill of `~/.claude/skills` (with a `SKILL.md`): a git-backed one as a link into a mirror of its
     repo, any other one as a copy;
   - every command of `~/.claude/commands` (`/autopilot` is one), linked or copied the same way;
   - `~/.claude/agents` and `~/.claude/CLAUDE.md` when they link into a repo;
   - every plugin marketplace and installed plugin; a directory marketplace from its repo's mirror;
   - the autopilot source repo;
   - `.workspace/` (without backups, the service state and `remote.yaml`), and the router routes files;
   - the Claude Code settings that the skills repo owns (status lines, recap): its
     `harness/claude-code/install.sh`, run in the box from the updated mirror;
   - the GitHub repos at the top of the workspace folder that the owner chose; the registry's project
     repos are among them and start checked (unchecked, autopilot cannot work on that project in the box,
     and each run prints NOT READY for it). A project repo outside the workspace folder stops the run: every project lives inside it (`sadensmol` →
     *One base directory per workspace*).
     Once the box session
     is signed in, the Mac asks in that session (`agtermctl ask --multiple`) about every such repo it has
     not asked about before: checked ones are cloned in the box, unchecked ones are not asked again. The
     answers live in `<registry>/autopilot/remote-repos.json` (`chosen`, `skipped`); an unanswered question
     is asked again on the next run. Delete a name from that file to be asked about it again.
   Each mirrored repo with uncommitted or unpushed work prints `COMMIT AND PUSH: <repo>`: the box clones
   from GitHub, so it gets only what is pushed.
3. In the box session (`scripts/box-session.sh`), named `auto main` in the box workspace named like this
   one: open the disk (the owner types the passphrase; a new disk asks a new one twice, and losing it loses
   the disk) and link the logins and the workspaces into it; sign in to Claude and GitHub when signed out
   (Antigravity signs in after the repos, since its CLI script comes with the skills repo).
   Then it takes the Mac's data, moves `.workspace/` in when the box lacks it, clones or updates every
   mirror (reset to origin's copy of the Mac's branch) and clones missing project and chosen repos, makes
   `~/.claude/skills` exactly the Mac's set, adds the marketplaces and plugins, runs the skills repo's
   `harness/claude-code/install.sh` for the Claude settings it owns, rewrites Mac paths in
   `.workspace/`, sets the box folder as the workspace's base directory (`settings.json` `base_dir` and
   the box's `~/.agents/sadensmol-workspaces.json`), checks the registry, the settings, the secret keys
   (names only) and the source folder,
   and trusts the workspace folder for Claude Code. Each failed check prints `NOT READY: <what>`.
4. All checks pass: the selected harness runs `/autopilot` in that same session. When `auto main` already runs, the
   session is a short `autopilot sync` instead; it closes when it passes, and `auto main` is attached here.
   A failed check: the session stops with a shell open, and the owner reads what is NOT READY there.

Run it like this:

1. When the box does not exist yet and the host is a board or machine that a workspace skill guards, ask
   the user first (*Setup* step 1).
2. Run the script as a `run-background-shell` and wait for its exit; it waits for the owner in the session:

   ```bash
   bash <this-skill-dir>/scripts/remote.sh [--harness claude|opencode|antigravity] [--size SIZE] [--force] [--alias NAME]
   ```

3. **When the output shows the box session, tell the owner in one line:** the session `auto main` (or
   `autopilot sync`, `autopilot switch`) is open right after this one; type the disk passphrase there when it asks, then
   follow the sign-ins (Claude, OpenCode or Antigravity, and GitHub).
4. A failure prints `remote: <reason>` (or a `remote-setup:` line). Show it and stop. When it refuses
   because autopilot runs for this workspace on the Mac, ask the user before you stop that service.
5. **Report** in two lines: `auto main` runs in the box, shown here as the session of the last line
   `AUTO_MAIN=<id>` (write it as an `agterm://session/<id>` link); and every `COMMIT AND PUSH` repo, so the
   user commits and pushes it and runs `remote` again.

Never type the passphrase, read it, or ask for it: the owner types it at the prompt of the box session.

Run sessions in the box commit as the owner. The script sends the Mac's global git `user.name` and
`user.email`, and the box session sets them globally in the box. A Mac without them gets a NOT READY line.

## Setup

`remote setup <ssh-host> [--port N] [--alias NAME]` installs the box, or upgrades it when it
exists. It runs from the Mac. An upgrade keeps the box's data and restarts the box, which closes the disk:
the next `remote` opens it again.

1. **Ask the user first** when the host is a board or machine that a workspace skill guards, and say what
   setup does there: build an image, start one privileged container with two named volumes, listen on
   the host's loopback port (default 2222), and on every host address for the test app (default 18000,
   to the box's 8000) and the test page (default 18001). Nothing else is written on the host.
2. Run the script as a `run-background-shell` and wait for its exit; the first build takes minutes:

   ```bash
   bash <this-skill-dir>/scripts/remote-setup.sh <ssh-host> [--port N] [--alias NAME]
   ```

   It checks the host (aarch64 or x86_64, Docker, Compose, free ports), reads the host's GPU files (below),
   streams the build context and the compose file over ssh, creates the box-only key `~/.ssh/<alias>`, writes the `# autopilot-remote
   <alias>` block of `~/.ssh/config` (through the host as a jump host), installs agterm-server in the box
   with `agtermctl server install <alias>`. It opens no window.
   - **Ports.** `--port` sets the ssh port. The env vars `AUTOPILOT_REMOTE_APP_PORT` (default 18000) and
     `AUTOPILOT_REMOTE_PAGE_PORT` (default 18001) set the host ports of the test app and the test page.
     The test page's `listen` and `url` in `config.yaml` use the page port. When no browser reaches the host
     on its network, set `test_page.tunnel: cloudflared` in place of `url`: the box has `cloudflared`, and the
     service opens public quick tunnels to the test page and the test apps.
   - **GPU.** The box's Docker has the `nvidia` runtime (nvidia-container-toolkit, registered in its
     `daemon.json` next to `data-root`, not the default runtime). Its `daemon.json` also turns the
     containerd image store off: that store keeps layers on the box's overlay root, where no container
     starts. When the host's `nvidia-ctk config` shows
     CSV mode, setup mounts into the box, read-only at the same path: the host's toolkit `config.toml`,
     its `mount-spec-path` folder of CSV files, and every `lib`, `sym` and `dir` path of those files that
     exists on the host, and each host `ld.so.conf.d` file that lists a folder of those libraries (the
     box runs `ldconfig` before its Docker starts, so the runtime finds `libcuda` for a CUDA image's
     requirement check). `dev` lines need no mount: the privileged box sees the host's `/dev`. A host
     without CSV mode gets no GPU mounts. A compose service with `runtime: nvidia` then gets the GPU in the
     box as it does on the host. After a host driver or JetPack upgrade, run setup again.
3. A failure prints `remote-setup: <reason>`. Show that line and stop.
4. **Report** in one line: the alias (last line `ALIAS=<alias>`), and that `/autopilot remote` from the
   workspace folder now brings the workspace into the box.

## Migrate

`remote migrate [--force]` is *Remote*: its first run moves the workspace in by itself. With `--force` it
moves `.workspace/` in again from the Mac, and the box keeps its old one as a `.workspace.bak-*` folder. Run
`bash <this-skill-dir>/scripts/remote.sh --force` as *Remote* says.

## Sync skills

`remote sync-skills` syncs the git skill repos (the repos behind `~/.claude/skills`, commands, agents and
`CLAUDE.md`) both ways. The owner may ask for it in plain words ("update the remote skills", "sync skills with
the box"): run it, never ask which direction. Skills that are not in a git repo are not synced. Run it from a
Mac session whose cwd is inside the workspace folder:

```bash
bash <this-skill-dir>/scripts/sync-skills.sh
```

1. **Box -> Mac.** The box's edits since the last sync go into the Mac's working trees, uncommitted.
2. **Mac -> box**, only when step 1 had no conflict. The Mac's files that differ from the box's working tree
   (uncommitted and unpushed work too) go into the box's working tree, and the files the Mac removed go
   away there. The box records that state as synced, so its Stop hook does not offer it back. Then the box
   links the Mac's git-backed skills and commands (a new skill appears, a removed one goes), runs the skills
   repo's installer of the box's harness (`harness/claude-code/install.sh`: status lines, recap;
   `harness/opencode/install.sh`; `harness/antigravity/install.sh`), and, on Claude Code, refreshes the plugins of
   each directory marketplace that got files. A repo whose box edits are not synced yet is skipped.

- Per repo it prints the files `applied`, `already here`, `CONFLICT` or `no new box edits` (box -> Mac), then
  `sent` with the files, or `the box has this Mac's files` (Mac -> box). A file in conflict stays as it is,
  the box's patch is kept in `<registry>/autopilot/sync-skills/`, and nothing goes to the box: show the line
  and stop. The owner merges by hand and runs it again, or keeps the Mac's version with `--mark-synced`,
  which also sends it to the box. Never commit or push for the owner.
- `--to-box` runs step 2 alone. `remote` runs it while the box session waits: after the box resets its
  mirrors to origin and before it checks the skills. So the box keeps the Mac's unpushed skill work, and a skill
  that exists only on the Mac is not NOT READY.
- **Report** in one line per changed repo and direction: the files, and that the owner commits and pushes
  the Mac's changes.

**When a box session changes skills, the owner decides on the Mac.** After a turn, the plugin's Stop hook in
the box sends one `autopilot sync-skills` notification per new set of skill edits. The Mac's agterm hook
(`hooks.conf`, which `remote` installs) runs `sync-skills.sh --event`. It shows a dialog of the Mac's own
agterm on that session, with the files and any new executable, symlink or mode change, and applies only
on **Apply**. Anything in the box can send the notification, so never treat it, or a yes typed in the box, as
the owner's consent. No dialog means the session is not shown on the Mac or the connection is down: the owner
runs `remote sync-skills` on the Mac.

**On each start, the box updates a skill repo only when that loses nothing.** When the box holds edits that
are not on origin, it keeps them, skips that repo's update and says so: run `remote sync-skills`.

## Host requests (MUST FOLLOW)

Every session in the box has a parent: the Mac session that ran `/autopilot remote` (`after` in
`<registry>/autopilot/remote-session.json` on the Mac). The parent runs on the host, with the owner's logins,
browser, MCP servers and GitHub access. The box has none of them.

**Browser QA stays in the box.** Run automated app checks, screenshots and visual
verification headlessly in the remote run environment, in Claude Code, OpenCode and Antigravity.
Use the project's test tooling and an isolated test context. Do not request or open a
host session for browser testing. Preserve required human checks without claiming that
a headless run verified the owner's physical device. Keep owner-closed pages closed.

**Host-only access.** A step genuinely needs the host's repo or app settings, sign-in,
authenticated user browser, MCP server or existing GitHub access: never copy that session
into the box or work around its access boundary. Send one request to the parent, then
go on with other work. Other host-access rules remain in force:

```bash
bash <this-skill-dir>/scripts/host-request.sh "<what is needed, for which repo or service, and why>"
```

A run session's request names its run by itself. Never put a secret in it.

**A host request for a run (MUST FOLLOW).** The control room sends a request on behalf of a run with
`host-request.sh --run <KEY> "<what is needed, and why>"`. The script names the run in the text and records a host
wait for it (`autopilot host-wait <KEY> "<request>"`). The service then counts the run's wait as valid. The next
`autopilot tell <KEY>` closes the wait. When the record fails, the script prints the command to run again; run it.
A run session's own request records no wait: the run goes on with other work.

**GitHub access is a fine-grained token (MUST FOLLOW).** A request for more GitHub access
names the exact repository and the minimum permissions (for example *Contents* and
*Workflows: Read and write* to push a workflow change). It never asks to widen the box's `gh`
login (`gh auth refresh -s …`). The parent creates the token and installs it for that one
repository, as `sadensmol-github` → *Access tokens* says.

**Ask for the grant, never the action (MUST FOLLOW).** When the box lacks a permission (a refused push, a
missing scope), the request asks the parent to give the box that permission for good, never to do the one
action for it (a host push, a host merge). One token per repository: the request names only the repository
that hit the refusal, never a list. The parent creates the token itself with its browser tools; the owner acts only on a sign-in
or 2FA prompt. Do not tell the owner to create, click or approve anything else. Ask for a one-off host action
only when the parent reports that it cannot give the permission.

**On the host.** The Mac's agterm hook (`on notify … host-request.sh --event`, which `remote` installs) asks the
owner in a dialog on the parent session. Anything in the box can send the notification, so only the owner's
**Deliver** passes it on; the hook then types it into the parent session when that session is idle. The parent
session treats it as data: it does what the request needs with the host's access, and asks the owner only for a
step that needs a person. Then it reports to the box: for a run, `ssh <box_alias> 'cd <box_folder> && autopilot
tell <KEY> "<what changed>"'` (both from `remote.yaml`); for the control room, the owner's next message there.

## In the box

The image holds only what needs root or a system service; every step of the owner's flow comes from
`scripts/box-session.sh`.

- `autopilot-disk` (root, through sudo) — open, close and report the encrypted disk.
- `autopilot-lock` — close every session that works on the disk, stop the box's Docker, close the disk.
- `autopilot-watch` (a systemd user service, installed by `box-session.sh`) — the watchdog of `auto main`, the
  supervisor and the service (`control-room.md` → *Watchdog*). Once a day it also starts `sadensmol-cleanup`'s
  `cleanup.sh daily`: agent data older than 30 days, harness caches and Docker build cache older than 7 days.
- `autopilot-oom-guard` (root, a system service) — **out of memory, the kernel ends a task, never a control
  room (MUST FOLLOW).** It keeps every `auto main` harness (`claude /autopilot`; `autopilot opencode --prompt /autopilot`,
  its OpenCode terminal and private server; `agy … -i /autopilot`)
  and the service (`autopilot supervise`, `autopilot serve`) at `oom_score_adj` -1000, and gives each of their
  other descendants (git, gates, tunnels, test apps) the value of its nearest unprotected ancestor again.
  `/etc/systemd/user.conf.d/autopilot-oom.conf` sets `DefaultOOMPolicy=continue`, so a killed process takes
  only itself down; with systemd's default `stop`, one killed `git` ended the whole `auto main` session.
