// OpenCode twin of plugin/hooks/cleanup-notify.py (Claude Code Stop, Antigravity stop): when a turn
// ends in a task worktree and the reply says `Cleanup: safe`, the user gets one agterm notification.
// The rule lives in the Python file only; this plugin asks it on the `experimental.idle` hook (the end
// of a turn). OpenCode cannot continue a turn here, so this twin only notifies.
// OpenCode 2 server plugin: default export `{ id, setup }`, no import outside node.
import { spawn } from "node:child_process"
import { dirname, join } from "node:path"
import { fileURLToPath } from "node:url"

export const SCRIPT = join(dirname(fileURLToPath(import.meta.url)), "..", "..", "..", "..", "plugin", "hooks", "cleanup-notify.py")

const TIMEOUT_MS = 30000

// The plugin runs inside the OpenCode server, and the script reads the session's last reply from
// that server (`opencode api`). A synchronous child blocked the server until the CLI gave it up
// as unresponsive and restarted it, which re-prompted the session, which ended a turn again: a
// restart loop. So the child is async, and it leads its own process group for the bound.
export const runScript = (args, input, timeoutMs = TIMEOUT_MS) =>
  new Promise((done) => {
    const child = spawn("python3", args, { stdio: ["pipe", "ignore", "ignore"], detached: true })
    const timer = setTimeout(() => {
      try {
        process.kill(-child.pid, "SIGKILL")
      } catch {
        // the group is gone already
      }
      done({ status: null })
    }, timeoutMs)
    child.on("error", () => {
      clearTimeout(timer)
      done({ status: null })
    })
    child.on("close", (status) => {
      clearTimeout(timer)
      done({ status })
    })
    child.stdin.on("error", () => {})
    child.stdin.end(input)
  })

// Run the shared script for one ended turn; a script that cannot run changes nothing.
export const makeHook = (directory, run = runScript) => async (event) => {
  if (!event?.sessionID) return
  // background work of this session still runs: the turn is not the end of the work
  if ((event.background || []).some((b) => !b?.sessionID || b.sessionID === event.sessionID)) return
  const input = JSON.stringify({ opencode_session: event.sessionID, cwd: directory || process.cwd() })
  try {
    await run(["-I", SCRIPT], input)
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
