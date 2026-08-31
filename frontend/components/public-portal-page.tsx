import { useCallback, useEffect, useState } from "react"
import { Link, useLocation } from "react-router-dom"
import {
  Activity,
  CircleAlert,
  Clock3,
  Copy,
  Download,
  FileJson,
  Github,
  KeyRound,
  Laptop,
  List,
  Loader2,
  LogOut,
  RefreshCw,
  Server,
  ShieldCheck,
  WalletCards,
} from "lucide-react"
import { Button } from "@/components/ui/button"
import { Card, CardContent } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import type {
  PublicGatewayModelStatus,
  PublicGatewayClientConfig,
  PublicGatewayModelsResponse,
  PublicGatewayPortalAccount,
  PublicGatewayStatusResponse,
} from "@/lib/api-types"
import { publicDownload, publicFetch, type PublicApiError } from "@/lib/public-api"
import { copyText } from "@/lib/clipboard"
import { cn } from "@/lib/utils"
import { relativeTime } from "@/lib/format"

const STATUS_REFRESH_MS = 30_000

type PortalView = "status" | "account"

function points(value: number | null | undefined) {
  if (value == null || !Number.isFinite(value)) return "—"
  return value.toLocaleString("zh-CN", {
    maximumFractionDigits: 2,
  })
}

function statusCopy(status: PublicGatewayModelStatus) {
  switch (status) {
    case "available":
      return "可用"
    case "degraded":
      return "降级"
    case "unavailable":
      return "不可用"
    default:
      return "待确认"
  }
}

function statusTone(status: PublicGatewayModelStatus) {
  switch (status) {
    case "available":
      return "border-success/40 bg-success/10 text-success"
    case "degraded":
      return "border-warning/40 bg-warning/10 text-warning"
    case "unavailable":
      return "border-danger/40 bg-danger/10 text-danger"
    default:
      return "border-border bg-muted/45 text-muted-foreground"
  }
}

function latencyCopy(band: string) {
  switch (band) {
    case "fast":
      return "< 2s"
    case "normal":
      return "2–8s"
    case "slow":
      return "> 8s"
    default:
      return "—"
  }
}

function viewFromPath(pathname: string): PortalView {
  return pathname === "/portal" ? "account" : "status"
}

/**
 * 没有任何管理端依赖的对外门户。
 * /status 为匿名状态页；/portal 使用短期 HttpOnly 会话查询一把 API Key 自己的数据。
 */
