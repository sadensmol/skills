// OpenCode 2 TUI side of pair mode: keeps the pane on the pair session.
// When the pair session receives a message while the pane shows another top-level session
// (after a /new), navigate back to the pair session; a pane on the task's single-agent session
// (.task-stage) stays. Default export `{ id, setup }`; no JSX.
import { pairSession, singleSession } from "./pair-config.js"

// Pure helper: should the pane move to `pair`, given the current route? Never from the task's
// single-agent session (`single`), which runs in its own pane beside the pair.
export const shouldReturn = (route, pair, parentOf, single = null) =>
  route?.type === "session" && route.sessionID !== pair && route.sessionID !== single && !parentOf(route.sessionID)

export default {
  id: "pair-pane-tui",
  setup: (ctx) => {
    const directory = ctx.location?.directory
    return ctx.data.on("session.inbox.enqueued", (event) => {
      const pair = pairSession(directory)
      if (!pair || event.data?.sessionID !== pair) return
      const route = ctx.ui.router.current()
      if (shouldReturn(route, pair, (id) => ctx.data.session.get(id)?.parentID, singleSession(directory))) {
        ctx.ui.router.navigate({ type: "session", sessionID: pair })
      }
    })
  },
}
