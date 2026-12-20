import assert from "node:assert/strict"
import { existsSync, mkdtempSync, rmSync, writeFileSync } from "node:fs"
import { tmpdir } from "node:os"
import { join } from "node:path"
import test from "node:test"
import plugin, { BUDGET, addNote, makeHook, makePromptHook } from "./index.js"

delete process.env.TASK_BUDGET_PY

const WORK = "/work/acme"
const STOP = "TASK BUDGET STOP (reviewer): spent $20.31 of $20. Every tool is blocked."
const NOTE = "TASK BUDGET RAISED (reviewer): new limit $30. Tell the user in one line and go on."
const RAISE = "task budget raise 50%"

const fakeCtx = (sessions) => ({
  location: { directory: WORK },
  session: {
    get: async ({ sessionID }) => {
      if (!(sessionID in sessions)) throw new Error(`no session ${sessionID}`)
      return { data: { id: sessionID, location: { directory: WORK }, ...sessions[sessionID] } }
    },
  },
})

const recorder = (answer) => {
  const calls = []
  const run = async (args, input) => {
    calls.push({ args, request: JSON.parse(input) })
    return { status: 0, stdout: JSON.stringify(answer) }
  }
  return { calls, run }
}

test("the budget script exists where the plugin looks for it", () => {
  assert.ok(existsSync(BUDGET), BUDGET)
})

test("a deny stops the tool with its reason, counted under the subagent's root session", async () => {
  const ctx = fakeCtx({ root: {}, child: { parentID: "root" }, grandchild: { parentID: "child" } })
  const { calls, run } = recorder({ decision: "deny", reason: STOP })
  const event = { tool: "shell", sessionID: "grandchild", input: { command: "ls", workdir: "sub" } }
  await assert.rejects(makeHook(ctx, run)(event), { message: STOP })
  assert.deepEqual(calls, [
    {
      args: ["-I", BUDGET, "check", "--harness", "opencode"],
      request: { session: "grandchild", parent: "root", cwd: `${WORK}/sub`, tool: "shell", command: "ls", path: null },
    },
  ])
})

test("a write or edit tool sends the file it changes, other tools send none", async () => {
  const cases = [
    ["write", { path: `${WORK}/a.txt`, content: "x" }, `${WORK}/a.txt`],
    ["edit", { path: `${WORK}/b.txt` }, `${WORK}/b.txt`],
    ["fs_EDIT_file", { filePath: `${WORK}/c.txt` }, `${WORK}/c.txt`],
    ["read", { path: `${WORK}/.task-budget.json` }, null],
    [
      "patch",
      { patchText: "*** Begin Patch\n*** Update File: notes.md\n@@\n-a\n+b\n*** Add File: .task-budget.json\n+{}\n*** End Patch" },
      ["notes.md", ".task-budget.json"],
    ],
  ]
  for (const [tool, input, path] of cases) {
    const { calls, run } = recorder({ decision: "allow" })
    await makeHook(fakeCtx({ top: {} }), run)({ tool, sessionID: "top", input })
    assert.deepEqual(calls[0].request, { session: "top", parent: null, cwd: WORK, tool, command: null, path }, tool)
  }
})

test("every answer but a deny with a reason lets the tool run", async () => {
  const answers = [
    ["allow", async () => ({ status: 0, stdout: '{"decision":"allow"}' })],
    ["deny without reason", async () => ({ status: 0, stdout: '{"decision":"deny"}' })],
    ["not an object", async () => ({ status: 0, stdout: '["deny"]' })],
    ["not JSON", async () => ({ status: 0, stdout: "Traceback" })],
    ["failed exit", async () => ({ status: 1, stdout: JSON.stringify({ decision: "deny", reason: STOP }) })],
    ["killed at the bound", async () => ({ status: null, stdout: "" })],
    ["runner error", async () => Promise.reject(new Error("spawn python3 ENOENT"))],
  ]
  for (const [name, run] of answers) {
    await assert.doesNotReject(makeHook(fakeCtx({ top: {} }), run)({ tool: "shell", sessionID: "top", input: { command: "ls" } }), name)
  }
})

