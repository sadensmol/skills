import assert from "node:assert/strict"
import { existsSync } from "node:fs"
import test from "node:test"
import plugin, { SCRIPT, makeHook, runScript } from "./index.js"

test("the shared script exists where the plugin looks for it", () => {
  assert.ok(existsSync(SCRIPT), SCRIPT)
})

test("an ended turn runs the script with the session and the folder", async () => {
  const calls = []
  await makeHook("/w/.worktrees/abc-1-x", async (...a) => calls.push(a))({ sessionID: "ses_1", background: [] })
  assert.equal(calls.length, 1)
  assert.deepEqual(JSON.parse(calls[0][1]), { opencode_session: "ses_1", cwd: "/w/.worktrees/abc-1-x" })
})

test("a turn with background work or no session runs nothing", async () => {
  const calls = []
  const hook = makeHook("/w", async (...a) => calls.push(a))
  await hook({ sessionID: "ses_1", background: [{ kind: "shell" }] })
  await hook({})
  assert.equal(calls.length, 0)
})

test("a script that fails does not break the session", async () => {
  await assert.doesNotReject(makeHook("/w", async () => { throw new Error("ENOENT") })({ sessionID: "s" }))
})

// the regression: a synchronous child froze the server that the script calls back
test("the runner never blocks the event loop while the script runs", async () => {
  let ticked = false
  const timer = setTimeout(() => { ticked = true }, 20)
  const result = await runScript(["-c", "import time; time.sleep(0.3)"], "")
  clearTimeout(timer)
  assert.equal(result.status, 0)
  assert.equal(ticked, true)
})

test("the runner stops a script that outlives its bound", async () => {
  const started = Date.now()
  const result = await runScript(["-c", "import time; time.sleep(5)"], "", 200)
  assert.equal(result.status, null)
  assert.ok(Date.now() - started < 2000)
})

test("the plugin registers one experimental.idle hook", () => {
  const hooks = []
  plugin.setup({ location: { directory: "/w" }, session: { hook: (name, fn) => hooks.push([name, fn]) } })
  assert.equal(hooks.length, 1)
  assert.equal(hooks[0][0], "experimental.idle")
})
