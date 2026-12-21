// OpenCode twin of plugin/hooks/guard-approval.py (Claude Code PreToolUse, Antigravity pre-tool):
// a secret-scan bypass, or `gh pr merge` with failing checks, needs an answered `question` this turn.
// The rule and the reading of the session's turn live in the Python file only (`--harness
// opencode`); this plugin asks it. OpenCode 2 server plugin: default export `{ id, setup }`, no
// import outside node.
import { spawn } from "node:child_process"
import { dirname, join } from "node:path"
import { fileURLToPath } from "node:url"

export const GUARD = join(dirname(fileURLToPath(import.meta.url)), "..", "..", "..", "..", "plugin", "hooks", "guard-approval.py")
// the shell, file-writing and patch tools the guard always checks; any other tool reaches it
// when its input names the allow file (unknown file tools are checked, not skipped)
export const TOOLS = ["shell", "bash", "background_shell", "write", "edit", "multiedit", "patch", "apply_patch"]
const ALLOW_FILE = ".secret-scan-allow"
// tools that only read: never sent to the guard
export const READ_ONLY = ["read", "glob", "grep", "list", "webfetch"]
const TIMEOUT_MS = 30000

// The plugin runs inside the OpenCode server, and the guard reads the session's turn from that
// server (`opencode api`): a synchronous child froze the server until the CLI restarted it. So
// the child is async, and it leads its own process group for the bound.
export const runGuard = (args, input, cwd, timeoutMs = TIMEOUT_MS) =>
  new Promise((done) => {
    const child = spawn("python3", args, { cwd, stdio: ["pipe", "pipe", "pipe"], detached: true })
    const timer = setTimeout(() => {
      try {
        process.kill(-child.pid, "SIGKILL")
      } catch {
        // the group is gone already
      }
      done({ status: null, stdout: "", stderr: "" })
    }, timeoutMs)
    let stdout = ""
    let stderr = ""
    child.stdout.setEncoding("utf8")
    child.stderr.setEncoding("utf8")
    child.stdout.on("data", (chunk) => (stdout += chunk))
    child.stderr.on("data", (chunk) => (stderr += chunk))
    child.on("error", () => {
      clearTimeout(timer)
      done({ status: null, stdout: "", stderr: "" })
    })
    child.on("close", (status) => {
      clearTimeout(timer)
      done({ status, stdout, stderr })
    })
    child.stdin.on("error", () => {})
    child.stdin.end(input)
  })

// The reason to refuse a tool call, or undefined. A guard that cannot run allows the call.
export const reasonFor = async (event, cwd, run = runGuard) => {
  if (READ_ONLY.includes(event?.tool)) return undefined
  if (!TOOLS.includes(event?.tool) && !JSON.stringify(event?.input ?? {}).toLowerCase().includes(ALLOW_FILE)) return undefined
  const payload = { tool_name: event.tool, tool_input: event.input || {}, session_id: event.sessionID || "" }
  let r
  try {
    r = await run(["-I", GUARD, "--harness", "opencode"], JSON.stringify(payload), cwd || process.cwd())
  } catch {
    return undefined
  }
  if (r?.status !== 2) return undefined
  return (r.stderr || r.stdout || "").trim() || "guard: ask the user first"
}

export const makeHook = (directory, run = runGuard) => async (event) => {
  const reason = await reasonFor(event, event?.input?.workdir || directory, run)
  if (reason) throw new Error(reason)
}

export default {
  id: "guard-approval",
  setup: (ctx) => {
    ctx.tool.hook("execute.before", makeHook(ctx.location?.directory))
  },
}
