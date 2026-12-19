// OpenCode twin of plugin/hooks/cleanup-notify.py (Claude Code Stop, Antigravity stop): when a turn
// ends in a task worktree and the reply says `Cleanup: safe`, the user gets one agterm notification.
// The rule lives in the Python file only; this plugin asks it on the `experimental.idle` hook (the end
// of a turn). OpenCode cannot continue a turn here, so this twin only notifies.
// OpenCode 2 server plugin: default export `{ id, setup }`, no import outside node.
import { spawnSync } from "node:child_process"
import { dirname, join } from "node:path"
import { fileURLToPath } from "node:url"

export const SCRIPT = join(dirname(fileURLToPath(import.meta.url)), "..", "..", "..", "..", "plugin", "hooks", "cleanup-notify.py")

// Run the shared script for one ended turn; a script that cannot run changes nothing.
export const makeHook = (directory, run = spawnSync) => (event) => {
  if (!event?.sessionID) return
  // background work of this session still runs: the turn is not the end of the work
  if ((event.background || []).some((b) => !b?.sessionID || b.sessionID === event.sessionID)) return
  const input = JSON.stringify({ opencode_session: event.sessionID, cwd: directory || process.cwd() })
  try {
    run("python3", ["-I", SCRIPT], { input, encoding: "utf8", timeout: 30000 })
  } catch {
    // never break the session
  }
}

export default {
  id: "cleanup-notify",
  setup: (ctx) => {
    ctx.session.hook("experimental.idle", makeHook(ctx.location?.directory))
  },
}
