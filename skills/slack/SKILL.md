---
name: sadensmol-slack
description: "Slack Web API recipes for other skills: read or update Slack List items, List timestamps, post to a channel with curl and a caller-named token. Also set up a bot's Slack app (manifest, slash command, install, tokens, invite), '/[command] is not a valid command', 'no Slack keys'. Defaults: one channel per project; [workspace]-slack replaces them."
---

# Slack — direct Web API recipes

This skill is a recipe book for **other skills**. It does not run anything on its own. A consuming skill reads the recipe it needs (*Read on demand*), fills in the IDs and runs it in a shell. It points here and does not copy the recipe.

All requests go directly to `https://slack.com/api/<method>` with `curl`. No SDK, no MCP, no helper script.

## API surface uncertainty

The `slackLists.*` API family is **partially still beta**. Endpoint names and field names below are written from Slack's current public docs, but the first real call against the target workspace is the source of truth. Each recipe is annotated with `# verify on first run` where a field name or endpoint has not been validated against a live workspace. **Do not pretend a field exists if a call fails — fix the recipe in-place and tell the user what changed.**

Slack API docs root: https://api.slack.com/methods.

## Security boundary

The skill does not enforce per-resource scope. Slack does:

- **OAuth scopes** on the bot token gate which API families can be called (`lists:read`, `lists:write`, `chat:write`).
- **Lists** are reachable only if the List has been explicitly shared with the bot user.
- **Channels** are reachable only if the bot has been invited.

If a recipe returns `list_not_found` / `channel_not_found`, the boundary is doing its job — the token is fine but the resource was not shared with this bot. See [Common errors](#common-errors).

## 1. Caller integration pattern

The skill itself does **not** know the caller's env var name. Each caller defines its own (e.g. `MYAPP_SLACK_TOKEN`) and maps it into the local placeholder `$SLACK_TOKEN` at the top of its recipe.

**Required preamble in every caller recipe:**

```bash
# Replace MYAPP_SLACK_TOKEN with the caller-defined env var name.
SLACK_TOKEN="${MYAPP_SLACK_TOKEN:-}"
if [ -z "$SLACK_TOKEN" ]; then
  echo "Slack token not set. Create a Slack bot token with the required scopes" >&2
  echo "and export MYAPP_SLACK_TOKEN before running this step."                 >&2
  exit 1
fi
```

**Hard rules — do not break:**

- **No fallback chain.** Do not try `SLACK_BOT_TOKEN`, `SLACK_TOKEN`, or any other variable if the caller's variable is empty.
- **No cached token.** Do not write the token to a file or read it from a previous run.
- **No `echo "$SLACK_TOKEN"`.** Never log or print the token.
- **No defaults for `<LIST_ID>` / `<CHANNEL_ID>`.** Every recipe takes IDs as parameters; if the caller has not supplied them, fail loudly the same way as for the token.

## Set up a Slack app for a bot (MUST FOLLOW)

Read `references/app-setup.md` first, and do every step of it yourself; never hand a step to
the user. Its steps: 1 find the app, 2 create it from the manifest, 3 install, 4 Socket Mode,
5 move each token to the bot's host unseen, 6 channel and owner ids, 7 invite the bot,
8 restart the bot, 9 verify in Slack.

## Read on demand

**When a trigger below matches what you are about to do, read that file first** — before
you write, review or answer. The summary in this skill is not the full rule.

| When | Read |
|---|---|
| You read rows from a List — Recipe 2 (list items, extract `(item_id, ticket)` pairs) | `references/recipes.md` |
| You update a List item field or resolve column names → keys — Recipe 3 | `references/recipes.md` |
| You need a List's last-modified time or a staleness gate — Recipe 4 | `references/recipes.md` |
| You post a channel message — Recipe 5 | `references/recipes.md` |
| A call returned `"ok": false` and you need the error's meaning and caller-side fix | `references/errors.md` |

## Common errors

The error table (meaning and caller-side fix per Slack error) is in `references/errors.md`.

**Diagnostic one-liner** for any failed call — never just check the HTTP code; Slack returns HTTP 200 with `"ok": false`:

```bash
resp=$(curl -sS -X POST "https://slack.com/api/<method>" -H "Authorization: Bearer $SLACK_TOKEN" ... )
echo "$resp" | jq -e '.ok' >/dev/null || { echo "slack call failed: $resp" >&2; exit 1; }
```

## Defaults — workspace channels

This section applies only when no `<workspace>-slack` skill is loaded. A loaded workspace Slack
skill replaces this whole section. The facts come from the workspace registry
(`sadensmol-project` → `references/registry.md`): the Slack workspace (`slack.workspace` in
`.workspace/settings.json`) and each project's channel (`slack_channel` in
`.workspace/projects/<project>.json`). Folder or file missing: create it. Key missing: ask the user
for it once, write it, and go on.

- One Slack workspace for the whole workspace. Never a Slack workspace per project.
- One channel `#<project>` per project. `@Linear` is a member of every project channel.
- A feature never gets a channel. Discuss it in the thread of its feature-request message in
  `#<project>`. Post feature updates in that thread.
- When autopilot serves the project, its control room decides what an owner's top-level message in
  `#<project>` wants: an answer, a test, or a run on a new issue (`sadensmol-autopilot` →
  `references/control-room.md` → *Requests*). Discuss the feature in a thread reply to that message. A top-level `test` (or
  `test <repo>`) starts a test of the default branch instead; its thread collects bugs
  (`sadensmol-autopilot` → `references/feed.md` → *Test the default branch*).
- Linear's Slack side (notifications, routing, the `@Linear` bot) is in `sadensmol-linear` →
  `references/defaults.md` → *Linear and Slack*.
