import assert from "node:assert/strict"
import { readFileSync } from "node:fs"
import test from "node:test"
import plugin, { TABLE_FILE, followModel, makeHook, spell, target } from "./index.js"

const TABLE = JSON.parse(readFileSync(TABLE_FILE, "utf8"))
const GOOGLE_NEON = { providerID: "google-ai-plan", id: "gemini-4-neon", variant: "high" }
const OPENAI_ASTRA = { providerID: "openai", id: "gpt-6.3-astra", variant: "medium" }
const OPENAI_SOL = { providerID: "openai", id: "gpt-6.1-sol", variant: "high" }

test("a Google parent moves an OpenAI-pinned agent to its Google model of the table", () => {
  const model = followModel({ agentID: "task-planner", parent: GOOGLE_NEON, current: OPENAI_ASTRA, table: TABLE })
  assert.equal(model, "google-ai-plan/gemini-4-carbon#high")
})

test("an agent missing from the table runs on the parent's own model", () => {
  const model = followModel({ agentID: "mine", parent: GOOGLE_NEON, current: OPENAI_ASTRA, table: TABLE })
  assert.equal(model, "google-ai-plan/gemini-4-neon#high")
})

test("a provider missing from the table keeps the parent's own model too", () => {
  const parent = { providerID: "other", id: "m1" }
  assert.equal(followModel({ agentID: "task-planner", parent, current: OPENAI_ASTRA, table: TABLE }), "other/m1")
  assert.equal(followModel({ agentID: "task-planner", parent, current: OPENAI_ASTRA, table: {} }), "other/m1")
})

test("an OpenAI parent (inherit) changes nothing, even for an agent on another provider", () => {
  assert.equal(followModel({ agentID: "task-planner", parent: OPENAI_SOL, current: GOOGLE_NEON, table: TABLE }), undefined)
})

test("a child on the parent's provider, or with no model, is left alone", () => {
  const onGoogle = { providerID: "google-ai-plan", id: "gemini-4-carbon", variant: "high" }
  assert.equal(followModel({ agentID: "task-planner", parent: GOOGLE_NEON, current: onGoogle, table: TABLE }), undefined)
  assert.equal(followModel({ agentID: "task-planner", parent: GOOGLE_NEON, current: undefined, table: TABLE }), undefined)
})

test("a table spec on another provider is never used", () => {
  const table = { google: { providerID: "google-ai-plan", agents: { x: "openai/gpt-6.1-sol#high" } } }
  assert.equal(followModel({ agentID: "x", parent: GOOGLE_NEON, current: OPENAI_ASTRA, table }), spell(GOOGLE_NEON))
})

test("target takes an open subagent model and an open automation subagent model only", () => {
  assert.equal(target("subagent", { agent: "a", model: "openai/x" }), undefined)
  assert.equal(target("read", { agent: "a" }), undefined)
  const input = { agent: "a", model: "" }
  target("subagent", input).set("g/m")
  assert.equal(input.model, "g/m")
  const automation = { action: { type: "prompt", prompt: "p", to: { subagent: "a" } } }
  target("automation.create", automation).set("g/m")
  assert.equal(automation.action.to.model, "g/m")
  assert.equal(target("automation.create", { action: { type: "prompt", to: { session: "ses_1" } } }), undefined)
  assert.equal(target("automation.create", { action: { type: "code", code: "" } }), undefined)
  const named = { action: { type: "prompt", prompt: "p", to: { subagent: "a" } } }
  target("create", named, { name: "create", options: { namespace: "automation" } }).set("g/m")
  assert.equal(named.action.to.model, "g/m")
})

// sessions: id → {agent, model}; agents: id → model; fail: names of the reads that throw
const ctxWith = ({ sessions = {}, agents = {}, fallback = OPENAI_SOL, fail = [] }) => {
  const reads = []
  const reply = (name, data) => {
    reads.push(name)
    return fail.includes(name) ? Promise.reject(new Error(`${name} down`)) : Promise.resolve({ data })
  }
  return {
    reads,
    session: { get: ({ sessionID }) => reply(`session ${sessionID}`, { id: sessionID, ...sessions[sessionID] }) },
    agent: { get: ({ agentID }) => reply(`agent ${agentID}`, { id: agentID, model: agents[agentID] }) },
    model: { default: () => reply("default", fallback) },
  }
}

const call = (input, sessionID = "ses_p") => ({ tool: "subagent", sessionID, agent: "main", input })
const noTable = () => {
  throw new Error("the table must not be read")
}

test("a new child of a Google parent gets the table model", async () => {
  const ctx = ctxWith({ sessions: { ses_p: { agent: "main", model: GOOGLE_NEON } }, agents: { "task-planner": OPENAI_ASTRA } })
  const event = call({ agent: "task-planner", prompt: "p" })
  await makeHook(ctx)(event)
  assert.equal(event.input.model, "google-ai-plan/gemini-4-carbon#high")
})

