import assert from "node:assert/strict"
import { existsSync } from "node:fs"
import test from "node:test"
import plugin, { GUARD, makeHook, reasonFor } from "./index.js"

const WIDEN = "gh auth " + "refresh -h github.com -s workflow"

test("the guard file exists where the plugin looks for it", () => {
  assert.ok(existsSync(GUARD), GUARD)
})

test("a widened gh login is refused, with the guard's reason", () => {
  assert.match(reasonFor(WIDEN), /fine-grained/)
  assert.throws(() => makeHook()({ tool: "shell", input: { command: WIDEN } }), /guard/)
})

test("other gh commands and other tools pass", () => {
  assert.equal(reasonFor("gh auth status"), undefined)
  assert.doesNotThrow(() => makeHook()({ tool: "read", input: { path: "x" } }))
})

test("a guard that cannot run allows the call", () => {
  assert.equal(reasonFor(WIDEN, () => ({ status: null, error: new Error("ENOENT") })), undefined)
})

test("the plugin registers one execute.before hook", () => {
  const hooks = []
  plugin.setup({ location: { directory: "/w" }, tool: { hook: (name, fn) => hooks.push([name, fn]) } })
  assert.equal(hooks.length, 1)
  assert.equal(hooks[0][0], "execute.before")
})
