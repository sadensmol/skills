import assert from "node:assert/strict"
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs"
import { tmpdir } from "node:os"
import { join } from "node:path"
import test from "node:test"
import server, { forwardText } from "./server.js"
import tui, { shouldReturn } from "./tui.js"

const project = (session) => {
  const dir = mkdtempSync(join(tmpdir(), "pair-pane-"))
  if (session !== undefined) {
    mkdirSync(join(dir, ".pair"))
    writeFileSync(join(dir, ".pair", "config.json"), JSON.stringify({ opencode: { session } }))
  }
  return dir
}

const fakeServerCtx = (directory, info) => {
  const hooks = {}
  const calls = []
  return {
    hooks,
    calls,
    ctx: {
      location: { directory },
      session: {
        hook: (name, fn) => (hooks[name] = fn),
        get: async (i) => info[i.sessionID],
        prompt: async (i) => calls.push(["prompt", i]),
        remove: async (i) => calls.push(["remove", i]),
      },
    },
  }
}

const stray = (dir, extra = {}) => ({ location: { directory: dir }, ...extra })

test("server: forwards stray text to the pair session and removes the stray session", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] })
  const dir = project("ses_pair")
  const f = fakeServerCtx(dir, { ses_stray: stray(dir), ses_pair: stray(dir) })
  server.setup(f.ctx)
  await f.hooks.prompt({ sessionID: "ses_stray", prompt: { text: " hello " } })
  await f.hooks.prompt({ sessionID: "ses_stray", prompt: { text: "again" } })
  assert.deepEqual(f.calls, [["prompt", { sessionID: "ses_pair", text: "Message from the user: hello" }]])
  t.mock.timers.tick(1000)
  await Promise.resolve()
  assert.deepEqual(f.calls[1], ["remove", { sessionID: "ses_stray" }])
  assert.equal(f.calls.length, 2)
  rmSync(dir, { recursive: true })
})

test("server: does nothing outside a live pair pane", async () => {
  const bound = project("ses_pair")
  const unbound = project("")
  const none = project()
  const other = project("ses_pair")
  const info = {
    ses_pair: stray(bound),
    ses_x: stray(bound),
    ses_child: stray(bound, { parentID: "ses_pair" }),
    ses_thread: stray(bound, { metadata: { pair: "ses_pair" } }),
    ses_elsewhere: stray(other),
    ses_nodir: {},
  }
  const get = async (i) => info[i.sessionID]
  const prompt = { text: "hi" }
  const run = (directory, sessionID, g = get) => forwardText({ directory, sessionID, prompt, get: g })
  assert.equal(await run(bound, "ses_pair"), null)
  assert.equal(await run(bound, "ses_child"), null)
  assert.equal(await run(bound, "ses_thread"), null)
  assert.equal(await run(bound, "ses_gone"), null)
  assert.equal(await run(bound, "ses_elsewhere"), null)
  assert.equal(await run(bound, "ses_nodir"), null)
  assert.equal(await run(unbound, "ses_x"), null)
  assert.equal(await run(none, "ses_x"), null)
  // the pair session is gone or the lookup fails
  assert.equal(await run(bound, "ses_x", async (i) => (i.sessionID === "ses_pair" ? undefined : info[i.sessionID])), null)
  assert.equal(
    await run(bound, "ses_x", async (i) => {
      if (i.sessionID === "ses_pair") throw new Error("404")
      return info[i.sessionID]
    }),
    null,
  )
  assert.deepEqual(await run(bound, "ses_x"), { pair: "ses_pair", text: "hi" })
  for (const d of [bound, unbound, none, other]) rmSync(d, { recursive: true })
})

test("server: a prompt without text or with files, agents or skills is left alone", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] })
  const dir = project("ses_pair")
  const f = fakeServerCtx(dir, { ses_stray: stray(dir), ses_pair: stray(dir) })
  server.setup(f.ctx)
  for (const prompt of [
    { text: "  " },
    { text: "see", files: [{ uri: "file:///x" }] },
    { text: "see", agents: [{ name: "a" }] },
    { text: "see", skills: [{ name: "s" }] },
  ]) {
    await f.hooks.prompt({ sessionID: "ses_stray", prompt })
  }
  t.mock.timers.tick(5000)
  await Promise.resolve()
  assert.deepEqual(f.calls, [])
  rmSync(dir, { recursive: true })
})

test("server: a failing session call never throws out of the hook", async () => {
  const dir = project("ses_pair")
  const f = fakeServerCtx(dir, {})
  f.ctx.session.get = async () => {
    throw new Error("down")
  }
  server.setup(f.ctx)
  await f.hooks.prompt({ sessionID: "ses_stray", prompt: { text: "x" } })
  assert.deepEqual(f.calls, [])
  rmSync(dir, { recursive: true })
})

