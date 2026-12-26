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
