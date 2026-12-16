
export const OPENAI = "openai"
const USAGE_API = "https://chatgpt.com/backend-api/wham/usage"
const WEEK_S = 7 * 24 * 3600
const FRESH_MS = 6 * 3600 * 1000

export type Window = { used_percent: number; limit_window_seconds: number; reset_at: number }
type Usage = { rate_limit?: { primary_window?: Window | null; secondary_window?: Window | null } | null }

export type Resets = {
  scheduled?: { tweet_id: string; scheduled_for: string } | null
  events?: { tweet_id: string; announced_at: string }[]
}

export type Tone = "warn" | "ok" | "muted"
export type Selected = { providerID: string } | undefined

export function isOpenAI(model: Selected): boolean {
  return model?.providerID === OPENAI
}

export type Login = { access: string; accountId: string }

// Reads the OpenAI login from the v2 credential table, read-only. Any failure (no file, no table, no row,
// an expired token, a runtime without a SQLite module) gives undefined.
export async function openaiLogin(dbFile: string, now: number): Promise<Login | undefined> {
  let db: { prepare(sql: string): { get(): unknown }; close(): void } | undefined
  try {
    db = await openReadOnly(dbFile)
    const row = db.prepare("SELECT value FROM credential WHERE integration_id = 'openai' ORDER BY active DESC, time_updated DESC LIMIT 1").get() as
      | { value?: unknown }
      | undefined
    if (typeof row?.value !== "string") return undefined
    const value = JSON.parse(row.value)
    if (value?.type !== "oauth" || typeof value.access !== "string" || !value.access) return undefined
    if (typeof value.expires === "number" && value.expires <= now) return undefined
    return { access: value.access, accountId: value.metadata?.accountID ?? "" }
  } catch {
    return undefined
  } finally {
    db?.close()
  }
}

// bun:sqlite in the OpenCode binary, node:sqlite under Node (the tests)
async function openReadOnly(file: string) {
  if (typeof Bun !== "undefined") {
    const { Database } = await import("bun:sqlite")
    return new Database(file, { readonly: true })
  }
  const { DatabaseSync } = await import("node:sqlite")
  return new DatabaseSync(file, { readOnly: true })
}

// weekly window of the plan limits; the API puts it in primary or secondary
export async function weekly(login: Login | undefined, fetchUsage: typeof fetch = fetch): Promise<Window | undefined> {
  if (!login) return undefined
  const res = await fetchUsage(USAGE_API, {
    headers: { Authorization: `Bearer ${login.access}`, "ChatGPT-Account-Id": login.accountId },
    signal: AbortSignal.timeout(10_000),
  })
  if (!res.ok) return undefined
  const limits = ((await res.json()) as Usage).rate_limit
  return [limits?.primary_window, limits?.secondary_window].find((w) => w?.limit_window_seconds === WEEK_S) ?? undefined
}

export function usageLine(w: Window | undefined): string {
  if (!w) return ""
  const when = new Date(w.reset_at * 1000).toLocaleString(undefined, { weekday: "short", hour: "2-digit", minute: "2-digit", hour12: false })
  return `wk ${Math.round(100 - w.used_percent)}% ↻${when}`
}

export function human(ms: number): string {
  const s = Math.abs(ms) / 1000
  if (s < 3600) return `${Math.floor(s / 60)}m`
  if (s < 86400) return `${Math.floor(s / 3600)}h`
  return `${Math.floor(s / 86400)}d`
}

export function line(data: Resets | undefined, now: number): { text: string; tone: Tone } {
  if (!data) return { text: "", tone: "muted" }
  const at = data.scheduled ? Date.parse(data.scheduled.scheduled_for) : NaN
  if (at > now) {
    return { text: `⟳ reset in ${human(at - now)}`, tone: "warn" }
  }
  const last = data.events?.[0] ? Date.parse(data.events[0].announced_at) : NaN
  if (Number.isNaN(last)) return { text: "", tone: "muted" }
  if (now - last < FRESH_MS) return { text: `✓ reset ${human(now - last)} ago`, tone: "ok" }
  return { text: `reset ${human(now - last)} ago`, tone: "muted" }
}

// the OpenAI part of the status line: empty on any other provider
export function openaiStatus(model: Selected, usage: Window | undefined, resets: Resets | undefined, now: number) {
  if (!isOpenAI(model)) return { usage: "", reset: { text: "", tone: "muted" as Tone } }
  return { usage: usageLine(usage), reset: line(resets, now) }
}
