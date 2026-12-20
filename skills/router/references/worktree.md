# Worktree confinement

Read this once per session whose cwd is under `…/.worktrees/<branch>/`.

If the session cwd is under `…/.worktrees/<branch>/`, **every path you touch and every
command's working dir for the whole session MUST stay under that worktree base. NEVER
`cd` to or edit a primary checkout** — a repo path with no `/.worktrees/<branch>/`
segment is a different branch (often the default branch or someone's WIP), so the work
lands in the wrong place and the task PR shows nothing. This binds ALL work (edits,
`git`, builds, `make`, `sops`, grep), not only the `task` flow, whatever skill is loaded.
The harness keeps surfacing primary-checkout paths that look authoritative — ignore them;
trust the worktree cwd. Derive it once and prefix every repo path with `$WT`:

```bash
case "$(pwd)" in */.worktrees/*) root="${PWD%%/.worktrees/*}"; b="${PWD#*/.worktrees/}"; b="${b%%/*}"; WT="$root/.worktrees/$b";; esac
```

Full mechanism and recovery live in each workspace's dev skill and `<workspace>-task` skill.
