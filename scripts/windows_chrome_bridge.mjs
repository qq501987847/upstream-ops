#!/usr/bin/env node

import { execFileSync } from "node:child_process"
import { readFile } from "node:fs/promises"
import { fileURLToPath } from "node:url"

const options = parseArgs(process.argv.slice(2))
const siteUrl = options.url
const settingsUrl = options["settings-url"]
const timeoutMs = Number(options.timeout ?? 120) * 1000
const browserFetchTimeoutMs = Math.min(timeoutMs, 30_000)
const debugPort = Number(options.port ?? 19266)
const action = options.action ?? "settings"
const requestAction = action === "request" || action === "request-session"
const actionInput = requestAction || action === "login" ? JSON.parse(await readStdin()) : null
// 始终以 API settings 页作为同源宿主页。siteUrl 可能重定向到独立前端域名，
// 再从前端域名 fetch API 会触发 CORS/Cloudflare 预检并长期悬挂。
const launchUrl = settingsUrl

if (!siteUrl || !settingsUrl) fail("--url and --settings-url are required")

const chromeExe = "/mnt/c/Program Files/Google/Chrome/Application/chrome.exe"
const chromeWindowsExe = "C:\\Program Files\\Google\\Chrome\\Application\\chrome.exe"
const isolatedDesktopLauncher = fileURLToPath(
  new URL("./start_chrome_isolated_desktop.ps1", import.meta.url),
)
const windowsUser = process.env.USER || "wei"
const profile = `C:\\Users\\${windowsUser}\\AppData\\Local\\UpstreamOps\\ChromeBridge-${debugPort}`

let browserSocket

try {
  if (action === "close") {
    await closeExistingBrowser()
    output({ ok: true, error: "" })
    process.exit(0)
  }
  const reusedChrome = await ensureChrome()
  const deadline = Date.now() + timeoutMs
  let lastError = "Chrome CDP is not ready"

  // request-session 会保留同一个 Chrome。后续请求先直接复用已有的
  // cf_clearance；只有仍命中 Cloudflare 拦截时才重新走 settings 清障。
  if (action === "request-session" && reusedChrome) {
    try {
      const { target } = await findTarget()
      const cdp = await connectCDP(target.webSocketDebuggerUrl)
      browserSocket = cdp
      const browserResponse = await evaluateRequest(cdp, actionInput)
      if (!isCloudflareBlock(browserResponse)) {
        output({
          ok: true,
          status_code: browserResponse.status,
          body: browserResponse.body,
          error: "",
        })
        cdp.close()
        browserSocket = undefined
        process.exit(0)
      }
      cdp.close()
      browserSocket = undefined
    } catch (error) {
      lastError = error instanceof Error ? error.message : String(error)
    }
  }

  while (Date.now() < deadline) {
    try {
      const { target } = await findTarget()
      const cdp = await connectCDP(target.webSocketDebuggerUrl)
      browserSocket = cdp
      const result = await evaluateSettings(cdp)
      if (result.status === 200 && result.jsonReceived) {
        if (requestAction) {
          const browserResponse = await evaluateRequest(cdp, actionInput)
          output({
            ok: true,
            status_code: browserResponse.status,
            body: browserResponse.body,
            error: "",
          })
          if (action === "request-session") {
            cdp.close()
            browserSocket = undefined
          } else {
            await closeBrowser(cdp)
          }
          process.exit(0)
        }
        if (action === "login") {
          const login = await evaluateLogin(cdp, actionInput)
          if (!login.ok) {
            lastError = login.error || `login returned HTTP ${login.status}`
            cdp.close()
            browserSocket = undefined
            await sleep(2000)
            continue
          }
          const session = await readBrowserSession(cdp)
          output({
            ok: true,
            access_token: login.accessToken,
            refresh_token: login.refreshToken,
            expires_in: login.expiresIn,
            verified: login.verified,
            cookies: session.cookies,
            user_agent: session.userAgent,
            error: "",
          })
          await closeBrowser(cdp)
          process.exit(0)
        }
        const session = await readBrowserSession(cdp)
        output({
          ok: true,
          site_key: result.siteKey,
          token: "",
          cookies: session.cookies,
          user_agent: session.userAgent,
          turnstile_enabled: result.turnstileEnabled,
          settings_status: result.status,
          error: "",
        })
        await closeBrowser(cdp)
        process.exit(0)
      }
      lastError = result.error || `settings returned HTTP ${result.status}`
      cdp.close()
      browserSocket = undefined
    } catch (error) {
      lastError = error instanceof Error ? error.message : String(error)
    }
    await sleep(2000)
  }
  fail(`Chrome bridge timeout: ${lastError}`)
} catch (error) {
  fail(error instanceof Error ? error.message : String(error))
}

