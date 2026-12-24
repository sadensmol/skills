---
name: sadensmol-status
description: "Provider status: which agent providers are available (Claude Code, OpenAI in OpenCode, Google in agy), the percent left on each plan limit window (5h, weekly) and when it resets. Use for '/sadensmol status', 'provider status', 'quota', 'how much is left', 'usage left', 'when does my limit reset', or before choosing a provider (the pair reviewer of a task)."
---

# Status — provider quota

Run the script and give its lines in chat, unchanged. Nothing else.

```bash
python3 -I <sadensmol-status-skill-dir>/scripts/status.py
```

`<sadensmol-status-skill-dir>` is this skill's base directory. `--json` prints the same data
as JSON for a caller (for example the pair provider question of `sadensmol-task` →
`references/new.md`).

Each line is one provider: every limit window it reports, with the percent left and the local
reset time, or `unavailable (<reason>)`. A provider shows only the windows its plan reports.

| Provider | Source |
|---|---|
| Claude Code | the plan limits the Claude Code status line saw last (`~/.claude/rate-limits.json`, written by `harness/claude-code/statusline.sh`); an old reading says `seen <n> min ago` |
| OpenAI (OpenCode) | the ChatGPT plan usage of the OpenAI sign-in that OpenCode stores; the script sends the sign-in only in the request header and never prints it |
| Google (agy) | `agy usage --json`, the Gemini buckets |

An `unavailable` line carries its reason (no sign-in, expired sign-in, tool not found). Give it
as it is; never retry with another credential.
