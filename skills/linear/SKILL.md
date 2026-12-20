---
name: sadensmol-linear
description: Linear issue management via the Linear MCP server that the workspace skill names (one server per Linear workspace). Use when the user wants to (1) check status of a Linear issue (e.g. "what's the status of PROJ-123"), (2) list their assigned/in-progress/backlog issues ("show my tasks", "what am I working on"), (3) search issues by query/label/project ("find issues about TLS"), (4) update an existing issue (change status, reassign, edit title/description/priority, add labels), (5) add subtasks/child issues to an existing parent, (6) read or post comments on issues, or (7) any other reference to Linear, an issue identifier matching `[A-Z]+-\d+` (e.g. PROJ-123, ABC-<n>), or a Linear URL (e.g. `linear.app/<workspace>`). Its defaults read the workspace registry (`.workspace/settings.json`); a workspace's own `<workspace>-linear` skill replaces them.
---

# Linear

Manage Linear issues through the Linear MCP tools (`mcp__<server>__*`). This skill encodes workspace defaults and the standard workflows so calls are correct on the first try.

## Workspace configuration

The general mechanics of this skill are workspace-agnostic. **Never hardcode workspace identity** (user email, user/team UUIDs) into this skill. The workspace skill names the team names, issue prefixes and status names; with no workspace skill, the workspace registry supplies them (*Defaults* below). When neither names them, resolve them at runtime, in this order:

1. **Environment variables** (highest precedence):
   - `LINEAR_DEFAULT_TEAM` — team name used when the user doesn't specify one (e.g. `Engineering`).
   - `LINEAR_ISSUE_PREFIX` — issue identifier prefix for that team (e.g. `ENG`), used for branch↔issue mapping.
   - `LINEAR_USER` — optional; the current user's email or name. Usually unnecessary — prefer `assignee: "me"`, which the MCP server resolves.
2. **Per-project config** (external to this skill): if a project documents its Linear setup (e.g. in the repo's `CLAUDE.md`, `AGENTS.md`, or a `.linear` config file), read team / prefix / statuses from there.
3. **Fall back to the MCP server**: if neither is set, don't guess. Use `list_teams` to discover teams, `list_issue_statuses` for a team's legal `state` values, and `assignee: "me"` for the current user. Ask the user which team to default to if it's ambiguous.

**Status names are workspace-specific** custom workflow states — fetch them with `list_issue_statuses` for the relevant team rather than assuming a fixed set. A typical Linear team maps states to these *types*: `triage`, `backlog`, `unstarted` (Todo), `started` (In Progress / In Review), `completed` (Done), `canceled`. Pass the exact **name** (case-sensitive) returned by the MCP server when setting `state`.

## Server — one per Linear workspace (MUST FOLLOW)

Each Linear workspace has its own MCP server and auth. The workspace skill
(`<workspace>-linear`) names the server for the current folder; with no workspace skill,
`.workspace/workspace.json` names it (*Defaults* below). This skill never picks one in any
other way. The claude.ai Linear connector is bound to ONE account — use it only when the
workspace skill says so.

- Before the first write, call `whoami` and confirm its `workspace` is the current workspace's. Wrong
  workspace → stop.
- The named server is missing from the session → say so and stop. Never fall back to another
  workspace's server, even when its key happens to resolve.
- Below, tool names are bare (`get_issue`); call them as `mcp__<server>__get_issue`.

## Tool loading (deferred)

All Linear tools are **deferred** — schemas aren't loaded by default. Load them via `ToolSearch` before the first call:

```
ToolSearch query="select:mcp__<server>__list_issues,mcp__<server>__get_issue"
```

Batch related tools in one ToolSearch call.

## Workflows

**Read on demand** (`references/workflows.md`):

- Read *Search / list issues* when you list or search issues (filters, common recipes, `limit`).
- Read *Add a subtask to an existing issue* when you create a child issue under a parent.
- Read *Reassign an issue* when you change an issue's assignee.
- Read *Issue labels* when you list or create labels.

Read `references/best-practices.md` before you set up or restructure teams, projects or labels,
or when you choose where new work goes (team vs project vs initiative, naming, agent setup).

### Get a single issue

`get_issue` with `id` set to either the UUID or the human identifier (`PROJ-123`). Use this to read the full description, parent/children, project/cycle, labels, and current state before updating.

### Update an issue (status, assignee, fields)

`save_issue` is upsert — supply `id` to update, omit it to create.

To update, pass `id` plus only the fields you're changing. Common fields:

- `state` — pass the **status name** (e.g. `"In Review"`) or its id. Names are case-sensitive.
- `assignee` — name, email, UUID, or `"me"`. Pass `null` to unassign.
- `title`, `description` (markdown), `priority` (0–4).
- `labels` — array of label names or ids. Replaces the set; fetch existing first if you need to add.
- `project`, `cycle`, `parent` (parent issue id/identifier).
- A duplicate: save `duplicateOf` first, then set the `duplicate`-type state in a second
  call. Linear refuses that state in the same call as the relation.

Always confirm with the user before changing `state`/`assignee` on an issue you didn't just create — these are visible to the team.

Change the state only of the issue the user named or the branch maps to. Another issue whose
scope the work partly covers keeps its state; post a comment on it instead.

### Create an issue

**Follow the workspace-level skill first.** If a `<workspace>-linear` (or equivalent workspace)
skill is loaded, its rules for status, cycle, estimate, title format, project/milestone and
labels win — this skill only supplies the mechanics. Read it before the create call, and pass
every field it mandates **in the create call itself**.

**Assignee default: `"me"`.** When the request names nobody, set `assignee: "me"` — never
leave a new issue unassigned. Pass a different person only when the user names one (resolve
with `list_users` if only a first name is given).

**Every issue belongs to a project.** Never create one with `project` unset. Resolve it in
this order:

1. **It has a parent** → `get_issue` the parent and copy its `project` (and `milestone`). A
   subtask in a different project than its story is a mistake, not a choice.
2. **No parent** → pick the project whose subject matches the work. `list_projects` (filter
   by `team`) shows the options; the workspace-level skill usually names the routing rule.
3. **Still ambiguous** → ask the user which project, and name the two or three candidates.
   Do not create the issue project-less "for now".

Skip completed / archived / canceled projects — a new ticket goes in an active one.

**Relate a ticket by its subject, not by where it was found.** A ticket found during other
work takes its parent, project and `relatedTo` link from that issue only when its work belongs
to that issue's subject. An unrelated finding (a pre-existing failure, another service) is
routed by its own subject, as if no task were active.

**A related ticket raised within a task joins the task's parent story (MUST FOLLOW).** When
the task has a parent (a story), every follow-up and every bug raised while working on the
task that belongs to the story's subject gets `parent` = that story. It is a sibling of the
task: never its child, and never left without a parent. This holds for any discipline,
for example a frontend bug found while testing a backend task.

**A ticket born inside an active task session (MUST FOLLOW).** The session's issue (its branch
maps to it, or the user discusses it) is the base issue. When the new ticket's work belongs to
the base issue's subject:

1. `get_issue` the base issue first: you need its `parent`, `project`, `team` and `cycle`.
2. Base issue **has** a parent story → `parent` = that story (a sibling of the base issue).
   Base issue **has no** parent → no `parent`, and `relatedTo: ["<base issue>"]`. Never make
   the new ticket a child of the base issue.
3. Copy the base issue's `project`, `team` and `cycle` (these beat the workspace's project
   routing). **Never copy its `state`**: the new ticket gets the state of *Ticket rules* below.

### Ticket rules (every workspace, MUST FOLLOW)

The workspace skill supplies the names (statuses, labels, title format, sizing). These rules
hold in every workspace.

**Tech debt goes to triage.** The user's rule (2026-12-04): "all tech debt should go into
triage by default!" A tech debt ticket (the user calls it tech debt, or it carries the
workspace's tech debt label) is created in the team's `triage`-type status, with no `cycle`.
This also covers tech debt found during a task, and it beats *Follow-up tickets go to Todo*.
Find the status with `list_issue_statuses`. A team with no `triage`-type status: use its
`backlog`-type status and say so in one line. Another state only when the user names one.

**A tech debt request is always ONE task.** The user's rule (2026-12-04): "when i ask you to
create a tech debt it's always a task. later when i start working on it i might change it to
the story and properly plan. when i ask you to create a tech debt task you don't plan subtasks
you just understand what is it about and create a task. with all the realted information we
discussed or I asked you to add."

- One task. Never a story, never child tasks, never one ticket per service, no plan.
- The title names the main owning service, in the workspace's title format.
- The description says what it is about and why, with ALL related information from the
  conversation and everything the user asked to add: problems found, examples, ideas, linked
  tickets. Rough parts of the idea are bullets (*Open points*), not a plan.

**Priority: Urgent only for a P0 bug.** Every other ticket gets no `priority`. A list is
worked from the top down, so its position is the order. "Top priority" from the user means the
top of the list, not the `priority` field.

**The work type lives in a label, never in the title.** No `bug | …` or "tech debt" in a
title. A ticket whose type shows only in its title is invisible to every label filter. Add a
label with `addLabels` (plain `labels` replaces the set). Create a new label only when asked.

**A ticket description is not a plan file.** The reader is a teammate who scans the tracker.