function parseArgs(args) {
  const result = {}
  for (let index = 0; index < args.length; index += 1) {
    const item = args[index]
    if (!item.startsWith("--")) continue
    result[item.slice(2)] = args[index + 1] ?? ""
    index += 1
  }
  return result
}

function launchChrome() {
  // 所有 action（settings / login / request）一律走 Windows 隔离虚拟桌面：
  // 不抢主桌面焦点、不弹前台窗，后台虚拟完成 CF 清障与登录。
  // 早期仅 request 走隔离桌面，login/settings 会在主桌面弹出可见窗口打断工作。
  const args = [
    `--remote-debugging-port=${debugPort}`,
    "--remote-debugging-address=127.0.0.1",
    `--user-data-dir=${profile}`,
    `--app=${launchUrl}`,
    "--window-size=640,760",
    "--start-minimized",
    "--window-position=-32000,-32000",
    "--no-first-run",
    "--no-default-browser-check",
  ]
  if (options.proxy) args.push(`--proxy-server=${options.proxy}`)
  launchChromeOnIsolatedDesktop(args)
}

async function ensureChrome() {
  try {
    await findTarget()
    if (action === "request-session") {
      return true
    }
  } catch {
    // 被外层取消/强杀后，Windows Chrome 可能仍占用同一 user-data-dir，
    // 但 CDP 已不可达。此时再次启动只会唤醒僵尸实例，必须按专用 profile
    // 精确清理；不能 taskkill 全部 chrome.exe 影响用户浏览器。
    terminateStaleChrome()
    await sleep(500)
  }
  launchChrome()
  return false
}

function terminateStaleChrome() {
  const profileNeedle = `ChromeBridge-${debugPort}`
  const script = [
    `$needle = ${psQuote(profileNeedle)}`,
	"$matches = @(Get-CimInstance Win32_Process |",
	"  Where-Object { $_.Name -eq 'chrome.exe' -and $_.CommandLine -like ('*' + $needle + '*') })",
	"$roots = @($matches | Select-Object -ExpandProperty ParentProcessId -Unique)",
	"foreach ($rootPid in $roots) { & taskkill.exe /PID $rootPid /T /F 2>$null | Out-Null }",
	"foreach ($process in $matches) { Stop-Process -Id $process.ProcessId -Force -ErrorAction SilentlyContinue }",
  ].join(" ")
  try {
    execFileSync("powershell.exe", [
      "-NoProfile",
      "-NonInteractive",
      "-Command",
      script,
    ], { stdio: "ignore", timeout: 10_000 })
  } catch {}
}

function psQuote(value) {
  return `'${String(value).replaceAll("'", "''")}'`
}

async function closeExistingBrowser() {
  try {
    const { target } = await findTarget()
    const cdp = await connectCDP(target.webSocketDebuggerUrl)
    browserSocket = cdp
    await closeBrowser(cdp)
  } catch {
    browserSocket = undefined
  }
}

function launchChromeOnIsolatedDesktop(args) {
  const windowsLauncher = process.platform === "win32"
    ? isolatedDesktopLauncher
    : execFileSync("wslpath", ["-w", isolatedDesktopLauncher], {
        encoding: "utf8",
      }).trim()
  const encodedArgs = Buffer.from(JSON.stringify(args), "utf8").toString("base64")
  execFileSync("powershell.exe", [
    "-NoProfile",
    "-NonInteractive",
    "-ExecutionPolicy", "Bypass",
    "-File", windowsLauncher,
    "-Executable", chromeWindowsExe,
    "-ArgumentsBase64", encodedArgs,
    "-DesktopName", `UpstreamOpsChromeBridge${debugPort}`,
  ], { stdio: "pipe" })
}