export function PublicPortalPage() {
  const location = useLocation()
  const view = viewFromPath(location.pathname)
  const [status, setStatus] = useState<PublicGatewayStatusResponse | null>(null)
  const [statusError, setStatusError] = useState<string | null>(null)
  const [statusLoading, setStatusLoading] = useState(true)
  const [account, setAccount] = useState<PublicGatewayPortalAccount | null>(null)
  const [accountLoading, setAccountLoading] = useState(view === "account")
  const [accountError, setAccountError] = useState<string | null>(null)
  const [apiKey, setAPIKey] = useState("")
  // 保留在当前页面内存中，仅用于显式导出客户端配置；不写 localStorage、URL 或 Cookie。
  const [sessionAPIKey, setSessionAPIKey] = useState("")
  const [submitting, setSubmitting] = useState(false)
  const [loggingOut, setLoggingOut] = useState(false)

  const loadStatus = useCallback(async () => {
    setStatusLoading(true)
    try {
      const data = await publicFetch<PublicGatewayStatusResponse>("/v1/status")
      setStatus(data)
      setStatusError(null)
    } catch (error) {
      const apiError = error as PublicApiError
      setStatus(null)
      setStatusError(
        apiError.status === 404
          ? "状态门户尚未启用。"
          : "暂时无法读取服务状态，请稍后刷新。",
      )
    } finally {
      setStatusLoading(false)
    }
  }, [])

  const loadAccount = useCallback(async (quiet = false) => {
    setAccountLoading(true)
    try {
      const data = await publicFetch<PublicGatewayPortalAccount>("/v1/portal/account")
      setAccount(data)
      setAccountError(null)
      return data
    } catch (error) {
      const apiError = error as PublicApiError
      setAccount(null)
      // 初次打开没有会话是常态，不把它显示成错误。
      if (!quiet && apiError.status !== 401) {
        setAccountError("暂时无法读取用量，请稍后重试。")
      } else if (apiError.status === 401) {
        setAccountError(null)
      }
      return null
    } finally {
      setAccountLoading(false)
    }
  }, [])

  useEffect(() => {
    void loadStatus()
    const timer = window.setInterval(() => void loadStatus(), STATUS_REFRESH_MS)
    return () => window.clearInterval(timer)
  }, [loadStatus])

  useEffect(() => {
    if (view === "account") void loadAccount(true)
  }, [loadAccount, view])

  async function createSession(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault()
    const key = apiKey.trim()
    if (!key) {
      setAccountError("请输入 API Key。")
      return
    }
    setSubmitting(true)
    setAccountError(null)
    try {
      // Key 仅在本次 POST 的请求头中使用；成功后服务端签发 HttpOnly 会话，前端马上清空输入值。
      await publicFetch("/v1/portal/session", {
        method: "POST",
        headers: { Authorization: `Bearer ${key}` },
      })
      setSessionAPIKey(key)
      setAPIKey("")
      const data = await loadAccount(true)
      if (!data) setAccountError("会话已创建，但暂时无法读取用量，请刷新后重试。")
    } catch (error) {
      const apiError = error as PublicApiError
      if (apiError.status === 401) {
        setAccountError("API Key 无效、已停用，或当前 IP 不在允许范围内。")
      } else if (apiError.status === 429) {
        setAccountError("尝试次数过多，请稍后再试。")
      } else {
        setAccountError("暂时无法验证 API Key，请稍后重试。")
      }
    } finally {
      setSubmitting(false)
    }
  }

  async function logout() {
    setLoggingOut(true)
    try {
      await publicFetch("/v1/portal/session", { method: "DELETE" })
    } finally {
      setAccount(null)
      setSessionAPIKey("")
      setAccountError(null)
      setLoggingOut(false)
    }
  }

  async function refresh() {
    await loadStatus()
    if (account) await loadAccount(true)
  }

  return (
    <main className="min-h-screen">
      <header className="border-b border-border bg-background/80 backdrop-blur-md">
        <div className="mx-auto flex min-h-16 w-full max-w-6xl items-center justify-between gap-4 px-4 sm:px-6">
          <Link to="/portal" className="flex min-w-0 items-center gap-3 text-foreground">
            <span className="flex size-9 shrink-0 items-center justify-center bg-primary text-primary-foreground shadow-[3px_3px_0_color-mix(in_srgb,var(--foreground)_18%,transparent)]">
              <Activity className="size-4" strokeWidth={2.5} />
            </span>
            <span className="min-w-0">
              <span className="block truncate font-[family-name:var(--font-display)] text-base font-semibold tracking-tight">
                API Gateway
              </span>
              <span className="ops-eyebrow block text-[9px]">PUBLIC ACCESS PORTAL</span>
            </span>
          </Link>
          <nav className="flex items-center gap-1" aria-label="门户导航">
            <PortalNavLink to="/portal" active={view === "account"}>我的用量</PortalNavLink>
            <PortalNavLink to="/status" active={view === "status"}>服务状态</PortalNavLink>
          </nav>
        </div>
      </header>

      <div className="mx-auto w-full max-w-6xl space-y-6 px-4 py-7 sm:px-6 sm:py-10">
        <section className="flex flex-col gap-4 border-b border-border pb-6 sm:flex-row sm:items-end sm:justify-between">
          <div className="space-y-2">
            <p className="ops-eyebrow">GATEWAY OBSERVABILITY</p>
            <h1 className="font-[family-name:var(--font-display)] text-3xl tracking-[-0.035em] text-foreground sm:text-4xl">
              {view === "status" ? "服务状态" : "API Key 自助查询"}
            </h1>
          </div>
          <Button size="sm" variant="outline" disabled={statusLoading || accountLoading} onClick={() => void refresh()}>
            <RefreshCw className={cn("size-3.5", (statusLoading || accountLoading) && "animate-spin")} />
            刷新视图
          </Button>
        </section>

        {view === "account" ? (
          <AccountSection
            account={account}
            baseURL={status?.base_url ?? ""}
            clientDownloadURL={status?.client_download_url ?? ""}
            clientFallbackURL={status?.client_fallback_url ?? ""}
            loading={accountLoading}
            error={accountError}
            apiKey={apiKey}
            submitting={submitting}
            loggingOut={loggingOut}
            onAPIKeyChange={setAPIKey}
            onSubmit={createSession}
            onLogout={() => void logout()}
            onRefresh={() => void loadAccount()}
            sessionAPIKey={sessionAPIKey}
          />
        ) : <StatusBoard status={status} error={statusError} loading={statusLoading} />}
      </div>
    </main>
  )
}