test("a follow-up moves a child on another provider and keeps one on the parent's", async () => {
  const agents = { "task-planner": OPENAI_ASTRA, helper: undefined }
  const sessions = {
    ses_p: { agent: "main", model: GOOGLE_NEON },
    // the parent switched to Google after this child started on OpenAI; its agent has no model
    ses_old: { agent: "helper", model: OPENAI_SOL },
    // an explicit Google model chosen when the child was created
    ses_mine: { agent: "task-planner", model: GOOGLE_NEON },
  }
  const ctx = ctxWith({ sessions, agents })
  const old = call({ agent: "helper", prompt: "p", sessionID: "ses_old" })
  await makeHook(ctx, noTable)(old).catch(() => {})
  assert.equal(old.input.model, undefined, "the table is needed here: the noTable hook refuses")
  await makeHook(ctx)(old)
  assert.equal(old.input.model, "google-ai-plan/gemini-4-neon#high")
  const mine = call({ agent: "task-planner", prompt: "p", sessionID: "ses_mine" })
  await makeHook(ctx, noTable)(mine)
  assert.equal(mine.input.model, undefined)
})

test("the parent's provider comes from its agent, else from the default model", async () => {
  const viaAgent = ctxWith({ sessions: { ses_p: { agent: "main" } }, agents: { main: GOOGLE_NEON, runner: OPENAI_SOL } })
  const event = call({ agent: "runner", prompt: "p" })
  await makeHook(viaAgent)(event)
  assert.equal(event.input.model, "google-ai-plan/gemini-3.5-flash-lite#low")
  const viaDefault = ctxWith({ sessions: { ses_p: { agent: "main" } }, agents: { runner: OPENAI_SOL }, fallback: GOOGLE_NEON })
  const other = call({ agent: "runner", prompt: "p" })
  await makeHook(viaDefault)(other)
  assert.equal(other.input.model, "google-ai-plan/gemini-3.5-flash-lite#low")
})

test("an OpenAI parent with an OpenAI agent reads no table and changes nothing", async () => {
  const ctx = ctxWith({ sessions: { ses_p: { agent: "main", model: OPENAI_SOL } }, agents: { "task-planner": OPENAI_ASTRA } })
  const event = call({ agent: "task-planner", prompt: "p" })
  const before = JSON.stringify(event)
  await makeHook(ctx, noTable)(event)
  assert.equal(JSON.stringify(event), before)
})

test("an explicit model is never touched and nothing is read", async () => {
  const ctx = ctxWith({})
  const event = call({ agent: "task-planner", model: "openai/gpt-6.1-sol" })
  await makeHook(ctx, noTable)(event)
  assert.equal(event.input.model, "openai/gpt-6.1-sol")
  assert.deepEqual(ctx.reads, [])
})

test("an agent without a model needs no parent read", async () => {
  const ctx = ctxWith({ fail: ["session ses_p"] })
  const event = call({ agent: "plain", prompt: "p" })
  await makeHook(ctx, noTable)(event)
  assert.deepEqual(event.input, { agent: "plain", prompt: "p" })
})

const refused = (pattern) => (error) => {
  assert.match(error.message, /^provider-follow: /)
  assert.match(error.message, pattern)
  assert.match(error.message, /the subagent call is refused so it does not run on another provider$/)
  assert.equal(error.message.includes("\n"), false)
  return true
}

test("a lookup that fails refuses the call: session, agent, child, default and table", async () => {
  const sessions = { ses_p: { agent: "main", model: GOOGLE_NEON }, ses_c: { agent: "task-planner", model: OPENAI_ASTRA } }
  const agents = { "task-planner": OPENAI_ASTRA }
  const fresh = () => call({ agent: "task-planner", prompt: "p" })
  await assert.rejects(makeHook(ctxWith({ sessions, agents, fail: ["session ses_p"] }))(fresh()), refused(/cannot read the calling session ses_p/))
  await assert.rejects(makeHook(ctxWith({ sessions, agents, fail: ["agent task-planner"] }))(fresh()), refused(/cannot read the agent task-planner/))
  await assert.rejects(
    makeHook(ctxWith({ sessions, agents, fail: ["session ses_c"] }))(call({ agent: "task-planner", prompt: "p", sessionID: "ses_c" })),
    refused(/cannot read the subagent session ses_c/),
  )
  const noModel = { ses_p: { agent: "main" } }
  await assert.rejects(makeHook(ctxWith({ sessions: noModel, agents, fail: ["default"] }))(fresh()), refused(/cannot read the default model/))
  await assert.rejects(makeHook(ctxWith({ sessions: noModel, agents, fallback: null }))(fresh()), refused(/cannot tell the provider/))
  const broken = () => JSON.parse("{")
  const event = fresh()
  await assert.rejects(makeHook(ctxWith({ sessions, agents }), broken)(event), refused(/cannot read .*provider-models\.json/))
  assert.equal(event.input.model, undefined)
})

test("setup registers the execute.before tool hook", () => {
  const hooks = {}
  plugin.setup({ tool: { hook: (name, fn) => (hooks[name] = fn) } })
  assert.equal(plugin.id, "provider-follow")
  assert.equal(typeof hooks["execute.before"], "function")
})
