import assert from "node:assert/strict"
import { existsSync } from "node:fs"
import test from "node:test"
import plugin, { GUARD, makeHook, reasonFor } from "./index.js"

const RUN = "/w/repo/.autopilot-runs/abc-1"
const PLAIN = "/w/repo"

test("the guard file exists where the plugin looks for it", () => {
  assert.ok(existsSync(GUARD), GUARD)
})

test("question in an autopilot run is refused, with the guard's reason", () => {
  assert.match(reasonFor({ tool: "question", input: {} }, RUN), /Autopilot run: never ask the owner here/)
  assert.throws(() => makeHook(RUN)({ tool: "question", input: {} }), /autopilot ask <KEY>/)
})

test("agtermctl ask or pick in a run is refused", () => {
  assert.match(reasonFor({ tool: "shell", input: { command: "agtermctl pick a b" } }, RUN), /never ask the owner/)
  assert.match(reasonFor({ tool: "bash", input: { command: "agtermctl ask --text x" } }, RUN), /never ask the owner/)
})

test("outside a run, and other tools in a run, pass", () => {
  assert.equal(reasonFor({ tool: "question", input: {} }, PLAIN), undefined)
  assert.equal(reasonFor({ tool: "shell", input: { command: "autopilot ask ABC-1 x" } }, RUN), undefined)
  assert.doesNotThrow(() => makeHook(RUN)({ tool: "read", input: { path: "x.go" } }))
})

test("a guard that cannot run allows the call", () => {
  assert.equal(reasonFor({ tool: "question", input: {} }, RUN, () => ({ status: null, error: new Error("ENOENT") })), undefined)
})

test("the plugin registers one execute.before hook", () => {
  const hooks = []
  plugin.setup({ location: { directory: RUN }, tool: { hook: (name, fn) => hooks.push([name, fn]) } })
  assert.equal(hooks.length, 1)
  assert.equal(hooks[0][0], "execute.before")
})