const fakeTuiCtx = (directory, route, parents = {}) => {
  const handlers = {}
  const navigated = []
  return {
    handlers,
    navigated,
    ctx: {
      location: { directory },
      data: {
        on: (type, fn) => {
          handlers[type] = fn
          return () => delete handlers[type]
        },
        session: { get: (id) => (parents[id] ? { parentID: parents[id] } : {}) },
      },
      ui: { router: { current: () => route, navigate: (d) => navigated.push(d) } },
    },
  }
}

test("tui: returns the pane to the pair session when another top-level session is shown", () => {
  const dir = project("ses_pair")
  const f = fakeTuiCtx(dir, { type: "session", sessionID: "ses_stray" })
  const cleanup = tui.setup(f.ctx)
  f.handlers["session.inbox.enqueued"]({ data: { sessionID: "ses_pair" } })
  assert.deepEqual(f.navigated, [{ type: "session", sessionID: "ses_pair" }])
  cleanup()
  assert.equal(f.handlers["session.inbox.enqueued"], undefined)
  rmSync(dir, { recursive: true })
})

test("tui: does not navigate for other sessions, the pair route, home, a child or no pair", () => {
  const dir = project("ses_pair")
  const stray = { type: "session", sessionID: "ses_stray" }
  let f = fakeTuiCtx(dir, stray)
  tui.setup(f.ctx)
  f.handlers["session.inbox.enqueued"]({ data: { sessionID: "ses_other" } })
  for (const route of [{ type: "session", sessionID: "ses_pair" }, { type: "home" }]) {
    f = fakeTuiCtx(dir, route)
    tui.setup(f.ctx)
    f.handlers["session.inbox.enqueued"]({ data: { sessionID: "ses_pair" } })
    assert.deepEqual(f.navigated, [])
  }
  f = fakeTuiCtx(dir, stray, { ses_stray: "ses_pair" })
  tui.setup(f.ctx)
  f.handlers["session.inbox.enqueued"]({ data: { sessionID: "ses_pair" } })
  assert.deepEqual(f.navigated, [])
  const none = project()
  f = fakeTuiCtx(none, stray)
  tui.setup(f.ctx)
  f.handlers["session.inbox.enqueued"]({ data: { sessionID: "ses_pair" } })
  assert.deepEqual(f.navigated, [])
  assert.equal(shouldReturn(undefined, "p", () => null), false)
  for (const d of [dir, none]) rmSync(d, { recursive: true })
})

const withSingle = (dir, session) =>
  writeFileSync(join(dir, ".task-stage"), JSON.stringify({ stage: "plan", opencode_session: session }))

test("server: the task's single session beside a live pair keeps its prompt and is never removed", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] })
  const dir = project("ses_pair")
  withSingle(dir, "ses_single")
  const f = fakeServerCtx(dir, { ses_single: stray(dir), ses_stray: stray(dir), ses_pair: stray(dir) })
  server.setup(f.ctx)
  await f.hooks.prompt({ sessionID: "ses_single", prompt: { text: "plan the task" } })
  t.mock.timers.tick(5000)
  await Promise.resolve()
  assert.deepEqual(f.calls, [])
  // another top-level session is still a stray one
  await f.hooks.prompt({ sessionID: "ses_stray", prompt: { text: "hello" } })
  assert.deepEqual(f.calls, [["prompt", { sessionID: "ses_pair", text: "Message from the user: hello" }]])
  rmSync(dir, { recursive: true })
})

test("server: a single record without a session, or a broken one, protects nothing", async () => {
  const dir = project("ses_pair")
  const info = { ses_x: stray(dir), ses_pair: stray(dir) }
  const run = () => forwardText({ directory: dir, sessionID: "ses_x", prompt: { text: "hi" }, get: async (i) => info[i.sessionID] })
  for (const record of [JSON.stringify({ stage: "plan" }), JSON.stringify({ opencode_session: "" }), "{not json"]) {
    writeFileSync(join(dir, ".task-stage"), record)
    assert.deepEqual(await run(), { pair: "ses_pair", text: "hi" })
  }
  rmSync(dir, { recursive: true })
})

test("tui: a pane on the task's single session stays when the pair session gets a message", () => {
  const dir = project("ses_pair")
  withSingle(dir, "ses_single")
  const f = fakeTuiCtx(dir, { type: "session", sessionID: "ses_single" })
  tui.setup(f.ctx)
  f.handlers["session.inbox.enqueued"]({ data: { sessionID: "ses_pair" } })
  assert.deepEqual(f.navigated, [])
  const g = fakeTuiCtx(dir, { type: "session", sessionID: "ses_stray" })
  tui.setup(g.ctx)
  g.handlers["session.inbox.enqueued"]({ data: { sessionID: "ses_pair" } })
  assert.deepEqual(g.navigated, [{ type: "session", sessionID: "ses_pair" }])
  rmSync(dir, { recursive: true })
})
