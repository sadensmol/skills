# More agtermctl areas

The rarer areas of the command summary in `SKILL.md`. Read this before you use one of them.
Run `agtermctl <area> <cmd> --help` for exact flags, and read the area's section in
`reference.md` before you rely on a flag, a return shape or a refusal.

- **window** (`## window`) — `new`, `list`, `select`, `go`, `close`, `rename`, `delete`, `resize`,
  `move`, `zoom`, `fullscreen`, `minimize`, `remote open HOST` (a window mirroring a Linux host's agterm-server), `remote list` (`remotes.conf` hosts,
  `self: true` on this Mac).
- **remote server** (`## remote server`) — what `agtermctl` on an agterm-server host serves and refuses;
  `session detach`/`reattach`, `workspace detach`.
- **server** (`## server`) — `server install HOST`: install or upgrade agterm-server on a Linux host over ssh.
- **surface** (`## surface`) — `surface zoom`, `surface cursor`.
- **dashboard** (`## dashboard`) — `dashboard <ids…>` / `--mru` / `--close`, `--font-size N` /
  `--auto-size`.
- **quick** (`## quick`) — `quick show|hide|toggle`, `quick type`, `quick text`.
- **sidebar** (`## sidebar`) — show/hide/toggle, `mode`, `flagged-layout`, `density default|compact|toggle`,
  `expand`, `collapse`, `width`.
- **font** (`## font`) — `font inc|dec|reset [--pane left|right|scratch]`.
- **browser** (`## browser`) — `browser clear` (drop `--persistent` page logins), `browser links [browser|overlay|overlay95|overlay75|overlay50]`
  (where a clicked terminal link opens, full overlay or a 95/75/50% panel).
- **recent** (`## recent`) — `recent list`, `recent open [ID]` (reopen a closed session or workspace), `recent clear`.
- **config** (`## config`) — `config reload` (the agterm-scoped `ghostty.conf`).
- **theme** (`## theme`) — `theme list`, `theme set [name]`, `--dark <name>|none`.
- **restore** (`## restore`) — `restore capture`, `restore clear`, `restore mode [none|rerun|live]`.
- **zmx** (`## restore`) — `zmx list`, `screen NAME` (a closed window's pane as text), `prune`, `kill`,
  `reset`, `tree [HOST]`, `attach HOST SESSION [--companions] [--workspace W | --workspace-name NAME]`.
- **terminfo** (`## terminfo`) — `terminfo install DESTINATION`: install `xterm-ghostty` terminfo on a
  remote host over ssh (fixes `less`/`vim` "terminal not fully functional"). Local-only, no socket.
- **phone** (`## phone`) — `phone pair|list|remove`: the iPhones allowed to reach this host over ssh (the agterm
  iPhone app views sessions and gets an alert when a session turns `blocked`). Local-only, no socket.
- **update** (`## update`) — `update check`: ask the app's feed for a newer version and open the update window.
