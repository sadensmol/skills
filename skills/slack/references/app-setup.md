# Set up a Slack app for a bot

Read this before you create, change, install or reinstall the Slack app of a bot, move its
tokens, or invite it to a channel (`SKILL.md` → *Set up a Slack app for a bot*).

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
