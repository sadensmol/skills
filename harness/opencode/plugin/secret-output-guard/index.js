// OpenCode twin of plugin/hooks/secret-output-guard.py (Claude Code PreToolUse, Antigravity pre-tool):
// a shell command that prints secret-bearing config is refused. The rule lives in the Python file
// only; this plugin asks it. OpenCode 2 server plugin: default export `{ id, setup }`, no import outside node.
import { spawnSync } from "node:child_process"
import { dirname, join } from "node:path"
import { fileURLToPath } from "node:url"

export const GUARD = join(dirname(fileURLToPath(import.meta.url)), "..", "..", "..", "..", "plugin", "hooks", "secret-output-guard.py")

// The reason to refuse a shell command, or undefined. A guard that cannot run allows the call.
export const reasonFor = (command, run = spawnSync) => {
  if (typeof command !== "string" || command === "") return undefined
  const r = run("python3", ["-I", GUARD, "--check"], { input: command, encoding: "utf8", timeout: 10000 })
  if (r?.status !== 2) return undefined
  return (r.stderr || r.stdout || "").trim() || "guard: secret-bearing config output"
}

export const makeHook = (run = spawnSync) => (event) => {
  if (event?.tool !== "shell" && event?.tool !== "bash") return
  const reason = reasonFor(event?.input?.command, run)
  if (reason) throw new Error(reason)
}

export default {
  id: "secret-output-guard",
  setup: (ctx) => {
    ctx.tool.hook("execute.before", makeHook())
  },
}
