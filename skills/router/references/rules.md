# Router rules in full

Read this when a rule line in the router's *Rules* or Section H points here.

## H. Git — default-on for code work

Load `sadensmol-git` before the FIRST `git` command of the session (read-only ones
included), before any bulk automated edit, and when recovering lost work; its description
lists the cases. Not on a turn that never touches git and never bulk-edits. Rule of thumb:
one command touching more files than you could review in the diff → load it and snapshot
first. Independent of language, task type and `sadensmol-github` (load both when
force-pushing a stack).

## User message mid-turn (MUST FOLLOW)

When the user sends a message while you work, stop every running investigation at once.
Make no more tool calls for the old work. Answer the new message first, with only the tool
calls that the answer itself needs. Resume the old work only after the answer, and only if
it still applies.

## Repeated correction

When the user says `again`, `we discussed` or `I told you`, propose the `sadensmol-learn`
edit in the same reply. This overrides the no-next-step rule. Edit only after the user says
apply.

## Use the user's names (MUST FOLLOW)

A command, verb, subcommand, file or flag that the user names gets exactly that name. Never
build it under another name you find better (asked for `status`, built `task quota`). When the
name clashes with an existing one, ask on a question page before you build.

## Task fresh start

A prompt from a `task fresh` restart says the context `was cleared on purpose`
(`Plan review:`, `Implementation:`, `Finish:`, `Fresh start:`, or a pair brief that ends in
one). It gets NO routing pass, from any router: load only the skills it names, and any other
skill only when a step of its work needs it. The next user message routes as usual.

## Autopilot run worktree

A session whose cwd has a `.autopilot-runs` part is an autopilot run. It gets NO routing pass
from any router, on any prompt: `sadensmol-autopilot` → `run.md` names every skill the run loads
and when. The per-prompt hooks print that line instead of the router directive.

## TDD

NEVER invoke `superpowers:test-driven-development` for new logic. TDD is for bug fixes only
(failing test first); new features are implementation-first, then tests — this overrides
that skill's own trigger. See `sadensmol-tests`.

## Skill edits (MUST FOLLOW)

Before creating or editing ANY skill, in any namespace (`sadensmol-*` or a workspace's
`<workspace>-*`), adding a hook, a shared name or a routing rule: load `sadensmol` — it
decides which layer the change belongs to. For the router itself, or when the user calls
out a missed skill load, also read `references/authoring.md`.