async function cdpHosts() {
  const hosts = ["127.0.0.1"]
  try {
    const resolv = await readFile("/etc/resolv.conf", "utf8")
    const match = resolv.match(/^nameserver\s+([^\s]+)$/m)
    if (match?.[1] && !hosts.includes(match[1])) hosts.push(match[1])
  } catch {}
  return hosts
}

async function findTarget() {
  let lastError = "Chrome CDP is not ready"
  for (const host of await cdpHosts()) {
    try {
      const response = await fetch(`http://${host}:${debugPort}/json/list`, {
        signal: AbortSignal.timeout(1500),
      })
      const targets = await response.json()
	  const pages = targets.filter((item) => item.type === "page")
      const target = pages.find(
        (item) =>
          (item.url.startsWith(new URL(siteUrl).origin) ||
            item.url === settingsUrl),
	  ) ?? pages[0]
      if (target?.webSocketDebuggerUrl) return { host, target }
      lastError = "target page is not ready"
    } catch (error) {
      lastError = error instanceof Error ? error.message : String(error)
    }
  }
  throw new Error(lastError)
}

function connectCDP(webSocketUrl) {
  return new Promise((resolve, reject) => {
    const socket = new WebSocket(webSocketUrl)
    let nextId = 0
    const pending = new Map()
    const timer = setTimeout(() => reject(new Error("CDP connect timeout")), 5000)

    socket.addEventListener("open", () => {
      clearTimeout(timer)
      resolve({
        request(method, params = {}) {
          return new Promise((requestResolve, requestReject) => {
            const id = ++nextId
			const requestTimer = setTimeout(() => {
			  pending.delete(id)
			  requestReject(new Error(`CDP ${method} timeout`))
			}, browserFetchTimeoutMs + 5000)
			pending.set(id, { resolve: requestResolve, reject: requestReject, timer: requestTimer })
            socket.send(JSON.stringify({ id, method, params }))
          })
        },
        close() {
          socket.close()
        },
      })
    })
    socket.addEventListener("message", (event) => {
      const message = JSON.parse(event.data)
      if (!message.id || !pending.has(message.id)) return
      const request = pending.get(message.id)
      pending.delete(message.id)
	  clearTimeout(request.timer)
      if (message.error) request.reject(new Error(message.error.message))
      else request.resolve(message.result)
    })
	socket.addEventListener("close", () => {
	  for (const request of pending.values()) {
	    clearTimeout(request.timer)
	    request.reject(new Error("CDP WebSocket closed"))
	  }
	  pending.clear()
	})
    socket.addEventListener("error", () => {
      clearTimeout(timer)
      reject(new Error("CDP WebSocket error"))
    })
  })
}

async function evaluateSettings(cdp) {
  const expression = `
    (async () => {
      try {
        const response = await fetch(${JSON.stringify(settingsUrl)}, {
          credentials: "include",
          cache: "no-store",
          signal: AbortSignal.timeout(${browserFetchTimeoutMs})
        });
        const text = await response.text();
        let json = null;
        try { json = JSON.parse(text); } catch {}
        const payload = json && typeof json === "object"
          ? (json.data && typeof json.data === "object" ? json.data : json)
          : null;
        return {
          status: response.status,
          jsonReceived: Boolean(json),
          turnstileEnabled: payload?.turnstile_enabled ?? null,
          siteKey: String(payload?.turnstile_site_key ?? ""),
          error: json ? "" : text.slice(0, 160).replace(/\\s+/g, " ")
        };
      } catch (error) {
        return {
          status: 0,
          jsonReceived: false,
          turnstileEnabled: null,
          siteKey: "",
          error: String(error)
        };
      }
    })()
  `
  const result = await cdp.request("Runtime.evaluate", {
    expression,
    awaitPromise: true,
    returnByValue: true,
  })
  return result.result?.value ?? { status: 0, error: "empty CDP result" }
}

