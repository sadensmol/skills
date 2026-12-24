// OpenCode twin of plugin/hooks/autopilot-ask-guard.py (Claude Code PreToolUse, Antigravity pre-tool):
// inside an autopilot run worktree the `question` tool and `agtermctl ask|pick` are refused.
// The rule lives in the Python file only; this plugin asks it. OpenCode 2 server plugin: default
// export `{ id, setup }`, no import outside node.
import { spawnSync } from "node:child_process"
import { dirname, join } from "node:path"
import { fileURLToPath } from "node:url"

export const GUARD = join(dirname(fileURLToPath(import.meta.url)), "..", "..", "..", "..", "plugin", "hooks", "autopilot-ask-guard.py")
const RUNS = ".autopilot-runs"

// The reason to refuse a tool call, or undefined. A guard that cannot run allows the call.
export const reasonFor = (event, cwd, run = spawnSync) => {
  const dir = cwd || process.cwd()
  if (!dir.split("/").includes(RUNS)) return undefined
  const command = typeof event?.input?.command === "string" ? event.input.command : ""
  const r = run("python3", ["-I", GUARD, "--check", "--tool", String(event?.tool || ""), "--cwd", dir],
    { input: command, encoding: "utf8", timeout: 10000 })
  if (r?.status !== 2) return undefined
  return (r.stderr || r.stdout || "").trim() || "guard: Autopilot run: never ask the owner here."
}

export const makeHook = (directory, run = spawnSync) => (event) => {
  const reason = reasonFor(event, event?.input?.workdir || directory, run)
  if (reason) throw new Error(reason)
}

export default {
  id: "autopilot-ask-guard",
  setup: (ctx) => {
    ctx.tool.hook("execute.before", makeHook(ctx.location?.directory))
  },
}
