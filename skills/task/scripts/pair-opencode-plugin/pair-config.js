// Shared by server.js and tui.js: the pair session bound in <directory>/.pair/config.json, and the
// single-agent session of the same task recorded in <directory>/.task-stage.
import { readFileSync } from "node:fs"
import { join } from "node:path"

// The bound pair session id, or null while unbound (pair.py launch binds it) or without a pair config.
export const pairSession = (directory) => {
  try {
    const cfg = JSON.parse(readFileSync(join(directory, ".pair", "config.json"), "utf8"))
    return cfg?.opencode?.session || null
  } catch {
    return null
  }
}

// The single-agent session of the task (`task switch --single` beside a live pair), or null. pair.py
// records it as opencode_session in <directory>/.task-stage. It is the user's own session, never a
// stray one: the plugin leaves it alone.
export const singleSession = (directory) => {
  try {
    const rec = JSON.parse(readFileSync(join(directory, ".task-stage"), "utf8"))
    return typeof rec?.opencode_session === "string" && rec.opencode_session ? rec.opencode_session : null
  } catch {
    return null
  }
}
