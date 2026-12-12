import assert from "node:assert/strict"
import { mkdtempSync, mkdirSync, writeFileSync, rmSync } from "node:fs"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { fileURLToPath } from "node:url"
import { spawnSync } from "node:child_process"
import test from "node:test"
import { TaskDecisions } from "./index.js"

const hook = fileURLToPath(new URL("../../../../plugin/hooks/compact-decisions.py", import.meta.url))

for (const harness of ["Claude Code", "OpenCode"]) {
  for (const scenario of [
    { name: "restores the current worktree log", worktree: true, log: true, expected: "BRANCH_DECISION" },
    { name: "does not read a primary log outside the worktree", worktree: true, log: false, expected: "" },
    { name: "restores an ordinary task log from its parent", worktree: false, log: false, expected: "PRIMARY_DECISION" },
  ]) {
    test(`${harness}: ${scenario.name}`, { concurrency: true }, async (t) => {
      const root = mkdtempSync(join(tmpdir(), "task-decisions-"))
      t.after(() => rmSync(root, { recursive: true, force: true }))
      writeFileSync(join(root, ".task-user-decisions.md"), "PRIMARY_DECISION")
      const base = scenario.worktree ? join(root, ".worktrees", "current") : root
      const directory = join(base, "project", "subdirectory")
      mkdirSync(directory, { recursive: true })
      if (scenario.log) writeFileSync(join(base, ".task-user-decisions.md"), "BRANCH_DECISION")

      let context
      if (harness === "Claude Code") {
        const result = spawnSync("python3", ["-I", hook], {
          input: JSON.stringify({ cwd: directory }),
          encoding: "utf8",
          timeout: 5000,
        })
        assert.equal(result.status, 0, result.stderr)
        context = result.stdout.trim() ? JSON.parse(result.stdout).hookSpecificOutput.additionalContext : ""
      } else {
        const hooks = await TaskDecisions({ directory })
        const output = { context: [] }
        await hooks["experimental.session.compacting"]({}, output)
        context = output.context.join("\n")
      }

      if (!scenario.expected) assert.equal(context, "")
      else {
        assert.ok(context.includes(scenario.expected))
        if (scenario.worktree) assert.ok(!context.includes("PRIMARY_DECISION"))
      }
    })
  }
}