function PortalNavLink({ to, active, children }: { to: string; active: boolean; children: React.ReactNode }) {
  return (
    <Link
      to={to}
      className={cn(
        "min-h-10 whitespace-nowrap px-3 text-sm leading-10 transition-[background-color,color] duration-150",
        active ? "bg-primary text-primary-foreground" : "text-muted-foreground hover:bg-accent hover:text-foreground",
      )}
    >
      {children}
    </Link>
  )
}

function StatusBoard({
  status,
  error,
  loading,
}: {
  status: PublicGatewayStatusResponse | null
  error: string | null
  loading: boolean
}) {
  return (
    <section className="space-y-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-2 text-sm font-medium">
          <Server className="size-4 text-primary" />
          已公开模型状态
        </div>
        {status?.updated_at ? (
          <p className="text-xs text-muted-foreground">更新于 {relativeTime(status.updated_at)}</p>
        ) : null}
      </div>
      {loading && !status ? (
        <div className="flex min-h-36 items-center justify-center border border-border bg-card text-sm text-muted-foreground">
          <Loader2 className="mr-2 size-4 animate-spin" /> 正在读取状态…
        </div>
      ) : error ? (
        <div className="border border-warning/40 bg-warning/10 px-4 py-4 text-sm text-foreground">
          <div className="flex items-center gap-2 font-medium"><CircleAlert className="size-4 text-warning" />{error}</div>
          <p className="mt-1 text-xs leading-5 text-muted-foreground">请联系服务管理员确认门户配置与公开模型列表。</p>
        </div>
      ) : status?.models.length ? (
        <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-3">
          {status.models.map((model) => (
            <article key={model.model} className="border border-border bg-card p-4 shadow-[var(--ops-surface-shadow)]">
              <div className="flex items-start justify-between gap-3">
                <p className="min-w-0 break-all font-mono text-sm font-medium text-foreground">{model.model}</p>
                <span className={cn("shrink-0 border px-2 py-1 text-xs font-medium", statusTone(model.status))}>
                  {statusCopy(model.status)}
                </span>
              </div>
              <div className="mt-5 grid grid-cols-2 gap-3 border-t border-border pt-3 text-xs">
                <span className="text-muted-foreground">延迟区间 <b className="ml-1 font-medium text-foreground">{latencyCopy(model.latency_band)}</b></span>
                <span className="text-right text-muted-foreground">{model.observed_at ? relativeTime(model.observed_at) : "暂无近期请求"}</span>
              </div>
            </article>
          ))}
        </div>
      ) : (
        <div className="border border-border bg-card px-4 py-8 text-center text-sm text-muted-foreground">
          管理员尚未公开任何模型状态。
        </div>
      )}
    </section>
  )
}

