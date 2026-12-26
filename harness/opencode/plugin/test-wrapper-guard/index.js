// OpenCode twin of plugin/hooks/test-wrapper-guard.py (Claude Code PreToolUse, Antigravity pre-tool):
// in a task worktree, `go test` runs only through run-check.py. The rule lives in the Python file
// only; this plugin asks it. OpenCode 2 server plugin: default export `{ id, setup }`, no import outside node.
import { spawnSync } from "node:child_process"
import { dirname, join } from "node:path"
import { fileURLToPath } from "node:url"

export const GUARD = join(dirname(fileURLToPath(import.meta.url)), "..", "..", "..", "..", "plugin", "hooks", "test-wrapper-guard.py")

// The reason to refuse a shell command, or undefined. A guard that cannot run allows the call.
export const reasonFor = (command, cwd, run = spawnSync) => {
  if (typeof command !== "string" || command === "") return undefined
  const r = run("python3", ["-I", GUARD, "--check", "--cwd", cwd || process.cwd()], { input: command, encoding: "utf8", timeout: 10000 })
  if (r?.status !== 2) return undefined
  return (r.stderr || r.stdout || "").trim() || "guard: run go test through run-check.py"
}

// A refusal of a command the guards refused before gets a repeat line first (plugin/hooks/guard-repeat.py).
const REPEAT = join(dirname(fileURLToPath(import.meta.url)), "..", "..", "..", "..", "plugin", "hooks", "guard-repeat.py")
export const withRepeat = (command, reason, run = spawnSync) => {
  try {
    const r = run("python3", ["-I", REPEAT, "--note"], { input: JSON.stringify({ command, reason }), encoding: "utf8", timeout: 5000 })
    return (r?.status === 0 && (r.stdout || "").trim()) || reason
  } catch {
    return reason
  }
}

export const makeHook = (directory, run = spawnSync) => (event) => {
  if (event?.tool !== "shell" && event?.tool !== "bash") return
  const reason = reasonFor(event?.input?.command, event?.input?.workdir || directory, run)
  if (reason) throw new Error(withRepeat(String(event?.input?.command ?? ""), reason, run))
}

export default {
  id: "test-wrapper-guard",
  setup: (ctx) => {
    ctx.tool.hook("execute.before", makeHook(ctx.location?.directory))
  },
}
