import assert from "node:assert/strict"
import { existsSync } from "node:fs"
import test from "node:test"
import plugin, { GUARD, makeHook, reasonFor } from "./index.js"

const GT = "go " + "test"
const TASK = "/w/.worktrees/abc-1-x/repo"

test("the guard file exists where the plugin looks for it", () => {
  assert.ok(existsSync(GUARD), GUARD)
})

test("a plain go test in a task worktree is refused, with the guard's reason", () => {
  assert.match(reasonFor(GT + " ./...", TASK), /run-check\.py/)
  assert.throws(() => makeHook(TASK)({ tool: "shell", input: { command: GT + " ./..." } }), /guard/)
})

test("a wrapped run, a run outside a task and another tool pass", () => {
  assert.equal(reasonFor("python3 run-check.py --base b -- " + GT + " ./...", TASK), undefined)
  assert.equal(reasonFor(GT + " ./...", "/w/repo"), undefined)
  assert.doesNotThrow(() => makeHook(TASK)({ tool: "read", input: { path: "x_test.go" } }))
})

test("a guard that cannot run allows the call", () => {
  assert.equal(reasonFor(GT + " ./...", TASK, () => ({ status: null, error: new Error("ENOENT") })), undefined)
})

test("the plugin registers one execute.before hook", () => {
  const hooks = []
  plugin.setup({ location: { directory: TASK }, tool: { hook: (name, fn) => hooks.push([name, fn]) } })
  assert.equal(hooks.length, 1)
  assert.equal(hooks[0][0], "execute.before")
})
