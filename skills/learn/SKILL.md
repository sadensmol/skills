---
name: sadensmol-learn
description: "Capture new knowledge into existing sadensmol skills. Use when the user corrects you or shares missing context, says 'remember this', 'update the skill', 'learn from this' or 'add this to the docs', or a missing pattern or procedure shows up. sadensmol namespace only: never other plugins, built-in skills or project docs."
---

# Learn

Integrate new knowledge into existing skills **within the `sadensmol` namespace only**.

## Scope (HARD boundary)

This skill **only** edits skills owned by the `sadensmol` plugin (i.e. `sadensmol-*` skills, whose source lives in the sadensmol skills repository's `skills/` directory).

**Never** use this skill to modify:
- Other workspaces'/plugins' skills (any non-`sadensmol-` namespaced skill) — those have their own repos/owners.
- Built-in or third-party skills.
- Project files, `CLAUDE.md`, or arbitrary documentation.

If the knowledge belongs outside the sadensmol namespace, **stop** and tell the user where it should go instead — do not edit it here. Example: "That's workspace-specific — update the workspace's own skill in its repo, not here."

## General vs workspace-specific (decide BEFORE editing)

Load `sadensmol` first (MUST FOLLOW) and decide the layer with its *Where does a rule or
learning go?* table. Workspace-specific knowledge (a named repo, service, pipeline,
environment, auth profile, business entity or workflow) never goes into a general skill:
stop and name the workspace's own skill. A learning that is both: the general principle
goes here and points to the workspace skill for the mechanics.

## Workflow

### 1. Identify Destination (must be a sadensmol skill)

Determine which **sadensmol** skill the knowledge belongs in:

1. **Check active sadensmol skills first** - If `sadensmol-*` skills are loaded in this conversation:
   - Read their SKILL.md to understand structure
   - Check their `references/` directory for internal documentation
   - The learning likely belongs in one of these locations

2. **Confirm it's in scope** - If the knowledge is not sadensmol-owned, stop (see Scope above).

3. **Ask if unclear** - "Should I add this to the `sadensmol-[skill-name]` skill, or does it belong elsewhere (outside this skill's scope)?"

4. **Consider which sadensmol skill**:
   - Language-agnostic coding principle (naming, comments, code shape, domain modelling, layers, errors, test principles) → `programming`
   - Language/domain → the matching sadensmol skill (`programming-go`, `programming-typescript`, etc.)
   - Tool/integration → the matching sadensmol skill (`github`, `linear`, `slack`, etc.)
   - New domain that fits sadensmol → may need a new sadensmol skill (use skill-creator)

### 2. Read and Locate

Before editing, always read the target file to:
- Understand existing structure and style
- Find the right section for new content
- Check for duplicates or contradictions
- Identify any `references/` files that may be the better target

**For skills with references/**: Check if the knowledge fits better in a reference file than SKILL.md. Long skills should keep SKILL.md lean.

### 3. Apply what the user asked; propose what you found (MUST FOLLOW — before ANY edit)

**The user asked for the change → apply it.** When the user's own message asks for a
skill change ("update the skill", "remember this", a corrected rule), that message is the
approval. Edit at once, then report what changed in 1–3 lines per file. Ask first only
when the edit goes beyond what the user asked, or reverses an explicit user decision that
the message does not reverse.

**You found the learning yourself → propose it first.** For every such change, state:
- **Which skill/file** will be edited.
- **What the change is about** — the learning being captured, in 1–3 lines.
- **Where it goes** (section) and roughly what the added text says.

Then ask the user for approval — options: **apply** / **skip**.
Edit only after an explicit "apply". Multiple changes → per-item approval.
A skipped item is dropped without comment. Never edit skills silently.

### 3a. Integrate

Edit the target file:
- Match existing style (heading levels, formatting, code style)
- Be concise - every token must justify its cost
- Use examples over explanations
- Use imperative form ("Use X", not "You should use X")

### 4. Package and Confirm

```bash
python3 "$(ls -d ~/.agents/skills/skill-creator ~/.claude/skills/skill-creator 2>/dev/null | head -1)"/scripts/package_skill.py <path/to/skill-folder>
```

Summarize the changes in 1–3 lines per file. Do not ask whether they capture what the user wanted.

## Handling Contradictions

The user's explicit correction replaces the old rule: replace it, and name the replaced
rule in the summary. A contradiction you found yourself: point it out and ask "The skill
says X, but you're saying Y. Replace X with Y?", then update accordingly.

## Creating New Skills

If knowledge doesn't fit existing skills:
1. Confirm: "This needs a new skill. Create one called [name]?"
2. Use skill-creator skill for the creation process
