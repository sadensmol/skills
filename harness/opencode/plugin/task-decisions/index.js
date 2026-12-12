// OpenCode twin of plugin/hooks/compact-decisions.py (Claude Code SessionStart "compact"):
// when a session is compacted, the task's user decisions log goes into the compaction
// context, so the summary keeps them. No import outside node.
import { existsSync, readFileSync, realpathSync } from "node:fs"
import { basename, dirname, join } from "node:path"

const LIMIT = 12000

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

export const TaskDecisions = async ({ directory }) => ({
  "experimental.session.compacting": async (_input, output) => {
    try {
      const f = find(directory || process.cwd())
      if (!f) return
      let text = readFileSync(f, "utf8")
      if (text.length > LIMIT) text = "…(older entries cut)\n" + text.slice(-LIMIT)
      output.context.push(
        `The user's logged decisions for this task (${f}). Keep every one in the summary; ` +
          `they win over PLAN.md and are never re-opened:\n\n${text}`,
      )
    } catch {}
  },
})
