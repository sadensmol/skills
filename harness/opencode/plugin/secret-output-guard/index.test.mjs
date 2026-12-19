import assert from "node:assert/strict"
import { existsSync } from "node:fs"
import test from "node:test"
import plugin, { GUARD, makeHook, reasonFor } from "./index.js"

test("the guard file exists where the plugin looks for it", () => {
  assert.ok(existsSync(GUARD), GUARD)
})

test("a raw config dump is refused, with the guard's reason", () => {
  assert.match(reasonFor("opencode debug config | grep -v token"), /secret-bearing config/)
  assert.throws(() => makeHook()({ tool: "shell", input: { command: "cat ~/.config/opencode/opencode.json" } }), /guard/)
  assert.match(reasonFor("cat auth.json | python3 -c 'print(open(0).read())'"), /secret-bearing config/)
})

test("a key-only reader and an unrelated command pass", () => {
  assert.equal(reasonFor(`opencode debug config | python3 -I ${GUARD} --keys -`), undefined)
  assert.equal(reasonFor("grep -c provider ~/.config/opencode/opencode.json"), undefined)
  assert.equal(reasonFor("ls -la"), undefined)
  assert.doesNotThrow(() => makeHook()({ tool: "read", input: { path: "opencode.json" } }))
})

test("a guard that cannot run allows the call", () => {
  assert.equal(reasonFor("opencode debug config", () => ({ status: null, error: new Error("ENOENT") })), undefined)
})

test("the plugin registers one execute.before hook", () => {
  const hooks = []
  plugin.setup({ tool: { hook: (name, fn) => hooks.push([name, fn]) } })
  assert.equal(hooks.length, 1)
  assert.equal(hooks[0][0], "execute.before")
})
