import assert from "node:assert/strict"
import { mkdtemp, readFile, rm } from "node:fs/promises"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { test } from "node:test"
import { DatabaseSync } from "node:sqlite"
import { isOpenAI, line, openaiLogin, openaiStatus, usageLine, weekly } from "./resets.js"

const NOW = Date.parse("2026-12-16T12:00:00Z")
const WEEK_S = 7 * 24 * 3600
const RESET_AT = Date.parse("2026-12-20T09:30:00Z") / 1000
const OPENAI = { providerID: "openai" }
const GOOGLE = { providerID: "google-ai-plan" }
const SCHEDULED = { scheduled: { tweet_id: "1", scheduled_for: "2026-12-16T15:00:00Z" } }
const WINDOW = { used_percent: 37.4, limit_window_seconds: WEEK_S, reset_at: RESET_AT }
const SILENT = { usage: "", reset: { text: "", tone: "muted" } }

const FAKE_TOKEN = "fake-access-token"
const LATER = NOW + 3600_000
const SCHEMA = `CREATE TABLE credential (id text PRIMARY KEY, integration_id text, label text NOT NULL, value text NOT NULL,
  connector_id text, method_id text, active integer, time_created integer NOT NULL, time_updated integer NOT NULL)`

async function database(t, rows, { table = true } = {}) {
  const dir = await mkdtemp(join(tmpdir(), "codex-resets-"))
  t.after(() => rm(dir, { recursive: true, force: true }))
  const file = join(dir, "opencode.db")
  const db = new DatabaseSync(file)
  db.exec(table ? SCHEMA : "CREATE TABLE other (id text)")
  for (const [id, integration, value, updated] of table ? rows : []) {
    db.prepare("INSERT INTO credential VALUES (?, ?, 'l', ?, NULL, NULL, NULL, 1, ?)").run(id, integration, JSON.stringify(value), updated)
  }
  db.close()
  return file
}

const login = (extra = {}) => ({ type: "oauth", access: FAKE_TOKEN, refresh: "r", expires: LATER, metadata: { accountID: "acct" }, ...extra })

test("only an openai model counts as the OpenAI login", () => {
  assert.equal(isOpenAI(OPENAI), true)
  assert.equal(isOpenAI(GOOGLE), false)
  assert.equal(isOpenAI(undefined), false)
})

test("openai shows the weekly usage and the reset countdown", () => {
  const status = openaiStatus(OPENAI, WINDOW, SCHEDULED, NOW)
  assert.equal(status.usage, usageLine(WINDOW))
  assert.match(status.usage, /^wk 63% ↻/)
  assert.deepEqual(status.reset, { text: "⟳ reset in 3h", tone: "warn" })
})

test("a google session stays silent even with OpenAI data loaded", () => {
  assert.deepEqual(openaiStatus(GOOGLE, WINDOW, SCHEDULED, NOW), SILENT)
})

test("no selected model stays silent", () => {
  assert.deepEqual(openaiStatus(undefined, WINDOW, SCHEDULED, NOW), SILENT)
})

test("an old reset is muted and a fresh one is ok", () => {
  assert.deepEqual(line({ events: [{ tweet_id: "2", announced_at: "2026-12-16T10:00:00Z" }] }, NOW), { text: "✓ reset 2h ago", tone: "ok" })
  assert.deepEqual(line({ events: [{ tweet_id: "2", announced_at: "2026-12-10T12:00:00Z" }] }, NOW), { text: "reset 6d ago", tone: "muted" })
})

test("the login comes from the newest openai row of the credential table", async (t) => {
  const file = await database(t, [
    ["old", "openai", login({ access: "old-token" }), 1],
    ["new", "openai", login(), 2],
    ["other", "google-ai-plan", { type: "api", key: "k" }, 3],
  ])
  assert.deepEqual(await openaiLogin(file, NOW), { access: FAKE_TOKEN, accountId: "acct" })
})

test("reading the login leaves the database file unchanged", async (t) => {
  const file = await database(t, [["a", "openai", login(), 1]])
  const before = await readFile(file)
  await openaiLogin(file, NOW)
  assert.deepEqual(await readFile(file), before)
})

test("no login without a row, a table, a file, an oauth value or a live token", async (t) => {
  assert.equal(await openaiLogin(await database(t, [["g", "google-ai-plan", login(), 1]]), NOW), undefined)
  assert.equal(await openaiLogin(await database(t, [], { table: false }), NOW), undefined)
  assert.equal(await openaiLogin(join(tmpdir(), "codex-resets-missing", "opencode.db"), NOW), undefined)
  assert.equal(await openaiLogin(await database(t, [["k", "openai", { type: "api", key: "k" }, 1]]), NOW), undefined)
  assert.equal(await openaiLogin(await database(t, [["e", "openai", login({ expires: NOW - 1 }), 1]]), NOW), undefined)
})

test("weekly sends the login to the usage API and picks the week window", async () => {
  const day = { used_percent: 5, limit_window_seconds: 18000, reset_at: 1 }
  const calls = []
  const stub = async (url, init) => {
    calls.push({ url, headers: init.headers })
    return Response.json({ rate_limit: { primary_window: day, secondary_window: WINDOW } })
  }
  assert.deepEqual(await weekly({ access: FAKE_TOKEN, accountId: "acct" }, stub), WINDOW)
  assert.deepEqual(calls, [
    { url: "https://chatgpt.com/backend-api/wham/usage", headers: { Authorization: `Bearer ${FAKE_TOKEN}`, "ChatGPT-Account-Id": "acct" } },
  ])
})

test("weekly makes no request without a login", async () => {
  assert.equal(await weekly(undefined, async () => assert.fail("must not call the usage API")), undefined)
})

test("weekly gives no window for a refused request", async () => {
  assert.equal(await weekly({ access: FAKE_TOKEN, accountId: "" }, async () => new Response("no", { status: 401 })), undefined)
})
