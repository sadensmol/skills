# Show in a companion page

Read this before you open the first page of the session.

Anything you show the user to look at or listen to (a report, table, diagram, diff, audio,
draft) goes in a local HTML page, opened as a page companion of this session. Never ask the
user to open a scratch file, an `.md` file or any other path, and never hand over a path
instead of the page. A plain chat answer stays in chat; plannotator gates stay in
plannotator. The no-publishing rule still binds: the page stays local.

```bash
agtermctl session overlay open --html <file> --companion --target "$AGTERM_SESSION_ID" --socket "$AGTERM_SOCKET"
```

- No `--follow`. Without `--target`, the page lands on the session the user has selected.
- Open a page once and keep the companion id it prints. To change it, rewrite the file and run
  `agtermctl session overlay reload --target <companion id> --socket "$AGTERM_SOCKET"`; never open
  a second copy.
- Inside agterm, a failed open is an error: report it. Outside agterm (`AGTERM_ENABLED` unset),
  run `open <file>` on the HTML page and say so in chat.
- Style the page in the plannotator theme: `sadensmol-review` → `references/plannotator.md` → *Theme*.
- A PDF goes through `sadensmol-task` → `scripts/pdf-page.py`, never an iframe/embed/object.
