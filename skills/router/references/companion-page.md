# Open companion pages only on request

Read this before you open the first page of the session.

Keep reports, tables, diagrams, diffs, audio and drafts local. Open a page companion only
when the owner explicitly requests that page. Do not open reports for background work,
restore closed pages, or replace them with another copy. Give plain chat answers otherwise.
Never ask the owner to open a scratch path. Plannotator gates stay in plannotator.
The no-publishing rule still binds: a requested page stays local.

```bash
agtermctl session overlay open --html <file> --companion --target "$AGTERM_SESSION_ID" --socket "$AGTERM_SOCKET"
```

- For an explicitly requested page, use no `--follow`. Without `--target`, the page lands on the session the user has selected.
- Open a requested page once and keep the companion id it prints. Never reopen an owner-closed page without a new explicit request. To change it, rewrite the file and run
  `agtermctl session overlay reload --target <companion id> --socket "$AGTERM_SOCKET"`; never open
  a second copy.
- Inside agterm, a failed open is an error: report it. Outside agterm (`AGTERM_ENABLED` unset),
  run `open <file>` on the HTML page and say so in chat.
- Style the page in the plannotator theme: `sadensmol-review` → `references/plannotator.md` → *Theme*.
- A PDF goes through `sadensmol-task` → `scripts/pdf-page.py`, never an iframe/embed/object.
