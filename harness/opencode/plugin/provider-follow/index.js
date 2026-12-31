// Every subagent runs on its parent session's provider (AGENTS.md). OpenCode 2 gives a child
// session `input.model ?? agent.model ?? parent.model`, so an agent pinned to one provider
// in the user's config runs there even under a parent on another provider. Before the
// `subagent` tool (a new child, or a follow-up to one) and `automation.create` with a
// prompt `to.subagent` run, this plugin sets the model the call leaves open: the parent
// provider's model for that agent from harness/opencode/provider-models.json, else the
// parent's own model. A provider with `inherit` keeps the user's config unchanged. A
// lookup that fails refuses the call (execute.before throws one line): the child never
// falls back to another provider.
// OpenCode 2 server plugin: default export `{ id, setup }`. No import outside node.
import { readFileSync } from "node:fs"
import { dirname, join } from "node:path"
import { fileURLToPath } from "node:url"

// provider-models.json is generated from harness/model-policy.json (model_policy_sync.py).
// Pre-evaluated same-provider models arrive on input.model; never spawn opencode run inside
// this server hook.
export const TABLE_FILE = join(dirname(fileURLToPath(import.meta.url)), "..", "..", "provider-models.json")

// `{providerID, id, variant?}` as the "providerID/modelID#variant" a tool input takes.
export const spell = (model) =>
  `${model.providerID}/${model.id}${model.variant ? `#${model.variant}` : ""}`

// Pure decision: the model to give a subagent call, or undefined to leave the call alone.
// parent: the calling session's model; current: the model the child would run on without
// this plugin (undefined: the parent's); table: the parsed provider table, read only when
// the providers differ. The parent's provider is never left: a missing table entry gives
// the parent's own model.
export const crosses = (parent, current) =>
  Boolean(current?.providerID) && current.providerID !== parent?.providerID

export const followModel = ({ agentID, parent, current, table }) => {
  if (!crosses(parent, current)) return undefined
  const entry = Object.values(table ?? {}).find((e) => e?.providerID === parent.providerID)
  if (entry?.inherit) return undefined
  const spec = entry?.agents?.[agentID]
  return typeof spec === "string" && spec.startsWith(`${parent.providerID}/`) ? spec : spell(parent)
}

const open = (value) => value === undefined || value === null || value === ""

// The model of the call's input, or how to set it: the subagent tool's `model`, or the
// `to.model` of an automation that prompts a subagent.
export const target = (tool, input, info) => {
  const ns = info?.options?.namespace
  if (ns && info?.name) tool = `${ns}.${info.name}`
  if (tool === "subagent" && input && typeof input.agent === "string") {
    if (!open(input.model)) return undefined
    const childID = open(input.sessionID) ? undefined : input.sessionID
    return { agentID: input.agent, childID, set: (model) => (input.model = model) }
  }
  if ((tool === "automation.create" || tool === "automation_create") && input?.action?.type === "prompt") {
    const to = input.action.to
    if (to && typeof to.subagent === "string" && open(to.model)) {
      return { agentID: to.subagent, set: (model) => (to.model = model) }
    }
  }
  return undefined
}

const unwrap = (reply) => (reply && typeof reply === "object" && "data" in reply ? reply.data : reply)

export class RefusedError extends Error {}

// Every failure refuses the call: execute.before throws, the call fails with this one
// line, and the child never starts on another provider.
const refuse = (what, error) => {
  throw new RefusedError(
    `provider-follow: ${what}${error ? ` (${error?.message ?? error})` : ""}; the subagent call is refused so it does not run on another provider`,
  )
}

const read = async (what, call) => {
  try {
    return unwrap(await call())
  } catch (error) {
    return refuse(`cannot read ${what}`, error)
  }
}

const readTableFile = () => JSON.parse(readFileSync(TABLE_FILE, "utf8"))

// The calling session's model: its own, else its agent's, else the location's default.
const parentModel = async (ctx, event) => {
  const session = await read(`the calling session ${event.sessionID}`, () => ctx.session.get({ sessionID: event.sessionID }))
  if (session?.model?.providerID) return session.model
  const callerAgent = session?.agent ?? event.agent
  if (callerAgent) {
    const model = (await read(`the agent ${callerAgent}`, () => ctx.agent.get({ agentID: callerAgent })))?.model
    if (model?.providerID) return model
  }
  const fallback = await read("the default model", () => ctx.model.default({}))
  return fallback?.providerID ? { providerID: fallback.providerID, id: fallback.id } : undefined
}

// The model the child runs on when the call leaves it open (OpenCode 2.5.1, subagent
// tool): a new child takes the agent's model, else the parent's; a follow-up keeps the
// child's model unless it switches the child to another agent that has a model.
const currentModel = async (ctx, found) => {
  const agent = (await read(`the agent ${found.agentID}`, () => ctx.agent.get({ agentID: found.agentID })))?.model
  if (!found.childID) return agent
  const child = await read(`the subagent session ${found.childID}`, () => ctx.session.get({ sessionID: found.childID }))
  return child?.agent !== found.agentID && agent?.providerID ? agent : child?.model
}

export const makeHook = (ctx, readTable = readTableFile) => async (event) => {
  const found = target(event?.tool, event?.input, event?.info)
  if (!found) return
  const current = await currentModel(ctx, found)
  // no model of its own: the child takes the parent's
  if (!current?.providerID) return
  const parent = await parentModel(ctx, event)
  if (!parent?.providerID) refuse(`cannot tell the provider of the calling session ${event.sessionID}`)
  // same provider: no table read, the call is unchanged
  if (!crosses(parent, current)) return
  let table
  try {
    table = readTable()
  } catch (error) {
    refuse(`cannot read ${TABLE_FILE}`, error)
  }
  const model = followModel({ agentID: found.agentID, parent, current, table })
  if (model) found.set(model)
}

export default {
  id: "provider-follow",
  setup: (ctx) => {
    ctx.tool.hook("execute.before", makeHook(ctx))
  },
}