function AccountSection({
  account,
  baseURL,
  clientDownloadURL,
  clientFallbackURL,
  loading,
  error,
  apiKey,
  submitting,
  loggingOut,
  onAPIKeyChange,
  onSubmit,
  onLogout,
  onRefresh,
  sessionAPIKey,
}: {
  account: PublicGatewayPortalAccount | null
  baseURL: string
  clientDownloadURL: string
  clientFallbackURL: string
  loading: boolean
  error: string | null
  apiKey: string
  submitting: boolean
  loggingOut: boolean
  onAPIKeyChange: (value: string) => void
  onSubmit: (event: React.FormEvent<HTMLFormElement>) => Promise<void>
  onLogout: () => void
  onRefresh: () => void
  sessionAPIKey: string
}) {
  if (loading && !account) {
    return <div className="min-h-48 border border-border bg-card p-6 text-sm text-muted-foreground">正在恢复只读会话…</div>
  }
  if (!account) {
    return (
      <section className="space-y-5">
        <div className="grid gap-5 lg:grid-cols-[minmax(0,1fr)_minmax(0,0.9fr)]">
          <Card className="border-border bg-card">
            <CardContent className="p-5 sm:p-6">
              <div className="flex items-start gap-3">
                <span className="flex size-10 shrink-0 items-center justify-center bg-primary text-primary-foreground"><KeyRound className="size-4" /></span>
                <div>
                  <h2 className="text-xl font-semibold">查询我的用量</h2>
                </div>
              </div>
              <form className="mt-6 space-y-3" onSubmit={(event) => void onSubmit(event)}>
                <label className="block space-y-2">
                  <span className="text-xs font-medium text-foreground">API Key</span>
                  <Input
                    type="password"
                    autoComplete="off"
                    spellCheck={false}
                    className="h-11 font-mono text-sm"
                    placeholder="sk-…"
                    value={apiKey}
                    onChange={(event) => onAPIKeyChange(event.target.value)}
                  />
                </label>
                {error ? <p className="text-xs leading-5 text-destructive">{error}</p> : null}
                <Button className="w-full" type="submit" disabled={submitting}>
                  {submitting ? <Loader2 className="size-4 animate-spin" /> : <ShieldCheck className="size-4" />}
                  {submitting ? "验证中…" : "安全查询"}
                </Button>
              </form>
            </CardContent>
          </Card>
          <ConnectionCard baseURL={baseURL} apiKey={apiKey} authenticated={false} />
        </div>
        <ClientDownloadCard downloadURL={clientDownloadURL} fallbackURL={clientFallbackURL} />
      </section>
    )
  }

  const balance = account.balance
  const summary = account.usage?.summary
  return (
    <section className="space-y-5">
      <div className="flex flex-wrap items-center justify-between gap-3 border border-border bg-card px-4 py-3 shadow-[var(--ops-surface-shadow)]">
        <div className="min-w-0">
          <p className="text-xs text-muted-foreground">当前 API Key</p>
          <p className="mt-1 truncate font-mono text-sm font-medium text-foreground">{account.key_name} <span className="text-muted-foreground">{account.key_prefix}</span></p>
        </div>
        <div className="flex items-center gap-2">
          <Button variant="outline" size="sm" disabled={loading} onClick={onRefresh}><RefreshCw className={cn("size-3.5", loading && "animate-spin")} />刷新用量</Button>
          <Button variant="ghost" size="sm" disabled={loggingOut} onClick={onLogout}><LogOut className="size-3.5" />退出查询</Button>
        </div>
      </div>

      <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-4">
        <MetricCard icon={<WalletCards className="size-4" />} label="剩余积分" value={balance.limited ? points(balance.remaining_points) : "不限额"} tone="primary" />
        <MetricCard icon={<Activity className="size-4" />} label="累计已用" value={`${points(balance.used_points)} 积分`} />
        <MetricCard icon={<List className="size-4" />} label="总请求数" value={String(summary?.total_requests ?? 0)} />
        <MetricCard icon={<Clock3 className="size-4" />} label="近24小时请求" value={String(summary?.last_24h_requests ?? 0)} />
      </div>

      <Card className="border-border bg-card">
        <CardContent className="p-0">
          <div className="border-b border-border px-4 py-3"><p className="text-sm font-medium">此 Key 可见模型</p></div>
          {account.models.length ? (
            <div className="flex flex-wrap gap-2 p-4">{account.models.map((model) => <span key={model} className="border border-border bg-muted/35 px-2 py-1 font-mono text-xs text-foreground">{model}</span>)}</div>
          ) : <div className="px-4 py-9 text-center text-sm text-muted-foreground">管理员尚未同步该 Key 所属组的模型目录。</div>}
        </CardContent>
      </Card>

      <ConnectionCard baseURL={baseURL} apiKey={sessionAPIKey} authenticated />
      <ClientExportCard
        baseURL={baseURL}
        apiKey={sessionAPIKey}
        downloadURL={clientDownloadURL}
        fallbackURL={clientFallbackURL}
      />
    </section>
  )
}

