// OpenCode twin of the per-prompt reminder in plugin/hooks/skill-activation.sh (Claude Code UserPromptSubmit):
// every model call gets the standing rule that a long context loses (instructions/AGENTS.md → Quote the question).
// OpenCode 2 server plugin: default export `{ id, setup }`, no import outside node.
export const RULE =
  'QUOTE THE QUESTION (HARD RULE, AGENTS.md): start your chat reply with a quote of the user message it answers: ' +
  '> <their words, verbatim; shorten a long one with "…">.'

// Pure helper: add the rule to a `context` hook event once.
export const addRule = (event) => {
  if (!Array.isArray(event?.system)) return
  if (event.system.some((part) => part?.text === RULE)) return
  event.system.push({ type: "text", text: RULE })
}

export default {
  id: "quote-question",
  setup: (ctx) => {
    ctx.session.hook("context", addRule)
  },
}
