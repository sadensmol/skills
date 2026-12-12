---
name: sadensmol-slack
description: |
  Direct Slack Web API recipes (Lists + chat) for use from other skills. Use when
  another skill needs to read items from a Slack List, update a List item field,
  read last-modified timestamps on a List, or post a message to a Slack channel
  via curl. Caller supplies the bot token via a caller-named env var (the skill
  uses a local $SLACK_TOKEN placeholder); if no token is found, stop and ask the
  user to create one — never fall back. Trigger when a calling skill mentions
  Slack Lists, Slack channel posting, or references this skill by name. Also use
  to set up or change the Slack app of a bot: create it from a manifest, add a
  slash command, install or reinstall it, move its tokens to the host that runs
  the bot, invite it to a channel, or when Slack says "/<command> is not a valid
  command" or a bot logs that it has no Slack keys. Its defaults say which
  channels a workspace has (one per project, none per feature); a workspace's
  own `<workspace>-slack` skill replaces them.
---

# Slack — direct Web API recipes

This skill is a recipe book for **other skills**. It does not run anything on its own. Consuming skills (e.g. a `release-prep` skill) copy these recipes into their own bodies, fill in IDs, and run them in a shell.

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

**You do every step yourself, start to end. Never hand a step to the user** (MUST FOLLOW):
not "paste the token", not "run this command", not "reinstall the app". The user's only
steps are a sign-in that the page asks for and their own password on a third-party login
page. A Slack app, its install and its tokens for the user's own bot are setup work you own.

1. **Find the app first.** List the apps (`https://api.slack.com/apps`), and read which app
   the running bot's token belongs to (`auth.test`, then `bots.info`; print ids only). Check
   the bot's own state on its host too: an empty env file or a log line such as "no Slack
   keys" means the bot never ran, and no app may exist.
2. **No app → create it** from the repo's manifest on the default branch of the remote,
   never from a local checkout that may be behind: **Create New App → From a manifest**,
   the workspace from the registry. Type the manifest as one line of JSON: the editor
   auto-indents typed YAML. Read the editor text back before **Next**.
3. **Install** (or reinstall after a manifest change). Before **Allow**, check that the
   consent URL's `scope=` lists exactly the manifest's bot scopes; more scopes → stop and ask.
4. **Socket Mode:** **Basic Information → App-Level Tokens → Generate Token and Scopes**,
   scope `connections:write`.
5. **Move each token to the bot's host without seeing it** (MUST FOLLOW). Put a placeholder
   on the clipboard, click the page's **Copy** button (OAuth & Permissions → Bot User OAuth
   Token; the app-level token's dialog → **Copy token**), check the clipboard by its prefix
   only, then pipe it straight into the host's env file, then clear the clipboard:

   ```bash
   printf empty | pbcopy                    # before the Copy click
   pbpaste | python3 -I -c 'import sys,re;t=sys.stdin.read().strip();print(bool(re.fullmatch(r"xoxb-[A-Za-z0-9-]+",t)))'
   pbpaste | python3 -I -c 'import sys;sys.stdout.write("SLACK_BOT_TOKEN="+sys.stdin.read().strip()+"\n")' \
     | ssh <host> 'cat >> <env file> && chmod 600 <env file>'
   printf empty | pbcopy
   ```

   The value never reaches your output, a screenshot read or a command line. Print the
   env file's key names only (`awk -F= '{print $1}'`).
6. **Channel and owner ids** (not secrets): read them with an existing bot token of the
   workspace (`conversations.list`, print id and name only) and from the registry. Write
   them to the same env file.
7. **Invite the bot** to its channel: type `/invite @<bot>` in the channel and pick the
   app in the mention list.
8. **Restart the bot** so it reads the env file (for compose: `docker compose up -d`), and
   read its log until it says it is connected.
9. **Verify in Slack**: run the command the user asked for and read the bot's answer. When
   the answer holds a link or starts a flow, open the link and drive the flow to the result
   it promises. A posted link is not proof. A step that is not verified is not done.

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
(`sadensmol-project` → *Registry*): the Slack workspace (`slack.workspace` in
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
  *Linear and Slack*.
