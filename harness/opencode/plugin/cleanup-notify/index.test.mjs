import assert from "node:assert/strict"
import { existsSync } from "node:fs"
import test from "node:test"
import plugin, { SCRIPT, makeHook } from "./index.js"

test("the shared script exists where the plugin looks for it", () => {
  assert.ok(existsSync(SCRIPT), SCRIPT)
})

test("an ended turn runs the script with the session and the folder", () => {
  const calls = []
  makeHook("/w/.worktrees/abc-1-x", (...a) => calls.push(a))({ sessionID: "ses_1", background: [] })
  assert.equal(calls.length, 1)
  assert.deepEqual(JSON.parse(calls[0][2].input), { opencode_session: "ses_1", cwd: "/w/.worktrees/abc-1-x" })
})

test("a turn with background work or no session runs nothing", () => {
  const calls = []
  const hook = makeHook("/w", (...a) => calls.push(a))
  hook({ sessionID: "ses_1", background: [{ kind: "shell" }] })
  hook({})
  assert.equal(calls.length, 0)
})

test("a script that throws does not break the session", () => {
  assert.doesNotThrow(() => makeHook("/w", () => { throw new Error("ENOENT") })({ sessionID: "s" }))
})

test("the plugin registers one experimental.idle hook", () => {
  const hooks = []
  plugin.setup({ location: { directory: "/w" }, session: { hook: (name, fn) => hooks.push([name, fn]) } })
  assert.equal(hooks.length, 1)
  assert.equal(hooks[0][0], "experimental.idle")
})
