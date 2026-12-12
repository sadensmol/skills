import assert from "node:assert/strict"
import { execFileSync, spawnSync } from "node:child_process"
import { mkdtemp, mkdir, rm, writeFile } from "node:fs/promises"
import { tmpdir } from "node:os"
import { dirname, join } from "node:path"
import { fileURLToPath } from "node:url"
import { test } from "node:test"
import { deviceStats } from "./device-stats.js"

const cwd = process.cwd()
const claudeStatus = fileURLToPath(new URL("../../../claude-code/statusline.sh", import.meta.url))

async function fixture(t, files) {
  const root = await mkdtemp(join(tmpdir(), "device-stats-"))
  t.after(() => rm(root, { recursive: true, force: true }))
  for (const [path, content] of Object.entries(files)) {
    await mkdir(dirname(join(root, path)), { recursive: true })
    await writeFile(join(root, path), content)
  }
  return { OPENCODE_STATUSLINE_DEVICE: "1", OPENCODE_STATUSLINE_ROOT: root }
}

test("remote device reports normalized CPU load, GPU, memory and working-folder disk", async (t) => {
  const env = await fixture(t, {
    "proc/loadavg": "3.00 2.00 1.00 1/100 42\n",
    "proc/cpuinfo": "processor: 0\nprocessor: 1\nprocessor: 2\nprocessor: 3\n",
    "proc/meminfo": "MemTotal: 1000 kB\nMemAvailable: 250 kB\n",
    "sys/devices/platform/gpu.0/load": "420\n",
  })
  const stats = await deviceStats(cwd, env)
  assert.deepEqual(stats.values.slice(0, 3), [
    { label: "cpu", percent: 75 },
    { label: "gpu", percent: 42 },
    { label: "mem", percent: 75 },
  ])
  const disk = execFileSync("df", ["-P", cwd], { encoding: "utf8" }).split("\n")[1].match(/\s(\d+)%\s/)[1]
  assert.deepEqual(stats.values[3], { label: "disk", percent: Number(disk) })

  const claude = spawnSync("bash", [claudeStatus], {
    input: JSON.stringify({ cwd, model: { display_name: "test" } }),
    encoding: "utf8",
    env: { ...process.env, CLAUDE_STATUSLINE_DEVICE: "1", CLAUDE_STATUSLINE_ROOT: env.OPENCODE_STATUSLINE_ROOT },
    timeout: 5000,
  })
  assert.equal(claude.status, 0, claude.stderr)
  const deviceLine = `· ${stats.values.map((value) => `${value.label} ${value.percent}%`).join(" ")}`
  assert.ok(claude.stdout.replace(/\x1b\[[0-9;]*m/g, "").trim().endsWith(deviceLine), claude.stdout)
})

test("device override disables collection", async () => {
  assert.equal(await deviceStats(cwd, { OPENCODE_STATUSLINE_DEVICE: "0" }), undefined)
})

test("named Jetson GPU paths report per-mille load as whole percent", async (t) => {
  const env = await fixture(t, { "sys/devices/platform/17000000.gpu/load": "427\n" })
  const stats = await deviceStats(cwd, env)
  assert.equal(stats.values.find((value) => value.label === "gpu").percent, 42)
})

test("alternate Jetson GPU path works without a platform directory", async (t) => {
  const env = await fixture(t, { "sys/devices/gpu.0/load": "900\n" })
  const stats = await deviceStats(cwd, env)
  assert.equal(stats.values.find((value) => value.label === "gpu").percent, 90)
})

test("missing optional sources leave available metrics visible", async (t) => {
  const env = await fixture(t, {})
  const stats = await deviceStats(cwd, env)
  assert.deepEqual(stats.values.map((value) => value.label), ["disk"])
  assert.equal(await deviceStats(join(env.OPENCODE_STATUSLINE_ROOT, "missing"), env), undefined)
})

test("malformed counters never appear as NaN or as empty zero measurements", async (t) => {
  const env = await fixture(t, {
    "proc/loadavg": "not-a-load\n",
    "proc/meminfo": "MemTotal: 1000 kB\n",
    "sys/devices/platform/gpu.0/load": "\n",
  })
  const stats = await deviceStats(cwd, env)
  assert.deepEqual(stats.values.map((value) => value.label), ["disk"])
})

test("CPU reports load above capacity instead of clipping it to 100 percent", async (t) => {
  const env = await fixture(t, {
    "proc/loadavg": "4.80 2.00 1.00 1/100 42\n",
    "proc/cpuinfo": "processor: 0\nprocessor: 1\nprocessor: 2\nprocessor: 3\n",
  })
  const stats = await deviceStats(cwd, env)
  assert.equal(stats.values.find((value) => value.label === "cpu").percent, 120)
})
