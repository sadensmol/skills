// OpenCode 2 TUI side of pair mode: keeps the pane on the pair session.
// When the pair session receives a message while the pane shows another top-level session
// (after a /new), navigate back to the pair session. Default export `{ id, setup }`; no JSX.
import { pairSession } from "./pair-config.js"

// Pure helper: should the pane move to `pair`, given the current route?
export const shouldReturn = (route, pair, parentOf) =>
  route?.type === "session" && route.sessionID !== pair && !parentOf(route.sessionID)

export default {
  id: "pair-pane-tui",
  setup: (ctx) => {
    const directory = ctx.location?.directory
    return ctx.data.on("session.inbox.enqueued", (event) => {
      const pair = pairSession(directory)
      if (!pair || event.data?.sessionID !== pair) return
      const route = ctx.ui.router.current()
      if (shouldReturn(route, pair, (id) => ctx.data.session.get(id)?.parentID)) {
        ctx.ui.router.navigate({ type: "session", sessionID: pair })
      }
    })
  },
}
