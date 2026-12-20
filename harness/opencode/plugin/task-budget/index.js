// OpenCode twin of plugin/hooks/task-budget.py (Claude Code) and the budget part of
// harness/antigravity/hook.py: every tool call of a session asks `budget.py check`, whose
// deny stops a role over its task budget, and every prompt goes to `budget.py prompt` (a typed
// raise, a cause command), whose note reaches the next model call once. The rules live in
// skills/task/scripts/budget.py only. A missing, slow or broken script allows the call.
// OpenCode 2 server plugin: default export `{ id, setup }`, no import outside node.
import { spawn } from "node:child_process"
import { existsSync } from "node:fs"
import { dirname, join, resolve } from "node:path"
import { fileURLToPath } from "node:url"

export const BUDGET = join(dirname(fileURLToPath(import.meta.url)), "..", "..", "..", "..", "skills", "task", "scripts", "budget.py")

// within OpenCode's own wait for a hook; budget.py stops itself after 2 s
const TIMEOUT_MS = 3000
// a tool whose name holds one of these writes the file in its input's path
const WRITE_WORDS = ["write", "edit"]
// the file headers of the `patch` tool's patchText
const PATCH_FILE_RE = /^\*\*\* (?:Add File|Update File|Delete File|Move to): (.+)$/gm
// a subagent of a subagent counts under the root session; a longer chain is broken data
const MAX_HOPS = 8

// The plugin runs inside the OpenCode server, and budget.py reads a session's spend from that
// server: a synchronous child would block the server until the timeout, so the child is async.
export const runBudget = (args, input) =>
  new Promise((done) => {
    const child = spawn("python3", args, { stdio: ["pipe", "pipe", "ignore"] })
    // a child that keeps its output open past the bound is answered without it
    const timer = setTimeout(() => {
      child.kill("SIGKILL")
      done({ status: null, stdout: "" })
    }, TIMEOUT_MS)
    let stdout = ""
    child.stdout.setEncoding("utf8")
    child.stdout.on("data", (chunk) => (stdout += chunk))
    child.on("error", () => {
      clearTimeout(timer)
      done({ status: null, stdout: "" })
    })
    child.on("close", (status) => {
      clearTimeout(timer)
      done({ status, stdout })
    })
    child.stdin.on("error", () => {})
    child.stdin.end(input)
  })

// The answer of `budget.py <mode>`, or {} when the script is missing, slow or broken.
const ask = async (mode, request, run) => {
  const script = process.env.TASK_BUDGET_PY || BUDGET
  if (!existsSync(script)) return {}
  try {
    const r = await run(["-I", script, mode, "--harness", "opencode"], JSON.stringify(request))
    if (r?.status !== 0) return {}
    const answer = JSON.parse(r.stdout)
    return answer && typeof answer === "object" && !Array.isArray(answer) ? answer : {}
  } catch {
    return {}
  }
}

// The stop reason of `budget.py check` for one tool call, or undefined to let it run.
export const verdict = async (request, run = runBudget) => {
  const answer = await ask("check", request, run)
  return answer.decision === "deny" && typeof answer.reason === "string" ? answer.reason : undefined
}

const sessionInfo = async (ctx, sessionID) => {
  try {
    const reply = await ctx.session.get({ sessionID })
    return reply && typeof reply === "object" && "data" in reply ? reply.data : reply
  } catch {
    return undefined
  }
}

// The root session of a subagent (null for a top-level session) and the session's folder.
const locate = async (ctx, sessionID) => {
  const info = await sessionInfo(ctx, sessionID)
  let root = info?.parentID
  for (let hops = 0; root && hops < MAX_HOPS; hops++) {
    const up = (await sessionInfo(ctx, root))?.parentID
    if (!up) break
    root = up
  }
  return { parent: root || null, directory: info?.location?.directory ?? ctx.location?.directory }
}

const text = (value) => (typeof value === "string" ? value : null)

// The file a tool writes, every file one patch changes, or null.
const changedFiles = (tool, input) => {
  if (typeof input.patchText === "string") return [...input.patchText.matchAll(PATCH_FILE_RE)].map((m) => m[1].trim())
  if (!WRITE_WORDS.some((word) => tool?.toLowerCase().includes(word))) return null
  return text(input.path ?? input.filePath ?? input.file_path)
}

export const makeHook = (ctx, run = runBudget) => async (event) => {
  const input = event?.input && typeof event.input === "object" ? event.input : {}
  const tool = text(event?.tool)
  const { parent, directory } = await locate(ctx, event?.sessionID)
  const reason = await verdict(
    {
      session: event?.sessionID,
      parent,
      cwd: typeof input.workdir === "string" && directory ? resolve(directory, input.workdir) : directory,
      tool,
      command: text(input.command),
      path: changedFiles(tool, input),
    },
    run,
  )
  if (reason) throw new Error(reason)
}

// The note of a prompt waits here for the session's next model call.
const notes = new Map()

// Only the full terminal interface sends its `files` and `agents` lists with every prompt
// (checked on OpenCode 2.5.1). pair.py's peer messages, a plugin's or script's prompt through
// the server API, `opencode run`, `opencode mini` and the ACP server send no `agents` list, so
// a raise there is not the user's typing.
export const typed = (prompt) => Array.isArray(prompt?.agents)

export const makePromptHook = (ctx, run = runBudget) => async (event) => {
  try {
    const prompt = text(event?.prompt?.text)
    if (!prompt?.trim()) return
    const { parent, directory } = await locate(ctx, event.sessionID)
    const answer = await ask(
      "prompt",
      { session: event.sessionID, parent, cwd: directory, prompt, interactive: typed(event.prompt) },
      run,
    )
    if (typeof answer.context === "string" && answer.context) notes.set(event.sessionID, answer.context)
  } catch {
    // the prompt itself always runs
  }
}

// `context` hook: the session's waiting note joins the system parts of its next model call once.
export const addNote = (event) => {
  const note = notes.get(event?.sessionID)
  if (note === undefined || !Array.isArray(event?.system)) return
  notes.delete(event.sessionID)
  event.system.push({ type: "text", text: note })
}

export default {
  id: "task-budget",
  setup: (ctx) => {
    ctx.tool.hook("execute.before", makeHook(ctx))
    ctx.session.hook("prompt", makePromptHook(ctx))
    ctx.session.hook("context", addNote)
  },
}
