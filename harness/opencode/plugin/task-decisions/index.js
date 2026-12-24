// OpenCode twin of plugin/hooks/compact-decisions.py (Claude Code SessionStart "compact"):
// when a session is compacted, the task's user decisions log goes into the compaction
// system prompt, so the summary keeps them. OpenCode 2 server plugin: default export
// `{ id, setup }`. No import outside node. The text stays within `max_chars` of
// plugin/hooks/task-decisions.json, the size the Claude Code twin uses; a longer log keeps
// its newest entries.
import { existsSync, readFileSync, realpathSync } from "node:fs"
import { basename, dirname, join } from "node:path"
import { fileURLToPath } from "node:url"

const SIZE_FILE = join(dirname(fileURLToPath(import.meta.url)), "..", "..", "..", "..", "plugin", "hooks", "task-decisions.json")
const CUT = "…(older entries cut)\n"

const find = (start) => {
  let d = realpathSync(start)
  let boundary = null
  let parent = d
  for (;;) {
    const up = dirname(parent)
    if (basename(up) === ".worktrees") {
      boundary = parent
      break
    }
    if (up === parent) break
    parent = up
  }
  for (;;) {
    const f = join(d, ".task-user-decisions.md")
    if (existsSync(f)) return f
    if (d === boundary) return null
    const up = dirname(d)
    if (up === d) return null
    d = up
  }
}

// Pure helper: the decisions text for a directory, or "" when the task has no log.
export const decisionsText = (directory) => {
  try {
    const f = find(directory || process.cwd())
    if (!f) return ""
    let text = readFileSync(f, "utf8")
    const head =
      `The user's logged decisions for this task (${f}). Keep every one in the summary; ` +
      `they win over PLAN.md and are never re-opened:\n\n`
    const room = JSON.parse(readFileSync(SIZE_FILE, "utf8")).max_chars - head.length
    if (text.length > room) {
      const keep = room - CUT.length
      text = CUT + (keep > 0 ? text.slice(-keep) : "")
    }
    return head + text
  } catch {
    return ""
  }
}

export default {
  id: "task-decisions",
  setup: (ctx) => {
    const directory = ctx.location?.directory
    ctx.session.hook("compaction", (event) => {
      const text = decisionsText(directory)
      if (text && Array.isArray(event?.system)) event.system.push({ type: "text", text })
    })
  },
}