async function evaluateLogin(cdp, input) {
  const loginUrl = new URL("/api/v1/auth/login", siteUrl).toString()
  const meUrl = new URL("/api/v1/auth/me", siteUrl).toString()
  const expression = `
    (async () => {
      try {
        const input = ${JSON.stringify(input)};
        const body = {
          ...(input.extra && typeof input.extra === "object" ? input.extra : {}),
          email: input.email,
          password: input.password
        };
        if (input.turnstile_token) body.turnstile_token = input.turnstile_token;
        const response = await fetch(${JSON.stringify(loginUrl)}, {
          method: "POST",
          credentials: "include",
          headers: { "Content-Type": "application/json" },
		  body: JSON.stringify(body),
		  signal: AbortSignal.timeout(${browserFetchTimeoutMs})
        });
        const json = await response.json().catch(() => null);
        const payload = json?.data && typeof json.data === "object" ? json.data : {};
        if (!response.ok || json?.code !== 0 || !payload.access_token) {
          return {
            ok: false,
            status: response.status,
            error: String(json?.message || "browser login failed")
          };
        }
        const verify = await fetch(${JSON.stringify(meUrl)}, {
          credentials: "include",
		  headers: { "Authorization": "Bearer " + payload.access_token },
		  signal: AbortSignal.timeout(${browserFetchTimeoutMs})
        });
        return {
          ok: verify.ok,
          status: response.status,
          verified: verify.ok,
          accessToken: String(payload.access_token),
          refreshToken: String(payload.refresh_token || ""),
          expiresIn: Number(payload.expires_in || 0),
          error: verify.ok ? "" : "browser login verification failed: HTTP " + verify.status
        };
      } catch (error) {
        return { ok: false, status: 0, error: String(error) };
      }
    })()
  `
  const result = await cdp.request("Runtime.evaluate", {
    expression,
    awaitPromise: true,
    returnByValue: true,
  })
  return result.result?.value ?? { ok: false, error: "empty login result" }
}

async function evaluateRequest(cdp, input) {
  const expression = `
    (async () => {
      try {
        const input = ${JSON.stringify(input)};
        const init = {
          method: input.method || "GET",
          credentials: "include",
          cache: "no-store",
          signal: AbortSignal.timeout(${browserFetchTimeoutMs}),
          headers: input.headers || {}
        };
        if (input.body !== null && input.body !== undefined) {
          init.body = typeof input.body === "string"
            ? input.body
            : JSON.stringify(input.body);
        }
        const response = await fetch(input.url, init);
        return { status: response.status, body: await response.text() };
      } catch (error) {
        return { status: 0, body: "", error: String(error) };
      }
    })()
  `
  const result = await cdp.request("Runtime.evaluate", {
    expression,
    awaitPromise: true,
    returnByValue: true,
  })
  const value = result.result?.value
  if (!value || value.status === 0) {
    throw new Error(value?.error || "empty browser request result")
  }
  return value
}

function isCloudflareBlock(response) {
  if (!response || response.status !== 403) return false
  const body = String(response.body || "").toLowerCase()
  return body.includes("cloudflare") || body.includes("cf-ray") ||
    body.includes("challenge-platform") || body.includes("just a moment")
}

async function readBrowserSession(cdp) {
  const [cookiesResult, uaResult] = await Promise.all([
    cdp.request("Network.getCookies", { urls: [siteUrl, settingsUrl] }),
    cdp.request("Runtime.evaluate", {
      expression: "navigator.userAgent",
      returnByValue: true,
    }),
  ])
  return {
    cookies: (cookiesResult.cookies ?? [])
      .map((cookie) => `${cookie.name}=${cookie.value}`)
      .join("; "),
    userAgent: String(uaResult.result?.value ?? ""),
  }
}

async function closeBrowser(cdp) {
  try {
    await Promise.race([
      cdp.request("Browser.close"),
      sleep(1500),
    ])
  } catch {}
  cdp.close()
  browserSocket = undefined
}

function output(value) {
  process.stdout.write(`${JSON.stringify(value)}\n`)
}

function fail(message) {
  output({ ok: false, error: message })
  if (browserSocket) void closeBrowser(browserSocket)
  process.exit(1)
}

function sleep(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms))
}

function readStdin() {
  return new Promise((resolve, reject) => {
    let value = ""
    process.stdin.setEncoding("utf8")
    process.stdin.on("data", (chunk) => {
      value += chunk
    })
    process.stdin.on("end", () => resolve(value))
    process.stdin.on("error", reject)
  })
}
