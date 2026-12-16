// OpenCode 2 server side of pair mode (../../pair.md), loaded by the reviewer overlay pair.py writes.
//
// pair.py feeds the reviewer through the session bound in .pair/config.json. A /new in the pane
// starts another session: it has no pair context and gets none of the peer messages. When the user
// types into such a session, this plugin forwards the text to the pair session and removes the
// stray session. The TUI side (tui.js) puts the pane back on the pair session.
// Default export `{ id, setup }`; no import outside node.
import { realpathSync } from "node:fs"
import { pairSession, singleSession } from "./pair-config.js"

const physical = (path) => {
  try {
    return realpathSync(path)
  } catch {
    return path
  }
}

// A prompt carries more than text when it has files, agents or skills: those cannot be forwarded.
const hasExtraParts = (prompt) => ["files", "agents", "skills"].some((k) => Array.isArray(prompt?.[k]) && prompt[k].length)

// Pure helper: what to do with a prompt typed into `sessionID`: the pair session and text to forward,
// or null to do nothing. It acts only for a top-level session of this very directory while the bound
// pair session still exists, and only for a prompt that is text alone. The task's single-agent
// session (.task-stage) is the user's own, never a stray one.
export const forwardText = async ({ directory, sessionID, prompt, get }) => {
  const pair = pairSession(directory)
  // unbound yet: this is the first session, the one pair.py launch binds
  if (!pair || sessionID === pair) return null
  if (sessionID === singleSession(directory)) return null
  const text = String(prompt?.text ?? "").trim()
  if (!text || hasExtraParts(prompt)) return null
  const info = await get({ sessionID })
  // a subagent session has a parent; a session pair.py created for a thread carries metadata.pair
  if (!info || info.parentID || info.metadata?.pair) return null
  if (!info.location?.directory || physical(info.location.directory) !== physical(directory)) return null
  const peer = await get({ sessionID: pair }).catch(() => null)
  if (!peer) return null
  return { pair, text }
}

export default {
  id: "pair-pane",
  setup: (ctx) => {
    const directory = ctx.location?.directory
    const scheduled = new Set()
    ctx.session.hook("prompt", async (event) => {
      try {
        const forward = await forwardText({
          directory,
          sessionID: event.sessionID,
          prompt: event.prompt,
          get: (input) => ctx.session.get(input),
        })
        if (!forward) return
        if (scheduled.has(event.sessionID)) return
        await ctx.session.prompt({ sessionID: forward.pair, text: `Message from the user: ${forward.text}` })
        scheduled.add(event.sessionID)
        // the stray session still runs its own turn after this hook returns: drop it
        setTimeout(() => ctx.session.remove({ sessionID: event.sessionID }).catch(() => {}), 1000)
      } catch {
        // a failed forward must never break the user's own prompt
      }
    })
  },
}