function MetricCard({ icon, label, value, tone = "default" }: { icon: React.ReactNode; label: string; value: string; tone?: "default" | "primary" }) {
  return <Card className={cn("border-border bg-card", tone === "primary" && "border-primary/35")}><CardContent className="p-4"><div className="flex items-center gap-2 text-xs text-muted-foreground">{icon}{label}</div><p className="mt-4 tabular-nums font-[family-name:var(--font-display)] text-2xl tracking-[-0.025em] text-foreground">{value}</p></CardContent></Card>
}

function ClientDownloadCard({ downloadURL, fallbackURL }: { downloadURL: string; fallbackURL: string }) {
  const normalizedDownloadURL = downloadURL.trim()
  const normalizedFallbackURL = fallbackURL.trim()
  const hasDownloadURL = Boolean(normalizedDownloadURL || normalizedFallbackURL)

  return (
    <Card className="border-border bg-card">
      <CardContent className="p-5 sm:p-6">
        <div className="flex items-start gap-3">
          <span className="flex size-10 shrink-0 items-center justify-center bg-muted text-primary">
            <Laptop className="size-5" />
          </span>
          <div className="min-w-0">
            <h2 className="text-xl font-semibold">下载桌面客户端</h2>
            <p className="mt-1 text-sm leading-6 text-muted-foreground">
              支持 Windows 和 Linux；本站下载不可用时可使用 GitHub 备用入口。
            </p>
          </div>
        </div>
        <ClientDownloadLinks downloadURL={normalizedDownloadURL} fallbackURL={normalizedFallbackURL} />
        {!hasDownloadURL ? <p className="mt-3 text-xs leading-5 text-muted-foreground">管理员尚未配置客户端下载地址。</p> : null}
      </CardContent>
    </Card>
  )
}

function ClientDownloadLinks({ downloadURL, fallbackURL }: { downloadURL: string; fallbackURL: string }) {
  if (!downloadURL && !fallbackURL) return null
  return (
    <div className="mt-5 flex flex-wrap items-center gap-3">
      {downloadURL ? (
        <Button asChild>
          <a href={downloadURL} target="_blank" rel="noreferrer">
            <Download className="size-4" />
            本站下载
          </a>
        </Button>
      ) : null}
      {fallbackURL ? (
        <Button asChild variant="outline">
          <a href={fallbackURL} target="_blank" rel="noreferrer">
            <Github className="size-4" />
            GitHub 备用
          </a>
        </Button>
      ) : null}
    </div>
  )
}

