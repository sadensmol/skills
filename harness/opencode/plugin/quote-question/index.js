// OpenCode twin of the per-prompt reminder in plugin/hooks/skill-activation.sh (Claude Code UserPromptSubmit):
// every model call gets the standing rule that a long context loses (instructions/AGENTS.md → Quote the question).
const RULE =
  'QUOTE THE QUESTION (HARD RULE, AGENTS.md): start your chat reply with a quote of the user message it answers: ' +
  '> <their words, verbatim; shorten a long one with "…">.'

export const QuoteQuestion = async () => ({
  "experimental.chat.system.transform": async (_input, output) => {
    output.system.push(RULE)
  },
})
