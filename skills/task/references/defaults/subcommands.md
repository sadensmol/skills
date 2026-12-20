# Default flow — the delegated subcommands

Read this when the workspace has no `<workspace>-task` skill (`SKILL.md` → Step 2, rules 1
and 3). This table then takes the place of the workspace skill: run each row here, with the
user's full argument string. First read `references/defaults/project.md` (projects, layout,
tracker, project rules, definition of done). Every subcommand starts with the agterm
pre-flight of `SKILL.md` → Step 3.

| Subcommand | Read now, in order |
|---|---|
| `new <branch>` / `<branch>` | `references/new.md`, then `references/defaults/new.md` |
| `plan` | `references/plan.md`, then `references/defaults/plan.md` |
| `finish` | `references/finish.md`, then `references/defaults/finish.md` |
| `cleanup` / `delete` | `references/cleanup.md`, then `references/defaults/cleanup.md` |
| `pull` | nothing — run `bash <sadensmol-task-skill-dir>/scripts/pull-main.sh` and report its output |

`pull` fast-forwards every project checkout in the workspace folder to `origin/main`. From
a task worktree it exits with an error — report it and stop. A repo off `main`, or one that
cannot fast-forward, is listed as `FAILED` (exit 2); never force it.

A bare `<branch>` (or a `<KEY>-<n>` issue key / Linear issue URL) means `new`.