- Write: **Problem** (what is broken or needed, and the impact), **Fix sketch** (2–3 lines on
  the approach), and optional short bullets (audit list, open points).
- Leave out: file paths, function names, line numbers, code blocks, per-layer step lists,
  long reproduction recipes, file-to-change tables. They go to the plan or the PR; link the plan.
- Extensive agent detail goes in a collapsible `Agent notes` section at the end (the MCP
  server's instructions give the syntax).

**A person the user names wins.** When the user names who gets an issue, that person is the
`assignee`, over every workspace rule. The `state` still follows the workspace's rules.

**The merge is not the finish.** A Git integration can move an issue to its `completed` state
when a PR merges. So after a merge, `get_issue` and set the state the workspace's finish rule
gives. Never report a state you did not read back.

**Estimates** (when the workspace uses them; its skill holds the sizing table):

- Set `estimate` when you create an issue and when work on an issue starts (if empty).
- Never overwrite an existing estimate unless the user asks to re-estimate.
- Use Linear's Fibonacci scale. When a task spans several rows of the sizing table, sum them
  and say which rows you used.
- **Floor 3 points; bundle, don't swarm.** A 1- or 2-point item is a checklist bullet inside a
  sibling ticket, not a ticket: bundle by what one PR touches, and the bundle carries the summed
  estimate with each item as a bullet. Above 8: split into 3–5 point tickets. Exempt: work that
  cannot go into our own PR (a ticket another team owns, a partner-gated session).
- **Check for a donor first.** A sizing table prices work built from scratch. When an existing
  repo already implements the same thing, the work is a port plus tests and costs less. Name
  the donor in the report, so the discount is visible.

**Ordered subtask sets: create them in reverse order, one at a time.** `save_issue` has no
position field. Linear positions a new issue when it is created, and each new issue lands on
top of its list. So:

1. Decide the whole ordered list first, and get it approved.
2. Create one ticket per call, **last step first**, waiting for each call to return. Never
   send parallel creates: they race, and the order comes out random.
3. Pass every field (`estimate`, `parent`, `project`, `milestone`, `assignee`) in the create
   call itself. A later update pass cannot fix the position.
4. A failed call: retry it in place before the next ticket, or it lands in the wrong place.

Never number the titles (`01.`, `02.`) and never order with `priority`. Use `blocks` /
`blockedBy` only when the user asks for a strict chain.

### Comments

- Read: `list_comments` with `issue` (UUID or `PROJ-123`).
- Post: `save_comment` with `issue` and `body` (markdown). Omit `id` to create.
- Send markdown content with **real newlines**, never literal `\n` escape sequences (per the MCP server's instructions).

## Conventions

- **Identifiers in output**: when reporting on issues, always show the `<PREFIX>-###` identifier (and URL if available) so the user can click through.
- **Don't bulk-update** without explicit confirmation. If a query returns >5 issues and the user asks to change them, list them first and ask before applying.
- **Don't create issues unprompted** — even when fixing bugs or doing related work, only `save_issue` (create form) when the user explicitly asks.
- **Follow-up tickets go to Todo, on top (MUST FOLLOW)**: a ticket created out of other work (deferred finding, split-off scope, bug found on the way) is NOT started work. Create it in the team's `unstarted` status (`Todo`), never in a `started` one (`In Progress`), and never copy the source issue's started status onto it. Put it at the top of the Todo list. `save_issue` has no position field, so when it does not land on top, say so in one line with the key, so the user drags it there. This overrides any project rule that copies the source issue's `state` onto a new ticket. Exception: a tech debt ticket goes to triage (*Ticket rules*).
- **Status transitions**: map the user's intent to the workspace's actual status names (fetch via `list_issue_statuses` if unknown). E.g. "mark done" → the `completed`-type status, "in review" → the relevant `started` status, "block it" → a blocked/needs-info `backlog` status.
- **Branch ↔ issue mapping**: branches are typically named `<prefix>-123-...` (lowercase prefix, dashes). When the user is on such a branch, default Linear queries to that issue.

## Defaults — the workspace registry

This section applies only when no `<workspace>-linear` skill is loaded; a loaded workspace Linear
skill replaces it whole. Then read `references/defaults.md` first (MUST FOLLOW), before any
Linear call. It holds the server and registry lookup, *Workspace structure*, *Linear and
Slack*, *Statuses*, *Cancelling a ticket*, *Branch from issue*, *Creating a ticket*, *Status at
task finish* and *Keep the Linear Agent guidance in step*.

## When NOT to use this skill

- Non-Linear ticketing systems (Jira, GitHub Issues, etc.) — those have their own tools.
- Reading external Linear docs/help articles — use `search_documentation` for the product help center, but general programming questions don't belong here.
