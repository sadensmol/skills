import assert from "node:assert/strict"
import { chmodSync, existsSync, mkdtempSync, writeFileSync } from "node:fs"
import { tmpdir } from "node:os"
import { join } from "node:path"
import test from "node:test"
import plugin, { GUARD, makeHook, reasonFor } from "./index.js"

// a stand-in `opencode api` that answers the session's messages, newest first
const stub = mkdtempSync(join(tmpdir(), "oc-guard-"))
const messages = join(stub, "messages.json")
writeFileSync(join(stub, "opencode"), `#!/bin/sh\ncat "${messages}"\n`)
chmodSync(join(stub, "opencode"), 0o755)
process.env.PATH = `${stub}:${process.env.PATH}`
const said = (...list) => writeFileSync(messages, JSON.stringify({ data: list }))
const user = (text) => ({ type: "user", text })
const asked = (status) => ({ type: "assistant", content: [{ type: "tool", name: "question", state: { status } }] })
const allowPatch = { tool: "apply_patch", sessionID: "s1", input: { patchText: "*** Begin Patch\n*** Add File: repo/.secret-scan-allow\n+x\n*** End Patch" } }

test("the guard file exists where the plugin looks for it", () => {
  assert.ok(existsSync(GUARD), GUARD)
})

test("an allow-file patch with no answered question this turn is refused", () => {
  said(user("fix the scan"))
  assert.match(reasonFor(allowPatch, stub), /guard skip/)
  assert.throws(() => makeHook(stub)({ tool: "write", sessionID: "s1", input: { path: "/r/.secret-scan-allow" } }), /guard skip/)
})

test("multiedit and unknown tools that name the allow file are checked", () => {
  said(user("fix the scan"))
  assert.match(reasonFor({ tool: "multiedit", sessionID: "s1", input: { filePath: "/r/.secret-scan-allow" } }, stub), /guard skip/)
  assert.match(reasonFor({ tool: "some_new_tool", sessionID: "s1", input: { target: "/r/.secret-scan-allow" } }, stub), /guard skip/)
  assert.equal(reasonFor({ tool: "read", sessionID: "s1", input: { filePath: "/r/a.txt" } }, stub), undefined)
  assert.match(reasonFor({ tool: "some_new_tool", sessionID: "s1", input: { target: "/r/.Secret-Scan-Allow" } }, stub), /guard skip/)
})

test("an answered question after the user's last message lets it run", () => {
  said(asked("completed"), user("fix the scan"))
  assert.equal(reasonFor(allowPatch, stub), undefined)
})

test("an open question or one from an earlier turn does not count", () => {
  said(asked("running"), user("fix the scan"))
  assert.match(reasonFor(allowPatch, stub), /guard skip/)
  said(user("thanks"), asked("completed"), user("fix the scan"))
  assert.match(reasonFor(allowPatch, stub), /guard skip/)
})

test("other files and other tools pass, and the guard is not asked for a tool it never checks", () => {
  said(user("go"))
  assert.equal(reasonFor({ tool: "edit", sessionID: "s1", input: { path: "/r/main.go" } }, stub), undefined)
  let ran = false
  assert.equal(reasonFor({ tool: "read", input: { path: "/r/.secret-scan-allow" } }, stub, () => { ran = true }), undefined)
  assert.equal(ran, false)
})

test("a guard that cannot run allows the call", () => {
  assert.equal(reasonFor(allowPatch, stub, () => ({ status: null, error: new Error("ENOENT") })), undefined)
})

test("the plugin registers one execute.before hook", () => {
  const hooks = []
  plugin.setup({ tool: { hook: (name, fn) => hooks.push([name, fn]) } })
  assert.equal(hooks.length, 1)
  assert.equal(hooks[0][0], "execute.before")
})
