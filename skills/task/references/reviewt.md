# Linear board — `task reviewt`

**Triggers:** "task reviewt", "reviewt", "open the Linear board", "show the task board".

`reviewt` opens the workspace's Linear board (its issues) in the workspace's browser. It reads
Linear only and changes nothing: no issue, state or comment write.

## Rules (MUST FOLLOW)

- **Both tools are the workspace's own MCP servers.** Each workspace has its own Linear server
  and its own browser server. Never use another workspace's server, a claude.ai connector, or
  the harness's built-in browser.
- **The board URL comes from the Linear server.** Take the URL from a Linear tool result.
  Never type a Linear site, an organization slug or a team key from memory.
- The user asked for the browser, so `reviewt` may change the browser's focus. It opens no
  agterm session and no page companion.

## 1. Resolve the workspace

Run Steps 1–2 of `SKILL.md`. No workspace resolves → say that `reviewt` needs a known workspace
and stop.

## 2. Pick the servers

- **Linear:** the server that `<workspace>-linear` names when that skill is installed (load it);
  else `sadensmol-linear` → `references/defaults.md` (`.workspace/workspace.json` →
  `linear.server`). The server is missing from the session → say so and stop.
- **Browser:** `sadensmol-router` → `references/browser-gate.md` selects it. Missing → say so
  and stop.

## 3. Find the board

The project of the work: the registry project of the current repository
(`python3 -I <sadensmol-project-skill-dir>/scripts/registry.py products`); in a task worktree
whose branch maps to an issue, that issue's Linear project wins.

1. **Project board.** The project has a `linear_project` (or the issue has a project) →
   `get_project` (or `list_projects` with that name) and take its `url`. The board is that URL
   with its last path part (`/overview`) replaced by `/issues`.
2. **Team board.** No project → the team of the project (`linear_team`, else registry
   `linear.team`, else the branch issue's team). Take the organization part of any Linear URL
   that the server returned (`get_issue`, `list_projects` or `list_issues` with `limit: 1`) and
   open `<that origin>/<organization>/team/<TEAM_KEY>/active`.
3. Neither resolves → name the missing registry key and stop.

## 4. Open it

With the selected browser server: `browser_tabs` lists the tabs. A tab on the same Linear
organization → select it and `browser_navigate` it to the board. No such tab → open one new tab
on the board. Never close a tab.

## 5. Answer

One line: the board's name and URL. Nothing else.
