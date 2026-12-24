# Restore modes and launching a program

Read this before you reason about what survives a quit, restart or crash, or before you start
a program in a session (`SKILL.md` → *Restore modes and launching*).

## Restore modes

**Settings ▸ General ▸ Restore sessions** (global, applies after restarting agterm) picks **Fresh shells**,
**Re-run commands**, or **Live sessions** (primary and split panes run through zmx and reattach to the
same process; needs zsh or fish as the login shell). **Before reasoning about what survives a quit, restart or
crash** — capture, the cases that fall back to a fresh shell, `backedByZmx`, reattach limits — read the
`## restore modes` section of `reference.md`.

**A remote session never stays closed after agterm closes (MUST FOLLOW).** A newer agterm saves a row made by
`zmx attach` and attaches it again at relaunch (`## restore`); an older one drops it while the session keeps running
on the host. When such a row is missing after a relaunch, attach it again: `zmx tree HOST` for its id, `zmx attach HOST ID --window "$AGTERM_WINDOW_ID"`,
then `session move --after` the session it followed, in the same workspace. Never bring it back through a
remote window (`SKILL.md` → *Never open agterm windows*).

## Launching a program in a session

**Bind it at creation.** `session new --command` (and `scratch --command`) makes the program the session
process, so no shell line is involved:

```bash
agtermctl session new --cwd ~/proj --name worker \
  --command "zsh -lc 'claude \"\$(cat ~/brief.md)\"'"   # GUI PATH: wrap a non-default binary
```

The session closes when this command exits unless `--wait` holds the final output. In Live sessions mode the
command is a create-only zmx payload, which bypasses the 1,024-byte PTY input cap. A surviving daemon ignores
the payload; a new daemon runs it. A command that ends within a moment of the pane's creation can lose its
output and leave only `agterm: session is gone`. After a clean quit, a missing daemon
replays the captured running command inside a new persistent shell, except in the fresh-shell cases
listed under `## restore modes` in `reference.md`.

**Never type into a session where a person or another agent works (MUST FOLLOW):** its input
field is theirs, and a draft there gets sent with your line. Hand a line to another agent through
its own channel: the tool's own inbox when it has one, else the target pane's `msg` mailbox
(`msg send --to SESSION:PANE`). `session type` drives only a program that you started, in a pane
that you own.

`session type` drives an ALREADY-RUNNING program — it is not a launcher. Its keystrokes land in a line
buffer you do not own: a newline submits (a multi-line brief becomes N premature Enters), and the user
or a concurrent agent writes to that same buffer. An untargeted `session type` from another agent hits
whatever is `active`, and `session new` focuses — so a just-created session is briefly `active`, a stray
prompt concatenates with yours, and the program starts on the merged line. (`--no-select` skips the
focus, but the newline and shared-buffer hazards of `type`-as-launcher remain — `--command` is still the
rule.) After `--command`, confirm in `tree --json` that the new node's `foreground` shows your program running, not a bare shell prompt.
