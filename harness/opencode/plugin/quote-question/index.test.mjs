import assert from "node:assert/strict"
import test from "node:test"
import plugin, { RULE, addRule } from "./index.js"

test("setup registers a context hook that adds the rule once", () => {
  const hooks = {}
  plugin.setup({ session: { hook: (name, fn) => (hooks[name] = fn) } })
  assert.equal(plugin.id, "quote-question")
  const event = { system: [{ type: "text", text: "base" }] }
  hooks.context(event)
  hooks.context(event)
  assert.deepEqual(event.system, [
    { type: "text", text: "base" },
    { type: "text", text: RULE },
  ])
})

test("addRule ignores an event without a system array", () => {
  addRule({})
  addRule(undefined)
})

test("a heartbeat prompt gets the silent rule once, then the quote rule again", async () => {
  const { notePrompt, HEARTBEAT_RULE } = await import("./index.js")
  notePrompt({ sessionID: "s1", prompt: "AUTOPILOT_CONTROL_ROOM_HEARTBEAT: restart the reminder" })
  const beat = { sessionID: "s1", system: [] }
  addRule(beat)
  assert.deepEqual(beat.system, [{ type: "text", text: HEARTBEAT_RULE }])
  const next = { sessionID: "s1", system: [] }
  addRule(next)
  assert.deepEqual(next.system, [{ type: "text", text: RULE }])
})

test("a task notification or a pair message gets the background rule once", async () => {
  const { notePrompt, BACKGROUND_RULE } = await import("./index.js")
  for (const prompt of ["<task-notification>\n<task-id>x</task-id>", "[pair#12 writer] LANDED: a.go"]) {
    notePrompt({ sessionID: "s2", prompt })
    const turn = { sessionID: "s2", system: [] }
    addRule(turn)
    assert.deepEqual(turn.system, [{ type: "text", text: BACKGROUND_RULE }])
    const next = { sessionID: "s2", system: [] }
    addRule(next)
    assert.deepEqual(next.system, [{ type: "text", text: RULE }])
  }
  notePrompt({ sessionID: "s3", prompt: "why did the task-notification fail?" })
  const typed = { sessionID: "s3", system: [] }
  addRule(typed)
  assert.deepEqual(typed.system, [{ type: "text", text: RULE }])
})

test("a typed turn whose reply missed the quote gets the reminder on the next turn", async () => {
  const { notePrompt, makeIdle, MISSED_RULE } = await import("./index.js")
  notePrompt({ sessionID: "s4", prompt: "why is the build red?" })
  await makeIdle(async () => "missed\n")({ sessionID: "s4" })
  const turn = { sessionID: "s4", system: [] }
  addRule(turn)
  assert.deepEqual(turn.system, [{ type: "text", text: MISSED_RULE }, { type: "text", text: RULE }])
  const next = { sessionID: "s4", system: [] }
  addRule(next)
  assert.deepEqual(next.system, [{ type: "text", text: RULE }])
})

test("a notification turn or a quoted reply gets no reminder", async () => {
  const { notePrompt, makeIdle } = await import("./index.js")
  let calls = 0
  notePrompt({ sessionID: "s5", prompt: "<task-notification>\n<task-id>y</task-id>" })
  await makeIdle(async () => (calls++, "missed"))({ sessionID: "s5" })
  assert.equal(calls, 0)
  notePrompt({ sessionID: "s6", prompt: "status?" })
  await makeIdle(async () => "")({ sessionID: "s6" })
  const turn = { sessionID: "s6", system: [] }
  addRule(turn)
  assert.deepEqual(turn.system, [{ type: "text", text: RULE }])
})