function ConnectionCard({
  baseURL,
  apiKey,
  authenticated,
}: {
  baseURL: string
  apiKey: string
  authenticated: boolean
}) {
  const [copyState, setCopyState] = useState<"" | "copied" | "failed">("")
  const [testedModels, setTestedModels] = useState<string[] | null>(null)
  const [testingModels, setTestingModels] = useState(false)
  const [testError, setTestError] = useState<string | null>(null)
  const normalizedBaseURL = baseURL.trim().replace(/\/+$/, "")
  const modelsURL = normalizedBaseURL ? `${normalizedBaseURL}/v1/models` : ""

  async function copyBaseURL() {
    if (!normalizedBaseURL) return
    try {
      await copyText(normalizedBaseURL)
      setCopyState("copied")
    } catch {
      setCopyState("failed")
    }
    window.setTimeout(() => setCopyState(""), 2_000)
  }

  async function testAvailableModels() {
    const rawKey = apiKey.trim()
    if (!rawKey && !authenticated) return
    setTestingModels(true)
    setTestError(null)
    setTestedModels(null)
    try {
      const payload = await publicFetch<PublicGatewayModelsResponse>(
        "/v1/portal/models",
        rawKey ? { headers: { Authorization: `Bearer ${rawKey}` } } : undefined,
      )
      setTestedModels(payload.data.map((item) => item.id))
    } catch (error) {
      const apiError = error as PublicApiError
      setTestError(
        apiError.status === 401
          ? "请先验证有效的 API Key。"
          : apiError.status === 429
            ? "测试次数过多，请稍后再试。"
            : "暂时无法获取模型，请稍后重试。",
      )
    } finally {
      setTestingModels(false)
    }
  }

  const canTestModels = Boolean(apiKey.trim()) || authenticated

  return (
    <Card className="border-border bg-card">
      <CardContent className="p-5 sm:p-6">
        <div className="flex items-center gap-3">
          <span className="flex size-10 shrink-0 items-center justify-center bg-muted text-primary"><Server className="size-5" /></span>
          <h2 className="text-xl font-semibold">调用地址</h2>
        </div>

        <div className="mt-6 space-y-2">
          <p className="text-xs font-medium text-foreground">API Base URL</p>
          <div className="flex items-center gap-2 border border-border bg-muted/25 p-2">
            <code className="min-w-0 flex-1 truncate px-1 font-mono text-xs text-foreground" title={normalizedBaseURL || undefined}>
              {normalizedBaseURL || "管理员尚未设置"}
            </code>
            <Button
              type="button"
              size="sm"
              variant="outline"
              className="h-10 shrink-0"
              disabled={!normalizedBaseURL}
              onClick={() => void copyBaseURL()}
            >
              <Copy className="size-3.5" />
              {copyState === "copied" ? "已复制" : copyState === "failed" ? "复制失败" : "复制"}
            </Button>
          </div>
        </div>

        <div className="mt-6 space-y-5 border-t border-border pt-5 text-sm">
          <div className="space-y-1.5">
            <p className="font-medium text-foreground">获取模型</p>
            <code className="block break-all font-mono text-xs text-muted-foreground">
              {modelsURL ? `GET ${modelsURL}` : "请先联系管理员设置 API Base URL"}
            </code>
            <Button
              type="button"
              size="sm"
              variant="outline"
              className="mt-2 min-h-10"
              disabled={!canTestModels || testingModels}
              onClick={() => void testAvailableModels()}
              title={canTestModels ? "读取当前 API Key 可见的模型目录" : "先输入并验证 API Key"}
            >
              {testingModels ? <Loader2 className="size-3.5 animate-spin" /> : <List className="size-3.5" />}
              {testingModels ? "获取中…" : "测试获取模型"}
            </Button>
            {!canTestModels ? <p className="text-xs leading-5 text-muted-foreground">验证 API Key 后可测试当前分组的可用模型。</p> : null}
            {testError ? <p className="text-xs leading-5 text-destructive">{testError}</p> : null}
            {testedModels ? (
              <div className="border border-border bg-muted/20 p-3">
                <p className="text-xs font-medium text-foreground">返回 {testedModels.length} 个模型</p>
                {testedModels.length ? (
                  <div className="mt-2 flex max-h-36 flex-wrap gap-1.5 overflow-y-auto">
                    {testedModels.map((model) => (
                      <code key={model} className="max-w-full break-all border border-border bg-background px-1.5 py-1 font-mono text-[11px] text-foreground">
                        {model}
                      </code>
                    ))}
                  </div>
                ) : <p className="mt-1 text-xs text-muted-foreground">当前分组还没有已保存的模型目录。</p>}
              </div>
            ) : null}
          </div>
          <div className="space-y-1.5">
            <p className="font-medium text-foreground">兼容调用协议</p>
            <p className="text-sm leading-6 text-muted-foreground">
              OpenAI Chat Completions、OpenAI Responses、Anthropic Messages、Gemini GenerateContent。
            </p>
          </div>
        </div>
      </CardContent>
    </Card>
  )
}

