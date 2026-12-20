// OpenCode twin of plugin/hooks/guard-approval.py (Claude Code PreToolUse, Antigravity pre-tool):
// a secret-scan bypass, or `gh pr merge` with failing checks, needs an answered `question` this turn.
// The rule and the reading of the session's turn live in the Python file only (`--harness
// opencode`); this plugin asks it. OpenCode 2 server plugin: default export `{ id, setup }`, no
// import outside node.
import { spawnSync } from "node:child_process"
import { dirname, join } from "node:path"
import { fileURLToPath } from "node:url"

export const GUARD = join(dirname(fileURLToPath(import.meta.url)), "..", "..", "..", "..", "plugin", "hooks", "guard-approval.py")
// the shell, file-writing and patch tools the guard always checks; any other tool reaches it
// when its input names the allow file (unknown file tools are checked, not skipped)
export const TOOLS = ["shell", "bash", "background_shell", "write", "edit", "multiedit", "patch", "apply_patch"]
const ALLOW_FILE = ".secret-scan-allow"
// tools that only read: never sent to the guard
export const READ_ONLY = ["read", "glob", "grep", "list", "webfetch"]

// The reason to refuse a tool call, or undefined. A guard that cannot run allows the call.
export const reasonFor = (event, cwd, run = spawnSync) => {
  if (READ_ONLY.includes(event?.tool)) return undefined
  if (!TOOLS.includes(event?.tool) && !JSON.stringify(event?.input ?? {}).toLowerCase().includes(ALLOW_FILE)) return undefined
  const payload = { tool_name: event.tool, tool_input: event.input || {}, session_id: event.sessionID || "" }
  const r = run("python3", ["-I", GUARD, "--harness", "opencode"],
    { input: JSON.stringify(payload), encoding: "utf8", timeout: 30000, cwd: cwd || process.cwd() })
  if (r?.status !== 2) return undefined
  return (r.stderr || r.stdout || "").trim() || "guard: ask the user first"
}

export const makeHook = (directory, run = spawnSync) => (event) => {
  const reason = reasonFor(event, event?.input?.workdir || directory, run)
  if (reason) throw new Error(reason)
}

export default {
  id: "guard-approval",
  setup: (ctx) => {
    ctx.tool.hook("execute.before", makeHook(ctx.location?.directory))
  },
}
