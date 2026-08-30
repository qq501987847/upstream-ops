"use client"

import { useMemo, useState } from "react"
import { useLocation } from "react-router-dom"
import { RefreshCw } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Separator } from "@/components/ui/separator"
import { SidebarTrigger } from "@/components/ui/sidebar"
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from "@/components/ui/tooltip"
import { cn } from "@/lib/utils"
import { useTriggerRefresh } from "@/lib/refresh-context"
import { useChannels } from "@/lib/queries"
import { relativeTime } from "@/lib/format"

const pageTitles: Record<string, string> = {
  "/": "监控面板",
  "/channels": "渠道管理",
  "/upstream-monitors": "上游状态",
  "/upstream-sync": "上游动态同步",
  "/captcha": "打码平台",
  "/notifications": "通知渠道",
  "/gateway": "请求网关",
  "/settings": "系统设置",
}

const pageEyebrows: Record<string, string> = {
  "/": "Operations overview",
  "/channels": "Upstream inventory",
  "/upstream-monitors": "Passive signal desk",
  "/upstream-sync": "Routing orchestration",
  "/groups": "Traffic topology",
  "/finance": "Cost ledger",
  "/captcha": "Verification services",
  "/notifications": "Alert delivery",
  "/gateway": "Request plane",
  "/settings": "Control room",
}

/**
 * 内容区顶部条：侧栏折叠按钮 + 上次采集时间 + 刷新。
 * 导航已迁至左侧 AppSidebar，这里只保留页面级操作。
 */
export function AppTopbar() {
  const location = useLocation()
  const refresh = useTriggerRefresh()
  const channels = useChannels()
  const [syncing, setSyncing] = useState(false)

  const pageTitle = pageTitles[location.pathname] ?? "中转上游监控"
  const pageEyebrow = pageEyebrows[location.pathname] ?? "Operations console"
  const lowBalanceCount = useMemo(
    () => (channels.data ?? []).filter((c) => (
      c.last_balance != null && c.balance_threshold > 0 && c.last_balance < c.balance_threshold
    )).length,
    [channels.data],
  )
  const failedCount = useMemo(
    () => (channels.data ?? []).filter((c) => Boolean(c.last_error)).length,
    [channels.data],
  )

  const lastCollectedAt = useMemo(() => {
    const list = channels.data ?? []
    let best: string | null = null
    let bestT = -Infinity
    for (const c of list) {
      if (!c.last_balance_at) continue
      const t = new Date(c.last_balance_at).getTime()
      if (Number.isFinite(t) && t > bestT) {
        bestT = t
        best = c.last_balance_at
      }
    }
    return best
  }, [channels.data])

  function handleRefresh() {
    setSyncing(true)
    refresh()
    setTimeout(() => setSyncing(false), 800)
  }

  return (
    <header className="ops-topbar sticky top-0 z-20 flex h-14 shrink-0 items-center gap-2 border-b px-3 backdrop-blur-md sm:h-16 sm:gap-3 sm:px-5">
      <SidebarTrigger className="-ml-1" />
      <Separator orientation="vertical" className="mr-1 hidden h-5 sm:block" />

      <div className="flex min-w-0 flex-1 items-center gap-2">
        <div className="min-w-0">
          <p className="ops-eyebrow hidden sm:block">{pageEyebrow}</p>
          <h1 className="ops-topbar-title truncate text-base font-semibold text-foreground text-balance sm:text-lg">
            {pageTitle}
          </h1>
        </div>
        {location.pathname === "/" && (failedCount > 0 || lowBalanceCount > 0) ? (
          <span className="hidden shrink-0 text-xs font-medium text-danger md:inline">
            {failedCount > 0 ? `${failedCount} 个采集失败` : ""}
            {failedCount > 0 && lowBalanceCount > 0 ? " · " : ""}
            {lowBalanceCount > 0 ? `${lowBalanceCount} 个低余额` : ""}
          </span>
        ) : null}
      </div>

      <div className="flex min-w-0 items-center justify-end gap-2 sm:gap-3">
        <span className="hidden truncate text-xs text-muted-foreground sm:inline">
          {"上次采集 "}
          <span className="font-medium tabular-nums text-foreground">
            {relativeTime(lastCollectedAt)}
          </span>
        </span>

        <Tooltip delayDuration={200}>
          <TooltipTrigger asChild>
            <Button
              variant="outline"
              size="sm"
              onClick={handleRefresh}
              disabled={syncing}
              className="h-8 gap-1.5"
              aria-label="刷新视图"
            >
              <RefreshCw className={cn("size-3.5", syncing && "animate-spin")} />
              <span className="hidden sm:inline">刷新视图</span>
            </Button>
          </TooltipTrigger>
          <TooltipContent side="bottom" className="max-w-xs text-xs">
            {location.pathname === "/upstream-monitors" ? (
              <>
                <p>{"重新读取各上游已经采集的渠道状态。"}</p>
                <p className="mt-1 text-muted-foreground">
                  {"不会向模型接口发起探活请求。"}
                </p>
              </>
            ) : (
              <>
                <p>{"重新拉取本地已采集的最新快照。"}</p>
                <p className="mt-1 text-muted-foreground">
                  {'提示：实际采集由后台定时任务执行，如需立即采集请到具体渠道点 "同步"。'}
                </p>
              </>
            )}
          </TooltipContent>
        </Tooltip>
      </div>
    </header>
  )
}
