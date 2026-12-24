<!-- moved from SKILL.md; read on demand -->
# Defaults — the workspace registry

This section applies only when no `<workspace>-linear` skill is loaded. A loaded workspace Linear
skill replaces this whole section. Use none of it then.

No workspace fact is written in this skill. Two local files of the workspace folder hold them
(find `.workspace/` by walking up from the current directory; never use an absolute path):

- `.workspace/workspace.json` → `linear.server`: the MCP server. Call its tools as
  `mcp__<server>__*`. Never another server or connector (`SKILL.md` → *Server*).
  Claude Code loads the server from the MCP config file named by `linear.mcpConfig` (it asks
  to approve it in the first session, using `linear.authStore`). OpenCode V2 uses the same
  named server (`linear.server`, e.g. `linear-<workspace>`) added as a remote OAuth server
  (`opencode mcp add <server> --global --url https://mcp.linear.app/mcp`, then sign in via
  `/mcps`). Do not route OpenCode Linear through a shared `linear` server (`workspace-mcp.py`):
  the shared `opencode serve --service` daemon pins `AGTERM_WORKSPACE_ID` to one workspace.
  Antigravity reads MCP servers from its global `~/.gemini/config/mcp_config.json` only: add the
  same named server with the workspace's own auth store, `agy mcp add -e
  MCP_REMOTE_CONFIG_DIR="$HOME/.mcp-auth/<workspace>" <server> -- npx -y mcp-remote
  https://mcp.linear.app/mcp --auth-timeout 600`, and call its tools through `call_mcp_tool`.
- the registry (`sadensmol-project` → `references/registry.md`). `.workspace/settings.json` holds the Linear
  workspace (`linear.workspace`), the statuses (`linear.statuses`), the default type label
  (`linear.default_label`); `.workspace/projects/<project>.json` holds each project (Slack channel → team, Linear project,
  repos). Read it with `python3 -I <sadensmol-project-skill-dir>/scripts/registry.py`.

Folder, file or key missing: stop. Name the key and the file. Never guess a value.

- Call `whoami` before the first write. Its workspace must be the registry's
  `linear.workspace`. Else stop.
- Pass `assignee: "me"`.
- Default team: the team of the project the work belongs to (`registry.py products`).
  When every project shares one team, that team is the default for everything.

### Workspace structure

- A project is a Linear project in the shared team (`registry.py products`). Never a team per
  project: one team keeps the Free plan (2 teams) open to any number of projects.
- A project is ongoing: its Linear project stays started. A feature is a milestone inside it,
  a finishable piece with an outcome. A goal across projects is an initiative.
- Never create a team, a Linear project or a Slack channel for a feature.
- All projects share the team's issue key. The key does not name the project; the issue's
  Linear project does.

### Linear and Slack

The Linear workspace has one Slack integration and one `@Linear` bot (registry
`slack.workspace`). Each project gets its own behaviour from that one bot:

1. **Notifications:** the Linear project's bell (*Slack notifications*) → its channel. The
   shared team has no team channel: it would get every project's issues.
2. **Project channels:** Settings > Integrations > Slack > *Project channels* stays off. The
   project channel exists already, and a feature gets none.
3. **Routing:** the Slack agent guidance keeps one line per project channel. It is rendered from
   the registry (*Keep the Linear Agent guidance in step* below).
4. **Access:** every user connects their personal Slack account (Settings > Connected
   accounts). Without it the bot replies "you can't message this instance of @Linear".

Which channels exist is `sadensmol-slack` → *Defaults*.

### Statuses

The registry maps phases to status names: `todo`, `implementing`, `done`, `canceled`, and the
autopilot phases `planning`, `qa`, `review`, `pr`, `blocked`. Only autopilot runs
(`sadensmol-autopilot`) move an issue to an autopilot status. The task flow never uses them.
The backlog and duplicate statuses are not phases: find them by type (`backlog`,
`duplicate`) with `list_issue_statuses`. Intent mapping:

- "start" → `implementing`.
- "in review" → stay `implementing` and comment the PR.
- "mark done" → `done`.
- "cancel" → `canceled`.
- "duplicate of" → the `duplicate`-type status.

### Cancelling a ticket

Use `canceled`. Use the duplicate status when another ticket covers the work. Never use
`done`. Comment the reason first. For a duplicate, link the covering ticket.

### Branch from issue

Branch = Linear's `gitBranchName` without the user prefix (`ann/abc-21-add-health-endpoint`
→ `abc-21-add-health-endpoint`). The key is the first `<team>-<n>` part, in uppercase
(`ABC-21`). The project is the registry project of the issue: its Linear `project` when projects
share the team (`registry.py product-of-project <project>`), else its team. The project's
first repo is the repo of the task (`registry.py repo-of-product <project>`).

### Creating a ticket

- **Team and Linear project:** the project's (`registry.py products`). When projects share a team,
  the Linear project is required: the task flow and autopilot find the repo through it. A subtask
  copies the Linear project of its parent. If the project is not clear, ask with the candidates.
- **Feature:** the milestone inside the project's Linear project when projects share a team (else a
  Linear project inside the project's team), when the ticket belongs to one. A subtask copies its
  parent's feature.
- **Assignee:** `"me"` unless the user names someone.
- **Labels:** one type label: `Bug`, `Feature` or `Improvement`. Never create a label without asking.
- **Title:** what changes, in plain words. Research work starts with `r&d | ` and ends with
  the question it answers (`r&d | how to cache feeds?`).
- No cycles and no estimates. Leave both unset.
- Issues that autopilot creates get the Linear project of their Slack channel's project, and no
  feature.

### Status at task finish

After the PR is open, post one comment on the issue with the PR URL. The status stays
`implementing`. `done` is set when the PR merges (by the user, or by the Linear GitHub
automation when it is connected). An r&d task with no code PR: comment the location of the
findings document. Then ask the user before you set `done`.

### Keep the Linear Agent guidance in step

The Linear Agent guidance fields are rendered from the registry and the template
`sadensmol-project` → `references/agent-guidance.md` (`registry.py render-guidance`). A
convention change in this section updates that template in the same change. Linear cannot
read files, so the rendered text is pasted into Linear. Never edit the fields in Linear only.
