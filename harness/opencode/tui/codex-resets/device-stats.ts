import { execFile } from "node:child_process"
import { readFile, readdir } from "node:fs/promises"
import { cpus, platform } from "node:os"
import { join } from "node:path"
import { promisify } from "node:util"

const exec = promisify(execFile)

type DeviceEnvironment = {
  OPENCODE_STATUSLINE_DEVICE?: string
  OPENCODE_STATUSLINE_ROOT?: string
  SSH_CONNECTION?: string
}

export type DeviceStats = {
  values: { label: "cpu" | "gpu" | "mem" | "disk"; percent: number }[]
}

export async function deviceStats(directory: string, env: DeviceEnvironment = process.env): Promise<DeviceStats | undefined> {
  const show = env.OPENCODE_STATUSLINE_DEVICE ?? (platform() === "linux" || env.SSH_CONNECTION ? "1" : "0")
  if (show !== "1") return undefined

  const root = env.OPENCODE_STATUSLINE_ROOT ?? "/"
  const device: DeviceStats = { values: [] }
  const [load, processors, memory, devices] = await Promise.all([
    readFile(join(root, "proc/loadavg"), "utf8").catch(() => ""),
    readFile(join(root, "proc/cpuinfo"), "utf8").catch(() => ""),
    readFile(join(root, "proc/meminfo"), "utf8").catch(() => ""),
    readdir(join(root, "sys/devices/platform")).catch(() => []),
  ])
  const cores = processors.match(/^processor\s*:/gm)?.length ?? cpus().length
  if (load.trim() && cores > 0 && Number.isFinite(Number(load.trim().split(/\s+/)[0]))) {
    device.values.push({ label: "cpu", percent: Math.round(Number(load.trim().split(/\s+/)[0]) * 100 / cores) })
  }

  for (const path of ["sys/devices/platform/gpu.0/load", "sys/devices/gpu.0/load", ...devices.filter((name) => name.endsWith(".gpu")).map((name) => `sys/devices/platform/${name}/load`)]) {
    const load = await readFile(join(root, path), "utf8").catch(() => "")
    if (!load.trim() || !Number.isFinite(Number(load))) continue
    device.values.push({ label: "gpu", percent: Math.floor(Number(load) / 10) })
    break
  }
  if (!device.values.some((value) => value.label === "gpu") && !env.OPENCODE_STATUSLINE_ROOT) {
    const result = await exec("nvidia-smi", ["--query-gpu=utilization.gpu", "--format=csv,noheader,nounits"], { timeout: 1000 }).catch(() => undefined)
    const load = result?.stdout.trim().split("\n")[0]
    if (load && Number.isFinite(Number(load))) device.values.push({ label: "gpu", percent: Number(load) })
  }

  const total = Number(memory.match(/^MemTotal:\s+(\d+)/m)?.[1])
  const available = Number(memory.match(/^MemAvailable:\s+(\d+)/m)?.[1])
  if (total > 0 && Number.isFinite(available)) {
    device.values.push({ label: "mem", percent: Math.floor((total - available) * 100 / total) })
  }
  const disk = await exec("df", ["-P", directory || "/"], { timeout: 1000 }).catch(() => undefined)
  const percent = disk?.stdout.trim().split("\n")[1]?.trim().split(/\s+/)[4]?.match(/^(\d+)%$/)?.[1]
  if (percent !== undefined) device.values.push({ label: "disk", percent: Number(percent) })

  return device.values.length ? device : undefined
}
