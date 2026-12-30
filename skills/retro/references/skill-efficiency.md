# Skill efficiency — measure, judge, fix

A retro finds the skills and hooks that cost many tokens or tool calls for little output, and
makes them cheaper **with the same power**: every rule still reaches the model when a step
needs it.

## 1. Measure (step 1 of the retro)

Claude Code: run the measurement over the window and give its tables to the Productivity
reviewer, in the review set:

```bash
python3 -I <sadensmol-retro skill dir>/scripts/skill-cost.py --base <workspace base dir> \
  --since <window start, ISO> --until <window end, ISO>
```

It prints names, counts and sizes only, no transcript text:

- skill bodies loaded: loads, chars per load, total (chars / 4 ≈ tokens);
- reads of skill reference files;
- per-prompt hook output: count, average size, and how many went over the hook size limit
  (Claude Code then shows the model only a 2 KB preview, so the rest is paid for and lost);
- failed tool calls by tool, and by error class (exit code, hook refusal by hook, file not found, tool input error, …).

OpenCode and Antigravity: the script does not read them. The Productivity reviewer counts the
same things from their part of the review set (skill loads, injected text per turn, failed
tool calls), and says so in the report.

## 2. Judge (the Productivity reviewer)

A finding needs a number and a turn. Look for:

| Signal | Typical evidence |
|---|---|
| A large skill loaded often, while most of it serves rare cases | top rows of the skill table; the sections the sessions actually used |
| A per-prompt injection that is large, or over the hook size limit | the hook line: average size, previewed-only count |
| A rule pasted into every prompt that a skill load would carry once | the same text in each hook output |
| Two skills that hold the same section | a grep of both skills for the section's key lines |
| A long skill `description` (it is in the skill list on every turn) | descriptions over ~350 chars |
| Failed or repeated tool calls that follow one skill's step | the failed-call tables, then the turns |
| A reference that is read every time the skill loads | its read count is close to the skill's load count: merge it back |
| Context loaded and never used | a skill loaded in a session whose turns never apply it |

Report each as an incident (step 3) with the cost: loads × chars, or calls × retries, and
what the fix saves.

## 3. Fix (step 5 of the retro)

Use the smallest fix that keeps every rule reachable:

- **Move a rarely used section to `references/<topic>.md`.** Leave its heading in
  `SKILL.md` with one line: `Read references/<file> first (MUST FOLLOW) when <trigger>`, and
  add the trigger to the skill's *Read on demand* table. Keep cross-skill pointers working:
  a heading that another skill names stays as the stub. Fix the "above / below" pointers in
  the moved text.
- **Keep the rules that every use needs in `SKILL.md`.** A section that almost every load
  reads stays: moving it only adds a Read.
- **Inject a pointer, not a document, from a per-prompt hook.** A hook says "load skill X"
  until X is loaded in the current context, then gives a one-line reminder (`sadensmol-router`'s
  hook and `plugin/hooks/skill-loaded.py` are the model). Keep every hook output under the
  harness's size limit.
- **Shorten a long `description`** to what routes work to the skill: its subject and its
  triggers. Keep it quoted YAML.
- **Remove a duplicate section:** keep one owner by subject (`sadensmol` → *Where does a rule
  or learning go?*) and point to it.
- **A failed-call pattern:** fix the step that produced it (the wrong command, a missing
  flag, a missing check), not only the call.

After each fix, run the skill repository's checks, and check that each moved section has a
trigger that a session doing that work would meet.
