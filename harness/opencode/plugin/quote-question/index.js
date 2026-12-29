// OpenCode twin of the per-prompt reminder in plugin/hooks/skill-activation.sh (Claude Code UserPromptSubmit):
// every model call gets the standing rule that a long context loses (instructions/AGENTS.md → Quote the question).
// OpenCode 2 server plugin: default export `{ id, setup }`, no import outside node.
// At the end of a turn that answered a typed message, plugin/hooks/quote-check.py --opencode reads
// the last reply; OpenCode cannot continue a turn, so a missed quote gets a reminder next turn.
import { spawn } from "node:child_process"
import { dirname, join } from "node:path"
import { fileURLToPath } from "node:url"

export const CHECK = join(dirname(fileURLToPath(import.meta.url)), "..", "..", "..", "..", "plugin", "hooks", "quote-check.py")
export const MISSED_RULE = "QUOTE MISSED: your last reply to the user had no quote of their message. Start this reply with it."
const TIMEOUT_MS = 30000
const typedTurns = new Set()
const missed = new Set()
export const RULE =
  'QUOTE THE QUESTION (HARD RULE, AGENTS.md): start your chat reply with a quote of the user message it answers: ' +
  '> <their words, verbatim; shorten a long one with "…">.'

// The autopilot control room's ten-minute timer is no user message: its turn gets this rule instead.
export const HEARTBEAT_RULE = "AUTOPILOT HEARTBEAT: this turn is the timer of the control room, not a user message: write no quote. Restart the timer and do the stuck check; when nothing is stuck or cleared, end the turn with no chat text."
const HEARTBEAT = /AUTOPILOT_CONTROL_ROOM_HEARTBEAT|autopilot heartbeat|stuck-check reminder/
const beats = new Set()
// A task notification or a posted pair message (`[pair#<id> <from>]`) is no user message either.
export const BACKGROUND_RULE = "BACKGROUND EVENT: not a user message. No routing pass for it. A reply to the user quotes the user request it answers; when nothing is for the user, write no chat text."
const BACKGROUND = /^\s*(<task-notification>|\[pair#\d+ )/
const background = new Set()

// `prompt` hook: remember a session whose next turn is a heartbeat.
export const notePrompt = (event) => {
  const text = typeof event?.prompt === "string" ? event.prompt : JSON.stringify(event?.prompt ?? "")
  if (event?.sessionID && HEARTBEAT.test(text)) beats.add(event.sessionID)
  else if (event?.sessionID && BACKGROUND.test(text)) background.add(event.sessionID)
  else if (event?.sessionID) typedTurns.add(event.sessionID)
}

// Pure helper: add the rule to a `context` hook event once.
export const addRule = (event) => {
  if (!Array.isArray(event?.system)) return
  const rule = beats.delete(event?.sessionID) ? HEARTBEAT_RULE
    : background.delete(event?.sessionID) ? BACKGROUND_RULE : RULE
  if (rule === RULE && missed.delete(event?.sessionID)) event.system.push({ type: "text", text: MISSED_RULE })
  if (event.system.some((part) => part?.text === rule)) return
  event.system.push({ type: "text", text: rule })
}

// The stdout of the shared check, async in its own process group (a synchronous child blocks the
// server: harness/opencode/plugin/cleanup-notify), or "" when it cannot run.
export const runCheck = (input, timeoutMs = TIMEOUT_MS) =>
  new Promise((done) => {
    let out = ""
    const child = spawn("python3", ["-I", CHECK, "--opencode"], { stdio: ["pipe", "pipe", "ignore"], detached: true })
    const timer = setTimeout(() => {
      try {
        process.kill(-child.pid, "SIGKILL")
      } catch {
        // the group is gone already
      }
      done("")
    }, timeoutMs)
    child.stdout.on("data", (chunk) => (out += chunk))
    child.on("error", () => {
      clearTimeout(timer)
      done("")
    })
    child.on("close", () => {
      clearTimeout(timer)
      done(out)
    })
    child.stdin.on("error", () => {})
    child.stdin.end(input)
  })

// `experimental.idle` hook: check the reply of a turn that answered a typed message.
export const makeIdle = (run = runCheck) => async (event) => {
  const id = event?.sessionID
  if (!id || !typedTurns.delete(id)) return
  try {
    if ((await run(JSON.stringify({ opencode_session: id }))).trim() === "missed") missed.add(id)
  } catch {
    // never break the session
  }
}

export default {
  id: "quote-question",
  setup: (ctx) => {
    ctx.session.hook("prompt", notePrompt)
    ctx.session.hook("context", addRule)
    ctx.session.hook("experimental.idle", makeIdle())
  },
}
