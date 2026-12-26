// OpenCode twin of the per-prompt reminder in plugin/hooks/skill-activation.sh (Claude Code UserPromptSubmit):
// every model call gets the standing rule that a long context loses (instructions/AGENTS.md → Quote the question).
// OpenCode 2 server plugin: default export `{ id, setup }`, no import outside node.
export const RULE =
  'QUOTE THE QUESTION (HARD RULE, AGENTS.md): start your chat reply with a quote of the user message it answers: ' +
  '> <their words, verbatim; shorten a long one with "…">.'

// The autopilot control room's ten-minute timer is no user message: its turn gets this rule instead.
export const HEARTBEAT_RULE = "AUTOPILOT HEARTBEAT: this turn is the timer of the control room, not a user message: write no quote. Restart the timer and do the stuck check; when nothing is stuck or cleared, end the turn with no chat text."
const HEARTBEAT = /AUTOPILOT_CONTROL_ROOM_HEARTBEAT|autopilot heartbeat|stuck-check reminder/
const beats = new Set()

// `prompt` hook: remember a session whose next turn is a heartbeat.
export const notePrompt = (event) => {
  const text = typeof event?.prompt === "string" ? event.prompt : JSON.stringify(event?.prompt ?? "")
  if (event?.sessionID && HEARTBEAT.test(text)) beats.add(event.sessionID)
}

// Pure helper: add the rule to a `context` hook event once.
export const addRule = (event) => {
  if (!Array.isArray(event?.system)) return
  const rule = beats.delete(event?.sessionID) ? HEARTBEAT_RULE : RULE
  if (event.system.some((part) => part?.text === rule)) return
  event.system.push({ type: "text", text: rule })
}

export default {
  id: "quote-question",
  setup: (ctx) => {
    ctx.session.hook("prompt", notePrompt)
    ctx.session.hook("context", addRule)
  },
}