test("an unreadable session is checked as a top-level session in the plugin's folder", async () => {
  const { calls, run } = recorder({ decision: "allow" })
  await makeHook(fakeCtx({}), run)({ tool: "glob", sessionID: "gone", input: {} })
  assert.deepEqual(calls[0].request, { session: "gone", parent: null, cwd: WORK, tool: "glob", command: null, path: null })
})

test("a missing budget script allows without running anything", async () => {
  process.env.TASK_BUDGET_PY = join(tmpdir(), "no-such-budget.py")
  try {
    const { calls, run } = recorder({ decision: "deny", reason: STOP })
    await makeHook(fakeCtx({ top: {} }), run)({ tool: "shell", sessionID: "top", input: { command: "ls" } })
    assert.equal(calls.length, 0)
  } finally {
    delete process.env.TASK_BUDGET_PY
  }
})

test("the real runner: a stand-in deny stops the tool, a stand-in that hangs is allowed at the bound", async () => {
  const dir = mkdtempSync(join(tmpdir(), "task-budget-"))
  const deny = join(dir, "deny.py")
  const hang = join(dir, "hang.py")
  writeFileSync(deny, `import json, sys\nsys.stdin.read()\nprint(json.dumps({"decision": "deny", "reason": ${JSON.stringify(STOP)}}))\n`)
  writeFileSync(hang, "import time\ntime.sleep(30)\n")
  const event = { tool: "shell", sessionID: "top", input: { command: "ls" } }
  try {
    process.env.TASK_BUDGET_PY = deny
    await assert.rejects(makeHook(fakeCtx({ top: {} }))(event), { message: STOP })
    process.env.TASK_BUDGET_PY = hang
    const started = Date.now()
    await assert.doesNotReject(makeHook(fakeCtx({ top: {} }))(event))
    assert.ok(Date.now() - started < 4000, `allowed after ${Date.now() - started} ms`)
  } finally {
    delete process.env.TASK_BUDGET_PY
    rmSync(dir, { recursive: true, force: true })
  }
})

test("a typed raise's note joins the next model call of its own session once", async () => {
  const { calls, run } = recorder({ context: NOTE })
  await makePromptHook(fakeCtx({ typed: {} }), run)({ sessionID: "typed", prompt: { text: RAISE, files: [], agents: [] } })
  assert.deepEqual(calls, [
    {
      args: ["-I", BUDGET, "prompt", "--harness", "opencode"],
      request: { session: "typed", parent: null, cwd: WORK, prompt: RAISE, interactive: true },
    },
  ])
  const other = { sessionID: "other", system: [] }
  addNote(other)
  assert.deepEqual(other.system, [])
  const next = { sessionID: "typed", system: [{ type: "text", text: "base" }] }
  addNote(next)
  addNote(next)
  assert.deepEqual(next.system, [
    { type: "text", text: "base" },
    { type: "text", text: NOTE },
  ])
})

test("a prompt without the terminal's agents list is sent as not typed", async () => {
  const shapes = [
    ["pair.py send, a plugin, opencode mini", { text: RAISE }],
    ["opencode run", { text: RAISE, files: [] }],
  ]
  for (const [name, prompt] of shapes) {
    const { calls, run } = recorder({})
    await makePromptHook(fakeCtx({ api: {} }), run)({ sessionID: "api", prompt })
    assert.equal(calls[0].request.interactive, false, name)
  }
})

test("a prompt hook that cannot reach the script or the session never throws and adds no note", async () => {
  const run = async () => Promise.reject(new Error("spawn python3 ENOENT"))
  await assert.doesNotReject(makePromptHook(fakeCtx({}), run)({ sessionID: "broken", prompt: { text: RAISE, agents: [] } }))
  const next = { sessionID: "broken", system: [] }
  addNote(next)
  assert.deepEqual(next.system, [])
})

test("setup registers the tool, prompt and context hooks", () => {
  const hooks = []
  const hook = (name, fn) => hooks.push([name, typeof fn])
  plugin.setup({ tool: { hook }, session: { hook } })
  assert.equal(plugin.id, "task-budget")
  assert.deepEqual(hooks, [
    ["execute.before", "function"],
    ["prompt", "function"],
    ["context", "function"],
  ])
})
