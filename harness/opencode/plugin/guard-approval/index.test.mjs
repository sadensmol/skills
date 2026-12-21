import assert from "node:assert/strict"
import { chmodSync, existsSync, mkdtempSync, writeFileSync } from "node:fs"
import { tmpdir } from "node:os"
import { join } from "node:path"
import test from "node:test"
import plugin, { GUARD, makeHook, reasonFor, runGuard } from "./index.js"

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

test("an allow-file patch with no answered question this turn is refused", async () => {
  said(user("fix the scan"))
  assert.match(await reasonFor(allowPatch, stub), /guard skip/)
  await assert.rejects(makeHook(stub)({ tool: "write", sessionID: "s1", input: { path: "/r/.secret-scan-allow" } }), /guard skip/)
})

test("multiedit and unknown tools that name the allow file are checked", async () => {
  said(user("fix the scan"))
  assert.match(await reasonFor({ tool: "multiedit", sessionID: "s1", input: { filePath: "/r/.secret-scan-allow" } }, stub), /guard skip/)
  assert.match(await reasonFor({ tool: "some_new_tool", sessionID: "s1", input: { target: "/r/.secret-scan-allow" } }, stub), /guard skip/)
  assert.equal(await reasonFor({ tool: "read", sessionID: "s1", input: { filePath: "/r/a.txt" } }, stub), undefined)
  assert.match(await reasonFor({ tool: "some_new_tool", sessionID: "s1", input: { target: "/r/.Secret-Scan-Allow" } }, stub), /guard skip/)
})

test("an answered question after the user's last message lets it run", async () => {
  said(asked("completed"), user("fix the scan"))
  assert.equal(await reasonFor(allowPatch, stub), undefined)
})

test("an open question or one from an earlier turn does not count", async () => {
  said(asked("running"), user("fix the scan"))
  assert.match(await reasonFor(allowPatch, stub), /guard skip/)
  said(user("thanks"), asked("completed"), user("fix the scan"))
  assert.match(await reasonFor(allowPatch, stub), /guard skip/)
})

test("other files and other tools pass, and the guard is not asked for a tool it never checks", async () => {
  said(user("go"))
  assert.equal(await reasonFor({ tool: "edit", sessionID: "s1", input: { path: "/r/main.go" } }, stub), undefined)
  let ran = false
  assert.equal(await reasonFor({ tool: "read", input: { path: "/r/.secret-scan-allow" } }, stub, async () => { ran = true }), undefined)
  assert.equal(ran, false)
})

test("a guard that cannot run allows the call", async () => {
  assert.equal(await reasonFor(allowPatch, stub, async () => ({ status: null })), undefined)
  assert.equal(await reasonFor(allowPatch, stub, async () => { throw new Error("ENOENT") }), undefined)
})

// the regression: a synchronous child froze the server that the guard calls back
test("the runner never blocks the event loop while the guard runs", async () => {
  let ticked = false
  const timer = setTimeout(() => { ticked = true }, 20)
  const result = await runGuard(["-c", "import sys, time; time.sleep(0.3); sys.exit(2)"], "", stub)
  clearTimeout(timer)
  assert.equal(result.status, 2)
  assert.equal(ticked, true)
})

test("the plugin registers one execute.before hook", () => {
  const hooks = []
  plugin.setup({ tool: { hook: (name, fn) => hooks.push([name, fn]) } })
  assert.equal(hooks.length, 1)
  assert.equal(hooks[0][0], "execute.before")
})
