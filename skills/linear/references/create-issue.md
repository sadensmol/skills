<!-- moved from SKILL.md; read on demand -->
# Creating an issue, and the ticket rules

## Create an issue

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

## Ticket rules (every workspace, MUST FOLLOW)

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
