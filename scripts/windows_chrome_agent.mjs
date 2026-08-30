#!/usr/bin/env node
/**
 * Host-side Windows Chrome bridge agent.
 *
 * Docker Desktop 容器无法执行 Windows chrome.exe，因此在 WSL/宿主机跑本代理，
 * 容器通过 UPSTREAM_OPS_WINDOWS_CHROME_AGENT=http://host.docker.internal:19265
 * 把 bridge 调用转发到这里。
 *
 * 协议：
 *   GET  /healthz  -> { ok: true }
 *   POST /v1/run   -> 调用 windows_chrome_bridge.mjs，原样返回其 stdout JSON
 *     body: {
 *       action, site_url, settings_url, proxy?, timeout_seconds?,
 *       stdin?: object|string   // login/request 的 stdin
 *     }
 */
import { createServer } from "node:http"
import { execFileSync, spawn } from "node:child_process"
import { fileURLToPath } from "node:url"
import path from "node:path"

const __dirname = path.dirname(fileURLToPath(import.meta.url))
const bridgeScript = path.join(__dirname, "windows_chrome_bridge.mjs")
const listenHost = process.env.UPSTREAM_OPS_CHROME_AGENT_HOST || "127.0.0.1"
const listenPort = Number(process.env.UPSTREAM_OPS_CHROME_AGENT_PORT || 19265)
const nodeBin = process.env.UPSTREAM_OPS_CHROME_AGENT_NODE || process.execPath
const useWindowsNode = /(?:^|[\\/])node\.exe$/i.test(nodeBin)
const nodeExecutable = useWindowsNode
  ? execFileSync("wslpath", ["-u", nodeBin], { encoding: "utf8" }).trim()
  : nodeBin
const bridgeArg = useWindowsNode
  ? execFileSync("wslpath", ["-w", bridgeScript], { encoding: "utf8" }).trim()
  : bridgeScript

const server = createServer(async (req, res) => {
  try {
    if (req.method === "GET" && (req.url === "/healthz" || req.url === "/")) {
      return json(res, 200, { ok: true, bridge: bridgeScript })
    }
    if (req.method === "POST" && req.url === "/v1/run") {
      const body = await readJSON(req)
      const abortController = new AbortController()
      const abortBridge = () => abortController.abort()
      req.once("aborted", abortBridge)
      res.once("close", abortBridge)
      let result
      try {
        result = await runBridge(body, abortController.signal)
      } finally {
        req.off("aborted", abortBridge)
        res.off("close", abortBridge)
      }
      // 桥接自身已输出 JSON；原样回传，附带 stderr 便于排错
      res.writeHead(result.exitCode === 0 ? 200 : 502, {
        "Content-Type": "application/json; charset=utf-8",
        "X-Bridge-Exit": String(result.exitCode),
        "X-Bridge-Stderr": encodeURIComponent(result.stderr.slice(0, 2000)),
      })
      res.end(result.stdout || JSON.stringify({
        ok: false,
        error: result.stderr || `bridge exit ${result.exitCode}`,
      }))
      return
    }
    json(res, 404, { ok: false, error: "not found" })
  } catch (error) {
    json(res, 500, {
      ok: false,
      error: error instanceof Error ? error.message : String(error),
    })
  }
})

server.listen(listenPort, listenHost, () => {
  console.error(`[windows-chrome-agent] listening on http://${listenHost}:${listenPort}`)
  console.error(`[windows-chrome-agent] bridge=${bridgeArg} node=${nodeBin}`)
})

function json(res, status, payload) {
  const body = JSON.stringify(payload)
  res.writeHead(status, { "Content-Type": "application/json; charset=utf-8" })
  res.end(body)
}

function readJSON(req) {
  return new Promise((resolve, reject) => {
    const chunks = []
    req.on("data", (c) => chunks.push(c))
    req.on("end", () => {
      try {
        const raw = Buffer.concat(chunks).toString("utf8")
        resolve(raw ? JSON.parse(raw) : {})
      } catch (error) {
        reject(error)
      }
    })
    req.on("error", reject)
  })
}

function runBridge(input, signal) {
  const action = String(input.action || "settings")
  const siteUrl = String(input.site_url || "").replace(/\/$/, "")
  const settingsUrl = String(input.settings_url || "")
  const timeoutSec = Number(input.timeout_seconds || 120)
  if (!siteUrl || !settingsUrl) {
    return Promise.reject(new Error("site_url and settings_url are required"))
  }
  const args = [
    bridgeArg,
    "--url", siteUrl,
    "--settings-url", settingsUrl,
    "--timeout", String(timeoutSec),
    "--action", action,
  ]
  if (input.proxy) args.push("--proxy", String(input.proxy))

  let stdinPayload = ""
  if (input.stdin != null) {
    stdinPayload = typeof input.stdin === "string"
      ? input.stdin
      : JSON.stringify(input.stdin)
  }

  return new Promise((resolve) => {
    const child = spawn(nodeExecutable, args, {
      stdio: ["pipe", "pipe", "pipe"],
      env: process.env,
    })
    const stdoutChunks = []
    const stderrChunks = []
    let settled = false
	let timer
    const killChild = () => {
      if (!child.killed) {
        try { child.kill("SIGKILL") } catch {}
      }
    }
    const onAbort = () => killChild()
	child.on("error", (error) => {
	  if (settled) return
	  settled = true
	  if (timer) clearTimeout(timer)
	  signal?.removeEventListener("abort", onAbort)
	  resolve({
	    exitCode: 1,
	    stdout: "",
	    stderr: error instanceof Error ? error.message : String(error),
	  })
	})
    if (signal?.aborted) onAbort()
    else signal?.addEventListener("abort", onAbort, { once: true })
    child.stdout.on("data", (c) => stdoutChunks.push(c))
    child.stderr.on("data", (c) => stderrChunks.push(c))
    if (stdinPayload) {
      child.stdin.write(stdinPayload)
    }
    child.stdin.end()
	timer = setTimeout(() => {
      killChild()
    }, (timeoutSec + 25) * 1000)
    child.on("close", (code) => {
      if (settled) return
      settled = true
      clearTimeout(timer)
      signal?.removeEventListener("abort", onAbort)
      resolve({
        exitCode: code ?? 1,
        stdout: Buffer.concat(stdoutChunks).toString("utf8").trim(),
        stderr: Buffer.concat(stderrChunks).toString("utf8").trim(),
      })
    })
  })
}
