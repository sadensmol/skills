# Browser gate

Read this before the first browser tool call of a task.

Before the first browser tool call of a task — any URL, Google Sheet / Doc, dashboard, partner
docs — read the active workspace's browser policy (its router names the file) and the harness
`browser` capability. Use the server that the workspace policy names first. With no workspace
policy, use `browser.server` of the workspace's `.workspace/workspace.json` when it is set.

Otherwise, read `$HOME/.agents/sadensmol-browser-routes.json` when present.
It holds a JSON array of local routes, each with `server` and either `workspace` or `cwd`.
Match `workspace` exactly against the current session's agterm workspace name.
When `AGTERM_WORKSPACE_ID` exists, load `sadensmol-agterm` to resolve that workspace;
never use the GUI's active workspace instead.
Prefer a workspace match, then the longest matching `cwd` ancestor of the session directory.
Match whole path components, not substrings. With no match, use `playwright-extension`.
Keep machine paths and workspace names in this local file, outside the skills repository.
Keep extension tokens in private MCP configuration, never in skills or route files.
Configure `PLAYWRIGHT_MCP_EXTENSION_TOKEN` on the selected server at startup.

Use only the selected server; never pick a profile or use another browser tool.
If that server is missing, stop and say so. A generic browser skill cannot override this gate.

**"Extension did not connect" (MUST FOLLOW).** The error names the Chrome profile it opened.
Never retry the call. Compare that profile with the server's `--profile-dir-name` and token
in the private MCP configuration, fix the configuration, reconnect the server, then call once.

Never take a credential from a page: no token, cookie or `localStorage` / `sessionStorage`
value, and no API call made with the user's own web session. Never save an auth request or
response body (SAML, OAuth) to a file. When the configured token fails, stop and ask.
On a page that shows a token or key (an OAuth or API-token settings page), take no page
snapshot or screenshot: read only the element you need. A snapshot file keeps the value.

The browser server writes files only under its allowed roots (the session's folders), never
the harness scratch dir. Page code has no Node `require`: return the data from the page.

One exception: a read-only query to a site's own API, run inside that site's page by the selected
server, is allowed when the workspace's browser policy names that site and API. The session stays in
the page: never copy a credential out, and never replay the call from another client.

## A disabled button means an empty required field (MUST FOLLOW)

Before you say a form or dialog is blocked, read all of it. Scroll every scroll container to
the end, or list every control in the dialog, also the ones below the fold. A disabled
*Next*, *Submit* or *Create* button means a required field is still empty: find that field,
fill it, then go on. Example: a create-from-manifest dialog keeps *Next* disabled until you
pick the workspace, and that picker sits under the long manifest editor. Never report
"blocked" or ask the user after reading only the visible part of a form.

## Profile sites: plan first (MUST FOLLOW)

Any task that changes something on LinkedIn or Upwork starts with a plan, never with a click:
every change it makes (the field or setting, the old value, the new value, who sees it). Show
the plan on a question page (`harness/README.md` → *ask-user inside agterm*), wait for the
owner's approval, then do only the approved changes. A changed plan is approved again. Reading
the account and measuring need no plan.

## A change other people can see needs the owner's word (MUST FOLLOW)

On an account of the owner, change what other people can see only when the owner named that exact
change: a status or visibility switch (such as *Open to Work*), public profile text, a post, a
connection request, a shared setting. A broad request ("make my profile more attractive") names
none of them. Prepare the change, then ask on a question page (`harness/README.md` → *ask-user
inside agterm*) and do only what the owner approves. Private settings that only the owner sees
need no question.
