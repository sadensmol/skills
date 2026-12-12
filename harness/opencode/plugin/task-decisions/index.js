// OpenCode twin of plugin/hooks/compact-decisions.py (Claude Code SessionStart "compact"):
// when a session is compacted, the task's user decisions log goes into the compaction
// context, so the summary keeps them. Retro 2026-12-12. No import outside node.
import { existsSync, readFileSync } from "node:fs"
import { dirname, join } from "node:path"

const LIMIT = 12000

const find = (start) => {
  let d = start
  for (;;) {
    const f = join(d, ".task-user-decisions.md")
    if (existsSync(f)) return f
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
