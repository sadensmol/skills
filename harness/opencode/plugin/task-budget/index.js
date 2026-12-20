// OpenCode twin of plugin/hooks/task-budget.py (Claude Code) and the budget part of
// harness/antigravity/hook.py: every tool call of a session asks `budget.py check`, whose
// deny stops a role over its task budget, and every prompt goes to `budget.py prompt` (a typed
// raise, a cause command), whose note reaches the next model call once. The rules live in
// skills/task/scripts/budget.py only. A missing, slow or broken script allows the call. The
// script runs through plugin/hooks/budget_gate.py, which answers a session that can belong to
// no task itself, the same gate the other two harnesses run in their own process.
// OpenCode 2 server plugin: default export `{ id, setup }`, no import outside node.
import { spawn } from "node:child_process"
import { existsSync } from "node:fs"
import { dirname, join, resolve } from "node:path"
import { fileURLToPath } from "node:url"

const REPO = join(dirname(fileURLToPath(import.meta.url)), "..", "..", "..", "..")
export const BUDGET = join(REPO, "skills", "task", "scripts", "budget.py")
// the cheap first step: a session that can belong to no task gets the default answer, and
// only a possible task session runs the script, in the gate's own process
export const GATE = join(REPO, "plugin", "hooks", "budget_gate.py")

// within OpenCode's own wait for a hook; budget.py stops itself after 2 s
const TIMEOUT_MS = 3000
// the part of TIMEOUT_MS the session lookup may take; the script gets the rest
const LOCATE_MS = 800
// a tool whose name holds one of these writes the file in its input's path
const WRITE_WORDS = ["write", "edit"]
// the file headers of the `patch` tool's patchText
const PATCH_FILE_RE = /^\*\*\* (?:Add File|Update File|Delete File|Move to): (.+)$/gm
// a subagent of a subagent counts under the root session; a longer chain is broken data
const MAX_HOPS = 8

// The plugin runs inside the OpenCode server, and budget.py reads a session's spend from that
// server: a synchronous child would block the server until the timeout, so the child is async.
// It leads its own process group, so the bound also stops what it started (the peer note).
export const runBudget = (args, input, timeoutMs = TIMEOUT_MS) =>
  new Promise((done) => {
    const child = spawn("python3", args, { stdio: ["pipe", "pipe", "ignore"], detached: true })
    // a child that keeps its output open past the bound is answered without it
    const timer = setTimeout(() => {
      try {
        process.kill(-child.pid, "SIGKILL")
      } catch {
        // the group is gone already
      }
      done({ status: null, stdout: "" })
    }, timeoutMs)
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
const ask = async (mode, request, run, timeoutMs = TIMEOUT_MS) => {
  const script = process.env.TASK_BUDGET_PY || BUDGET
  if (!existsSync(script)) return {}
  const front = existsSync(GATE) ? [GATE] : []
  try {
    const r = await run(["-I", ...front, script, mode, "--harness", "opencode"], JSON.stringify(request), timeoutMs)
    if (r?.status !== 0) return {}
    const answer = JSON.parse(r.stdout)
    return answer && typeof answer === "object" && !Array.isArray(answer) ? answer : {}
  } catch {
    return {}
  }
}

// The stop reason of `budget.py check` for one tool call, or undefined to let it run.
export const verdict = async (request, run = runBudget, timeoutMs = TIMEOUT_MS) => {
  const answer = await ask("check", request, run, timeoutMs)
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

// The value of a promise, or `fallback` when `ms` pass first.
const within = (promise, ms, fallback) => {
  let timer
  const late = new Promise((done) => {
    timer = setTimeout(() => done(fallback), ms)
  })
  return Promise.race([promise, late]).finally(() => clearTimeout(timer))
}

// The root session of a subagent (null for a top-level session), the session's folder and the
// folder OpenCode started it in (`start`, null when unknown: budget.py then counts the session
// only when the index or a task launcher knows it). A lookup slower than LOCATE_MS counts as a
// top-level session in the plugin's folder with no start folder.
const locate = (ctx, sessionID) => {
  const walk = async () => {
    const info = await sessionInfo(ctx, sessionID)
    let root = info?.parentID
    for (let hops = 0; root && hops < MAX_HOPS; hops++) {
      const up = (await sessionInfo(ctx, root))?.parentID
      if (!up) break
      root = up
    }
    const start = info?.location?.directory
    return { parent: root || null, directory: start ?? ctx.location?.directory, start: typeof start === "string" ? start : null }
  }
  return within(walk(), LOCATE_MS, { parent: null, directory: ctx.location?.directory, start: null })
}

const text = (value) => (typeof value === "string" ? value : null)

// The file a tool writes, every file one patch changes, or null.
const changedFiles = (tool, input) => {
  if (typeof input.patchText === "string") return [...input.patchText.matchAll(PATCH_FILE_RE)].map((m) => m[1].trim())
  if (!WRITE_WORDS.some((word) => tool?.toLowerCase().includes(word))) return null
  return text(input.path ?? input.filePath ?? input.file_path)
}

// Only the script's deny throws: a broken event, session or runner lets the tool run.
export const makeHook = (ctx, run = runBudget) => async (event) => {
  let reason
  try {
    const started = Date.now()
    const input = event?.input && typeof event.input === "object" ? event.input : {}
    const tool = text(event?.tool)
    const { parent, directory, start } = await locate(ctx, event?.sessionID)
    reason = await verdict(
      {
        session: event?.sessionID,
        parent,
        cwd: typeof input.workdir === "string" && directory ? resolve(directory, input.workdir) : directory,
        start_cwd: start,
        tool,
        command: text(input.command),
        path: changedFiles(tool, input),
      },
      run,
      TIMEOUT_MS - (Date.now() - started),
    )
  } catch {
    reason = undefined
  }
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
    const started = Date.now()
    const { parent, directory, start } = await locate(ctx, event.sessionID)
    const answer = await ask(
      "prompt",
      { session: event.sessionID, parent, cwd: directory, start_cwd: start, prompt, interactive: typed(event.prompt) },
      run,
      TIMEOUT_MS - (Date.now() - started),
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
