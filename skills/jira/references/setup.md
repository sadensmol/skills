# First-Time Setup

Read this when the Backend check in `SKILL.md` prints `missing JIRA_API_TOKEN`, or the base URL / email cannot be resolved.

**Do every step yourself (MUST FOLLOW).** The user types only their own password or 2FA code
on the Atlassian sign-in page. Move the token unseen: never print, echo or log it, never put
it on a command line or in a repo file, and read the profile files by key name only.

1. **Base URL and email** (not secret). Take them from the env, a workspace skill's default or
   the registry; else ask the user once. Append the missing ones to `~/.profile`:
   `export JIRA_BASE_URL="https://<yourorg>.atlassian.net"` (no trailing slash) and
   `export JIRA_EMAIL="<email>"`.
2. **Create the token (Jira Cloud).** Open
   `https://id.atlassian.com/manage-profile/security/api-tokens` with the browser server that
   `sadensmol-router` → `references/browser-gate.md` selects. The user signs in when the page
   asks. Click **Create API token** (with scopes: grant Jira read/write; a classic token works
   too), give it a label and an expiry, and click **Create**. Atlassian shows it only once.
3. **Move it unseen into `~/.profile`.** Put a placeholder on the clipboard before the
   **Copy** click, check the clipboard by its prefix only, pipe it into the file, then clear
   the clipboard:

   ```bash
   printf empty | pbcopy                    # before the Copy click
   pbpaste | python3 -I -c 'import sys;print(sys.stdin.read().strip().startswith("ATATT"))'
   pbpaste | python3 -I -c 'import sys;sys.stdout.write("export JIRA_API_TOKEN=\""+sys.stdin.read().strip()+"\"\n")' >> "$HOME/.profile"
   chmod 600 "$HOME/.profile"; printf empty | pbcopy
   ```

4. **zsh** does not read `~/.profile`. When `~/.zprofile` lacks the line
   `[ -f ~/.profile ] && . ~/.profile` (`grep -qF`), append it.
5. **Verify.** This session's env was captured at launch, so start each Jira command with
   `. "$HOME/.profile" >/dev/null 2>&1;` until the session restarts. Run the Backend check,
   then `/rest/api/2/myself`: 200 with the account = ready; 401/403 = fix the email, the
   token or its scopes. Then continue with the user's original request.

> Jira **Server / Data Center** (self-hosted) has no id.atlassian.com: create a **Personal
> Access Token** under the Jira profile → Personal Access Tokens, the same way. It is sent as
> a Bearer header instead of basic auth (see `references/rest.md`).