function ClientExportCard({
  baseURL,
  apiKey,
  downloadURL,
  fallbackURL,
}: {
  baseURL: string
  apiKey: string
  downloadURL: string
  fallbackURL: string
}) {
  const [exporting, setExporting] = useState(false)
  const [exportAPIKey, setExportAPIKey] = useState(apiKey)
  const [exportMessage, setExportMessage] = useState<string | null>(null)
  const [exportError, setExportError] = useState<string | null>(null)
  const normalizedBaseURL = baseURL.trim().replace(/\/+$/, "")
  const normalizedDownloadURL = downloadURL.trim()
  const normalizedFallbackURL = fallbackURL.trim()
  const rawExportKey = (apiKey || exportAPIKey).trim()

  useEffect(() => {
    if (apiKey) setExportAPIKey(apiKey)
  }, [apiKey])

  async function exportClientProfile() {
    const rawKey = rawExportKey
    setExportMessage(null)
    setExportError(null)
    if (!rawKey) {
      setExportError("请先输入并验证 API Key；客户端配置会在本机保存该 Key。")
      return
    }
    setExporting(true)
    try {
      const { blob, filename } = await publicDownload("/v1/portal/client-config", {
        headers: { Authorization: `Bearer ${rawKey}` },
      })
      // 读取一次响应做结构校验，避免把错误页或代理提示下载成配置文件。
      const profile = JSON.parse(await blob.text()) as Partial<PublicGatewayClientConfig>
      if (
        profile.object !== "upstream_ops_client_config" ||
        !profile.base_url ||
        !profile.api_key ||
        !Array.isArray(profile.models)
      ) {
        throw new Error("配置文件格式不完整")
      }
      const downloadBlob = new Blob([JSON.stringify(profile, null, 2)], {
        type: "application/json;charset=utf-8",
      })
      const href = URL.createObjectURL(downloadBlob)
      const anchor = document.createElement("a")
      anchor.href = href
      anchor.download = filename || "upstreamops-client-profile.json"
      document.body.appendChild(anchor)
      anchor.click()
      anchor.remove()
      URL.revokeObjectURL(href)
      setExportMessage(`已导出 ${profile.models.length} 个模型的客户端配置。`)
      if (!apiKey) setExportAPIKey("")
    } catch (error) {
      const apiError = error as PublicApiError
      setExportError(
        apiError.status === 401
          ? "API Key 无效或已停用，请重新验证。"
          : apiError.status === 409
            ? "管理员尚未设置公开 Base URL 或模型列表。"
            : error instanceof Error
              ? error.message
              : "暂时无法导出客户端配置。",
      )
    } finally {
      setExporting(false)
    }
  }

  return (
    <Card className="border-border bg-card">
      <CardContent className="p-5 sm:p-6">
        <div className="flex items-start gap-3">
          <span className="flex size-10 shrink-0 items-center justify-center bg-muted text-primary">
            <Laptop className="size-5" />
          </span>
          <div className="min-w-0">
            <h2 className="text-xl font-semibold">桌面客户端</h2>
            <p className="mt-1 text-sm leading-6 text-muted-foreground">
              导出一次配置文件，在 UpstreamOps Client 中查看余额、请求次数和模型状态，再一键写入 WorkBuddy。
            </p>
          </div>
        </div>
        {!apiKey ? (
          <div className="mt-5 max-w-md space-y-2">
            <label htmlFor="client-export-api-key" className="text-xs font-medium text-foreground">
              再次输入 API Key
            </label>
            <Input
              id="client-export-api-key"
              type="password"
              value={exportAPIKey}
              autoComplete="off"
              spellCheck={false}
              placeholder="sk-..."
              onChange={(event) => setExportAPIKey(event.target.value)}
            />
          </div>
        ) : null}
        <ClientDownloadLinks downloadURL={normalizedDownloadURL} fallbackURL={normalizedFallbackURL} />
        <div className={cn("flex flex-wrap items-center gap-3", (normalizedDownloadURL || normalizedFallbackURL) ? "mt-3" : "mt-5")}>
          <Button
            type="button"
            variant="outline"
            disabled={exporting || !normalizedBaseURL || !rawExportKey}
            onClick={() => void exportClientProfile()}
            title={!normalizedBaseURL ? "管理员尚未设置公开 Base URL" : !rawExportKey ? "请输入 API Key" : "下载本地客户端导入文件"}
          >
            {exporting ? <Loader2 className="size-4 animate-spin" /> : <Download className="size-4" />}
            {exporting ? "导出中…" : "导出客户端配置"}
          </Button>
          <span className="inline-flex items-center gap-1.5 text-xs text-muted-foreground">
            <FileJson className="size-3.5" /> JSON 配置文件
          </span>
        </div>
        {exportMessage ? <p className="mt-3 text-xs leading-5 text-success">{exportMessage}</p> : null}
        {exportError ? <p className="mt-3 text-xs leading-5 text-destructive">{exportError}</p> : null}
        <p className="mt-3 text-xs leading-5 text-muted-foreground">
          配置文件包含可调用 Key，请只导入到自己的客户端，不要上传或转发。
        </p>
      </CardContent>
    </Card>
  )
}
