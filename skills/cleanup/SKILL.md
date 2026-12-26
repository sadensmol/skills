---
name: sadensmol-cleanup
description: "Use to clean up, purge, prune or free disk space: old Claude Code, Claude Desktop, Codex, OpenCode or Antigravity data, unused Docker images and old Docker build cache (sessions, transcripts, subagent and tool output, file history, todos, shell snapshots, caches, logs, artifacts, stale locks, old plugin versions, config backups) older than a month or another age; the daily cleanup of the autopilot box."
---

# Cleanup

Remove agent data older than N days (default 30) from the Claude Code, Claude Desktop, Codex
chat, OpenCode and Antigravity folders, and Docker images unused for N days. Harness caches and
Docker build cache go after C days (default 7, `--cache-days`). No other file is ever a
target: not Downloads, not Documents, not a project checkout, not the session scratch
directory. Docker containers and volumes are not targets either.

**Every deletion goes through `scripts/cleanup.sh` and a manifest the user approved.**
Never delete with `rm`, `find -delete`, SQL, the OpenCode CLI or `agy conversations clean` by hand, even for one item.

## Workflow

1. **Age.** Use 30 days and 7 cache days unless the user names other ages; convert weeks or months to days.
2. **Scan** (deletes nothing). Write the manifest to the session scratch directory:

   ```bash
   bash <this-skill-dir>/scripts/cleanup.sh scan --days 30 --out <scratch>/cleanup-manifest.tsv
   ```

3. **Show** the printed table and its notes verbatim. Add nothing else. Each row names
   what it deletes, the folder it deletes from (Where), the item count and the size.
4. **Ask** for permission (ask-user), with three choices: delete everything listed, exclude
   some rows, or cancel. Never delete without an explicit yes in this step.
   - **The question carries the table.** The user may see only the question, so put the
     full table (Where and Size included) and the total in the question itself, or in an
     option preview when the harness has one. A delete question without the table is
     invalid: never send one, and never re-ask with only a total.
   - **Every rescan gets a new question.** When the table changes (a rescan, an exclusion),
     ask again with the new table; an earlier yes does not cover it.
   - **Exclude:** remove that row's lines from the manifest (`grep -v` on the category
     column), print it again with `cleanup.sh table --manifest <file>`, and ask again.
     Removing lines is the only edit a manifest may get.
   - **Cancel:** stop. Leave the manifest in place.
5. **Delete** in the background; OpenCode sessions and Antigravity conversations go through
   their CLIs one at a time, so
   hundreds take minutes:

   ```bash
   bash <this-skill-dir>/scripts/cleanup.sh delete --manifest <scratch>/cleanup-manifest.tsv
   ```

6. **Report** the result table and the "Not deleted" reasons verbatim.

## Daily cleanup on the autopilot box

The autopilot box (`sadensmol-autopilot` → `references/remote.md`) cleans itself once a day: its
watchdog starts `cleanup.sh daily`, which scans with the defaults and deletes the whole manifest
with no question, under every rule of `delete`. The log is
`${XDG_STATE_HOME:-~/.local/state}/sadensmol-cleanup/daily.log`. Only the box runs it: everywhere
else a cleanup asks first, as the workflow above says.

## What the script covers

| Tool | Targets |
|---|---|
| Cache age (C days) | Claude Code shell snapshots, paste cache, debug, telemetry, statsig, cache, temp files, MCP log cache; Claude Desktop browser caches; OpenCode tool output, logs, stale locks; Antigravity logs, crash reports; Docker build cache |
| Claude Code | session transcripts and their subagent/tool-result folders, file history, todos, plans, jobs, shell snapshots, session env/state, paste cache, debug, telemetry, caches, backups, rotated security logs, `*.bak*` config backups, `*.tmp`, plugin versions no install record uses, the MCP log cache |
| Claude Desktop | agent-mode and code sessions, scratch workspaces, older bundled Claude Code versions, browser caches (only while the app is closed) |
| Codex | projectless chat folders (`<root>/<date>/<chat>`), only when `desktop.projectlessWorkspaceRoot` in its `config.toml` points inside `CODEX_HOME`; the default `~/Documents/Codex` is never touched |
| Docker | images in the current context that no container (running or stopped) uses and that were neither built nor tagged/pulled within N days; removed by tag without force, sizes are unique sizes. Build cache that no image shares, unused for C days (`docker builder prune --filter until=`). Never start Docker or switch its context for a scan |
| Antigravity | conversations (`agy conversations clean`, which also drops them from its index) when neither the database nor the `brain/` folder changed within N days, their `brain/` folders, logs, crash reports |
| OpenCode | whole session trees (root and every child old), snapshots, tool output, logs, config backups, stale locks; the database is compacted afterwards when no OpenCode terminal session is open (the background server is stopped for it and starts again with the next command) |

It never lists memory folders, settings, `CLAUDE.md`/`AGENTS.md`, prompt history, skills,
agents, commands, installed or newest plugin versions, credentials, the OpenCode database
file, its `cli.json`, `service.json`, Antigravity's `settings.json`, conversation index and
installation id, or the Desktop VM bundle. `delete` refuses any manifest line outside those folders, on a
protected path, or changed since the scan.

## When the user asks for more

- **A path outside these folders** (Downloads, a repo, `/tmp`): refuse in one sentence. This
  skill does not cover it, and a manifest line for it is refused anyway.
- **A target the script does not list:** say it is not covered. Do not delete it by hand.
- **Desktop caches skipped:** the app was running. Ask the user to quit it, then scan again.
- **Docker images skipped:** the daemon was not reachable. Ask the user to start Docker, then
  scan again.
- **"Database not compacted":** an OpenCode terminal session was open. Pass on the printed `opencode service stop` and `VACUUM` command.

## Testing

`bash scripts/cleanup.test.sh` runs every rule against a throwaway HOME. Run it after any
change to the script.
