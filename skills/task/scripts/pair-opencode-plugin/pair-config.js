// Shared by server.js and tui.js: the pair session bound in <directory>/.pair/config.json.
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
