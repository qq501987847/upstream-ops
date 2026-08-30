"use client"

import { useEffect, useMemo, useRef, useState } from "react"
import { Link } from "react-router-dom"
import { toast } from "sonner"
import {
  CheckCircle2,
  ChevronDown,
  CreditCard,
  ExternalLink,
  KeyRound,
  Loader2,
  LogIn,
  MoreHorizontal,
  Pause,
  Pencil,
  Play,
  Plus,
  RefreshCw,
  Search,
  Tags,
  Trash2,
  Gift,
  ChevronsLeft,
  ChevronsRight,
  XCircle,
} from "lucide-react"
import { Card } from "@/components/ui/card"
import { Button } from "@/components/ui/button"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from "@/components/ui/tooltip"
import { Input } from "@/components/ui/input"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { TableStateRow } from "@/components/table-state-row"
import { SortableHead, type SortDir } from "@/components/sortable-head"
import { ChannelTypeBadge } from "@/components/channel-type-badge"
import { useConfirm } from "@/components/ui/confirm-dialog"
import { useChannels, useChannelsPage, useChannelRatesMap } from "@/lib/queries"
import { apiFetch } from "@/lib/api"
import { useTriggerRefresh } from "@/lib/refresh-context"
import { channelTypeLabel, decimal, formatRatio, money, ratioTone, relativeTime } from "@/lib/format"
import { cn } from "@/lib/utils"
import { syncAllChannelsStream, syncChannelStream, testLoginStream, type ProgressEvent } from "@/lib/sync-stream"
import type { Channel, ChannelRedeemResult, RateSnapshot } from "@/lib/api-types"
import { ChannelFormDialog } from "@/components/monitor/channel-form-dialog"
import { ChannelRedeemDialog } from "@/components/monitor/channel-redeem-dialog"
import { ChannelRechargeDialog } from "@/components/monitor/channel-recharge-dialog"
import { ChannelAPIKeysDialog } from "@/components/monitor/channel-api-keys-dialog"
import {
  ChannelSubscriptionUsageMetricTiles,
} from "@/components/monitor/channel-subscription-usage-dialog"

type Status = "healthy" | "low" | "failed" | "idle"
type ChannelPageSize = 9 | 18 | 36 | 72 | 81 | "all"
type ChannelStatusFilter = "all" | Status | "paused"
// 表格模式的可排序列：渠道名 / 余额 / 今日消费 / 最近同步。
type ChannelTableSortKey = "name" | "balance" | "today_cost" | "updated"

const channelPageSizeOptions: ChannelPageSize[] = [9, 18, 36, 72, 81, "all"]

function pageNumbers(currentPage: number, totalPages: number) {
  const first = Math.max(1, currentPage - 3)
  const last = Math.min(totalPages, currentPage + 3)
  return Array.from({ length: last - first + 1 }, (_, i) => first + i)
}

function statusOf(c: Channel): Status {
  if (c.last_error) return "failed"
  if (c.last_balance == null) return "idle"
  if (c.balance_threshold > 0 && c.last_balance < c.balance_threshold) return "low"
  return "healthy"
}

const statusMap: Record<Status, { label: string; cls: string }> = {
  healthy: { label: "健康", cls: "text-success bg-success/10" },
  low: { label: "低余额", cls: "text-warning bg-warning/10" },
  failed: { label: "采集失败", cls: "text-danger bg-danger/10" },
  idle: { label: "尚未采集", cls: "text-muted-foreground bg-muted/40" },
}

function statusLabel(c: Channel, status: Status): string {
  if (status !== "failed") return statusMap[status].label
  const error = c.last_error?.toLowerCase() ?? ""
  if (/turnstile|cloudflare|just a moment|captcha|验证码|打码|403/.test(error)) return "验证失败"
  if (/unauthorized|forbidden|access[_ -]?token|refresh[_ -]?token|\b401\b|登录|鉴权/.test(error)) return "登录失效"
  if (/rate|ratio|倍率|分组/.test(error)) return "倍率失败"
  if (/balance|余额|消费/.test(error)) return "余额失败"
  return statusMap.failed.label
}

function StatTile({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="flex h-16 min-w-0 flex-col justify-between rounded-md border border-border bg-muted/20 px-2.5 py-2">
      <span className="text-[10px] leading-none text-muted-foreground">{label}</span>
      <div className="min-w-0 overflow-hidden text-[13px] font-semibold leading-tight text-foreground">
        {typeof children === "string" ? <span className="block truncate">{children}</span> : children}
      </div>
    </div>
  )
}

function rechargeMultiplierTip(c: Channel) {
  const mode = c.recharge_multiplier_mode === "multiply" ? "余额 × 倍率" : "余额 / 倍率"
  if (c.recharge_multiplier != null && c.recharge_multiplier > 0) {
    return `充值倍率：${decimal(c.recharge_multiplier, 4)}（${mode}）`
  }
  return `充值倍率：跟随上游（${mode}）`
}

/**
 * InlineRates 在渠道卡片内部展示当前所有分组倍率，默认 2 行折叠 + 展开按钮。
 * 倍率数据由父级 useChannelRatesMap 一次批量拉取后传入，不再逐卡请求。
 * rates 为 undefined 表示批量请求尚未返回。
 */
function InlineRates({ rates: ratesInput }: { rates: RateSnapshot[] | undefined }) {
  const rates = [...(ratesInput ?? [])].sort((a, b) => a.ratio - b.ratio)
  const [expanded, setExpanded] = useState(false)
  const [hasOverflow, setHasOverflow] = useState(false)
  const chipBoxRef = useRef<HTMLDivElement>(null)

  // 监听 chip 容器尺寸变化，决定是否要显示"展开"按钮。
  // 收起状态下 scrollHeight > clientHeight 表示有内容被裁剪。
  useEffect(() => {
    const el = chipBoxRef.current
    if (!el) return
    const check = () => {
      if (expanded) return
      setHasOverflow(el.scrollHeight > el.clientHeight + 1)
    }
    check()
    const ro = new ResizeObserver(check)
    ro.observe(el)
    return () => ro.disconnect()
  }, [rates.length, expanded])

  if (rates.length === 0) return null

  const showToggle = hasOverflow || expanded

  return (
    <div className="mt-3 border-t border-border pt-2.5">
      <div className="mb-1.5 flex items-center justify-between">
        <p className="text-[11px] text-muted-foreground">
          {rates.length} 个分组
        </p>
        {showToggle ? (
          <button
            type="button"
            onClick={() => setExpanded((v) => !v)}
            className="inline-flex items-center gap-0.5 text-[11px] text-muted-foreground hover:text-foreground"
          >
            {expanded ? "收起" : "展开"}
            <ChevronDown
              className={cn(
                "size-3 transition-transform duration-200",
                expanded && "rotate-180",
              )}
            />
          </button>
        ) : null}
      </div>

      <div className="relative min-h-16">
        <div
          ref={chipBoxRef}
          className={cn(
            "flex flex-wrap gap-1 overflow-hidden transition-[max-height] duration-300 ease-out",
            // 收起：max-h-12 (~48px) 约 2 行；展开：足够大的上限，留点缓冲让 transition 不立即消失。
            expanded ? "max-h-150" : "max-h-12",
          )}
        >
          {rates.map((r) => (
            <Tooltip key={r.id} delayDuration={150}>
              <TooltipTrigger asChild>
                <span
                  className={cn(
                    "inline-flex cursor-default items-center gap-1 rounded px-1.5 py-0.5 text-[11px] ring-1 ring-inset transition-colors hover:bg-muted/60",
                    ratioTone(r.ratio),
                  )}
                >
                  <span className="font-medium">{r.model_name}</span>
                  <span className="rounded bg-primary/10 px-1 font-semibold tabular-nums text-primary ring-1 ring-inset ring-primary/15">
                    {formatRatio(r.ratio)}
                  </span>
                </span>
              </TooltipTrigger>
              <TooltipContent side="top" className="max-w-xs text-xs">
                <p className="font-medium">{r.model_name}</p>
                {r.description ? (
                  <p className="mt-0.5 text-muted-foreground">{r.description}</p>
                ) : (
                  <p className="mt-0.5 italic text-muted-foreground">{"(无描述)"}</p>
                )}
                <p className="mt-0.5 text-muted-foreground">
                  {"最近更新："}
                  {relativeTime(r.last_seen_at)}
                </p>
              </TooltipContent>
            </Tooltip>
          ))}
        </div>
        {/* 折叠时底部淡出，提示还有更多内容 */}
        {!expanded && hasOverflow ? (
          <div className="pointer-events-none absolute inset-x-0 bottom-0 h-4 bg-linear-to-t from-background to-transparent" />
        ) : null}
      </div>
    </div>
  )
}

/**
 * GroupsCell 在表格行内展示渠道分组：前 2 个芯片 + 超出折叠为 +N，悬浮可看全部分组与倍率。
 * 数据同样来自父级批量拉取；undefined 表示还没拿到。
 */
function GroupsCell({ rates: ratesInput }: { rates: RateSnapshot[] | undefined }) {
  const rates = [...(ratesInput ?? [])].sort((a, b) => a.ratio - b.ratio)

  if (!ratesInput) {
    return <span className="text-[10px] text-muted-foreground">{"…"}</span>
  }
  if (rates.length === 0) {
    return <span className="text-[10px] text-muted-foreground">{"—"}</span>
  }

  const visible = rates.slice(0, 2)
  const rest = rates.length - visible.length

  return (
    <Tooltip delayDuration={150}>
      <TooltipTrigger asChild>
        <div className="flex max-w-56 cursor-default flex-wrap items-center gap-1">
          {visible.map((r) => (
            <span
              key={r.id}
              className={cn(
                "inline-flex max-w-32 items-center gap-1 rounded px-1.5 py-0.5 text-[10px] ring-1 ring-inset",
                ratioTone(r.ratio),
              )}
            >
              <span className="truncate font-medium">{r.model_name}</span>
              <span className="shrink-0 tabular-nums">{formatRatio(r.ratio)}</span>
            </span>
          ))}
          {rest > 0 ? (
            <span className="inline-flex items-center rounded bg-muted px-1.5 py-0.5 text-[10px] text-muted-foreground ring-1 ring-inset ring-border">
              +{rest}
            </span>
          ) : null}
        </div>
      </TooltipTrigger>
      <TooltipContent side="top" className="max-w-xs text-xs">
        <p className="mb-1 font-medium">{rates.length} 个分组</p>
        <div className="space-y-0.5">
          {rates.map((r) => (
            <div key={r.id} className="flex items-center justify-between gap-4">
              <span className="truncate">{r.model_name}</span>
              <span className="shrink-0 tabular-nums">{formatRatio(r.ratio)}</span>
            </div>
          ))}
        </div>
      </TooltipContent>
    </Tooltip>
  )
}

interface ChannelSyncState {
  running: boolean
  events: ProgressEvent[]
  latest: ProgressEvent | null
  finalOk: boolean | null
  fading: boolean
}

function emptySyncState(): ChannelSyncState {
  return { running: false, events: [], latest: null, finalOk: null, fading: false }
}

interface BulkSyncState {
  running: boolean
  completed: number
  total: number
}

const stageLabel: Record<ProgressEvent["stage"], string> = {
  captcha: "打码",
  session: "会话",
  login: "登录",
  balance: "余额",
  cost: "消费",
  subscription: "订阅",
  rates: "倍率",
  done: "完成",
  error: "失败",
}

const stageOrder: Record<ProgressEvent["stage"], number> = {
  captcha: 1,
  session: 2,
  login: 3,
  balance: 4,
  cost: 5,
  subscription: 6,
  rates: 7,
  done: 9,
  error: 9,
}

/** 按 stage 去重，每个 stage 只留最后一条事件（"在做中→完成"会被覆盖成完成态）。 */
function deriveSteps(events: ProgressEvent[]): ProgressEvent[] {
  const byStage = new Map<ProgressEvent["stage"], ProgressEvent>()
  for (const ev of events) byStage.set(ev.stage, ev)
  return [...byStage.values()].sort((a, b) => stageOrder[a.stage] - stageOrder[b.stage])
}

function SyncProgressStrip({ state }: { state: ChannelSyncState }) {
  if (!state.running && state.latest == null) return null
  const steps = deriveSteps(state.events)

  return (
    <div
      className={cn(
        "mt-3 rounded-none border border-border bg-muted/30 px-3 py-2.5",
        // 入场：上方滑入 + 淡入
        "animate-in fade-in slide-in-from-top-1 duration-300",
        // 出场：和 scheduleHide 里的 500ms 对齐
        "transition-[opacity,transform] duration-500 ease-out",
        state.fading ? "-translate-y-0.5 opacity-0" : "opacity-100",
      )}
    >
      {steps.length === 0 ? (
        <div className="flex items-center gap-2 text-xs">
          <Loader2 className="size-3.5 shrink-0 animate-spin text-muted-foreground" />
          <span className="text-foreground/80">{"准备中…"}</span>
        </div>
      ) : (
        <ul className="space-y-1.5">
          {steps.map((ev) => {
            // 终止态：stage=done 或 error；显式 ok=true / false 也算
            const failed = ev.stage === "error" || ev.ok === false
            const succeeded = ev.stage === "done" || ev.ok === true
            const running = !failed && !succeeded
            const Icon = running ? Loader2 : failed ? XCircle : CheckCircle2
            const tone = running ? "text-muted-foreground" : failed ? "text-danger" : "text-success"
            return (
              <li
                key={ev.stage}
                className="flex items-start gap-2 text-xs animate-in fade-in duration-200"
              >
                <Icon
                  className={cn("size-3.5 shrink-0", tone, running && "animate-spin")}
                />
                <span className="w-9 shrink-0 text-[11px] text-muted-foreground">
                  {stageLabel[ev.stage]}
                </span>
                <div className="min-w-0 flex-1 overflow-x-auto">
                  <span
                    className={cn(
                      "block whitespace-pre-wrap",
                      failed ? "text-danger" : running ? "text-foreground/80" : "text-foreground",
                    )}
                  >
                    {ev.message}
                  </span>
                </div>
              </li>
            )
          })}
        </ul>
      )}
    </div>
  )
}

export function ChannelCards({ variant = "cards" }: { variant?: "cards" | "table" }) {
  const { data: channels, loading: channelsLoading, error: channelsError } = useChannels()
  const [page, setPage] = useState(1)
  const [pageSize, setPageSize] = useState<ChannelPageSize>(9)
  const pageQuery = useChannelsPage(
    page,
    pageSize === "all" ? -1 : pageSize,
    variant === "cards",
  )
  const refresh = useTriggerRefresh()
  const { confirm, dialog: confirmDialog } = useConfirm()
  const [editing, setEditing] = useState<Channel | null>(null)
  const [creating, setCreating] = useState(false)
  const [redeeming, setRedeeming] = useState<Channel | null>(null)
  const [recharging, setRecharging] = useState<Channel | null>(null)
  const [apiKeyChannel, setAPIKeyChannel] = useState<Channel | null>(null)
  const [busyAction, setBusyAction] = useState<string | null>(null)
  const [tableQuery, setTableQuery] = useState("")
  const [tableType, setTableType] = useState<"all" | Channel["type"]>("all")
  const [tableStatus, setTableStatus] = useState<ChannelStatusFilter>("all")
  const [tableSortKey, setTableSortKey] = useState<ChannelTableSortKey>("name")
  const [tableSortDir, setTableSortDir] = useState<SortDir>("asc")
  // 每个渠道当前 sync 进度（最新一条事件） + 历史事件
  const [syncState, setSyncState] = useState<Record<number, ChannelSyncState>>({})
  const [bulkSync, setBulkSync] = useState<BulkSyncState>({ running: false, completed: 0, total: 0 })
  const anySyncRunning = bulkSync.running || Object.values(syncState).some((s) => s.running)
  const channelPage = pageQuery.data
  const visibleChannels = channelPage?.items ?? []
  const totalChannels = channelPage?.total ?? 0
  // 一次批量拉当前可见渠道的倍率：卡片模式拉当前页，表格模式拉全量（表格行都可见）
  const ratesMap = useChannelRatesMap(
    (variant === "cards" ? visibleChannels : channels ?? []).map((c) => c.id),
  )
  const pageSizeAll = pageSize === "all"
  const totalPages = pageSizeAll ? 1 : (channelPage?.pages ?? 1)
  const currentPage = pageSizeAll ? 1 : Math.min(page, totalPages)
  const effectivePageSize = pageSizeAll ? Math.max(totalChannels, 1) : pageSize
  const rangeStart = totalChannels === 0 ? 0 : (currentPage - 1) * effectivePageSize + 1
  const rangeEnd = Math.min((currentPage - 1) * effectivePageSize + visibleChannels.length, totalChannels)
  const pagerNumbers = pageNumbers(currentPage, totalPages)
  const tableChannels = useMemo(() => {
    const query = tableQuery.trim().toLowerCase()
    // 数值列（余额/今日消费）统一让空值排在最后，与排序方向无关。
    const byNumber = (a: number | null | undefined, b: number | null | undefined) => {
      if (a == null && b == null) return 0
      if (a == null) return 1
      if (b == null) return -1
      const diff = a - b
      return tableSortDir === "asc" ? diff : -diff
    }
    return [...(channels ?? [])]
      .filter((channel) => {
        if (tableType !== "all" && channel.type !== tableType) return false
        if (tableStatus === "paused" && channel.monitor_enabled) return false
        if (
          tableStatus !== "all" &&
          tableStatus !== "paused" &&
          (!channel.monitor_enabled || statusOf(channel) !== tableStatus)
        ) {
          return false
        }
        if (!query) return true
        // 搜索同时覆盖该渠道的分组名（批量倍率数据未返回时视为无分组）。
        const groupNames = (ratesMap.data?.[String(channel.id)] ?? []).map((r) => r.model_name)
        return [channel.name, channel.site_url, channel.username, channelTypeLabel(channel.type), ...groupNames]
          .some((value) => value.toLowerCase().includes(query))
      })
      .sort((a, b) => {
        switch (tableSortKey) {
          case "balance":
            return byNumber(a.last_balance, b.last_balance)
          case "today_cost":
            return byNumber(a.today_cost, b.today_cost)
          case "updated": {
            const diff = new Date(a.last_balance_at ?? a.updated_at).getTime()
              - new Date(b.last_balance_at ?? b.updated_at).getTime()
            return tableSortDir === "asc" ? diff : -diff
          }
          default: {
            const diff = a.name.localeCompare(b.name, "zh-CN")
            return tableSortDir === "asc" ? diff : -diff
          }
        }
      })
  }, [channels, ratesMap.data, tableQuery, tableSortDir, tableSortKey, tableStatus, tableType])

  function toggleTableSort(key: ChannelTableSortKey) {
    // 再次点击当前列翻转方向；切换到新列时渠道名默认升序，数值/时间列默认降序（大额、最新在前）。
    if (tableSortKey === key) {
      setTableSortDir((dir) => (dir === "asc" ? "desc" : "asc"))
    } else {
      setTableSortKey(key)
      setTableSortDir(key === "name" ? "asc" : "desc")
    }
  }

  // 成功后自动消失需要的两段定时器：先 5s 显示，再 500ms 过渡（与 strip 的 transition-opacity duration-500 对齐）。
  const hideTimers = useRef<Map<number, ReturnType<typeof setTimeout>>>(new Map())

  useEffect(() => {
    const timers = hideTimers.current
    return () => {
      timers.forEach((t) => clearTimeout(t))
      timers.clear()
    }
  }, [])

  useEffect(() => {
    setPage((prev) => Math.min(prev, totalPages))
  }, [totalPages])

  function clearHideTimer(id: number) {
    const t = hideTimers.current.get(id)
    if (t != null) {
      clearTimeout(t)
      hideTimers.current.delete(id)
    }
  }

  function scheduleHide(id: number) {
    clearHideTimer(id)
    const t1 = setTimeout(() => {
      patchSync(id, (prev) => ({ ...prev, fading: true }))
      const t2 = setTimeout(() => {
        setSyncState((s) => {
          const { [id]: _gone, ...rest } = s
          void _gone
          return rest
        })
        hideTimers.current.delete(id)
      }, 500)
      hideTimers.current.set(id, t2)
    }, 5000)
    hideTimers.current.set(id, t1)
  }

  function patchSync(id: number, fn: (prev: ChannelSyncState) => ChannelSyncState) {
    setSyncState((s) => ({ ...s, [id]: fn(s[id] ?? emptySyncState()) }))
  }

  async function startStream(channel: Channel, action: "sync" | "test-login") {
    clearHideTimer(channel.id)
    patchSync(channel.id, () => ({
      running: true,
      events: [],
      latest: null,
      finalOk: null,
      fading: false,
    }))
    let sawError = false
    const stream = action === "sync" ? syncChannelStream : testLoginStream
    try {
      await stream(channel.id, {
        onEvent: (ev) => {
          if (ev.stage === "error" || ev.ok === false) sawError = true
          patchSync(channel.id, (prev) => ({
            ...prev,
            events: [...prev.events, ev],
            latest: ev,
          }))
        },
      })
      const ok = !sawError
      patchSync(channel.id, (prev) => ({
        ...prev,
        running: false,
        finalOk: ok,
      }))
      if (ok) scheduleHide(channel.id)
    } catch (e) {
      const err = e as Error
      const failureLabel = action === "sync" ? "同步失败" : "测试登录失败"
      patchSync(channel.id, (prev) => ({
        ...prev,
        running: false,
        finalOk: false,
        latest: {
          stage: "error",
          message: err.message || failureLabel,
          time: new Date().toISOString(),
        },
      }))
      // 失败保留，不调度自动隐藏
    } finally {
      refresh()
    }
  }

  async function startBulkSync() {
    const list = channels ?? []
    if (list.length === 0) return

    for (const channel of list) {
      clearHideTimer(channel.id)
      patchSync(channel.id, () => ({
        running: true,
        events: [],
        latest: null,
        finalOk: null,
        fading: false,
      }))
    }

    setBulkSync({ running: true, completed: 0, total: list.length })
    try {
      await syncAllChannelsStream({
        onEvent: (ev) => {
          if (ev.channel_id != null) {
            patchSync(ev.channel_id, (prev) => ({
              ...prev,
              events: [...prev.events, ev],
              latest: ev,
              running: ev.stage !== "done" && ev.stage !== "error",
              finalOk: ev.stage === "done" ? true : ev.stage === "error" ? false : prev.finalOk,
              fading: false,
            }))
            if (ev.stage === "done") {
              scheduleHide(ev.channel_id)
            }
          }

          if (ev.index != null && ev.total != null) {
            setBulkSync((prev) => ({
              ...prev,
              completed: Math.max(prev.completed, ev.index ?? prev.completed),
              total: ev.total ?? prev.total,
            }))
          }

          if (ev.channel_id == null && (ev.stage === "done" || ev.stage === "error")) {
            if (ev.stage === "done") {
              toast.success(ev.message)
            } else {
              toast.error(ev.message)
            }
          }
        },
      })
    } catch (e) {
      const err = e as Error
      toast.error(err.message || "批量同步失败")
    } finally {
      setSyncState((s) => {
        const next: Record<number, ChannelSyncState> = {}
        for (const [id, state] of Object.entries(s)) {
          next[Number(id)] = { ...state, running: false }
        }
        return next
      })
      setBulkSync((prev) => ({ ...prev, running: false }))
      refresh()
    }
  }

  async function withBusy(key: string, fn: () => Promise<unknown>) {
    setBusyAction(key)
    try {
      await fn()
      refresh()
    } catch (e) {
      const err = e as Error
      toast.error(err.message || "操作失败")
    } finally {
      setBusyAction(null)
    }
  }

  function renderRedeemSummary(result: ChannelRedeemResult) {
    if (result.type === "subscription") {
      const group = result.group_name ? ` · ${result.group_name}` : ""
      const days = result.validity_days ? ` · ${result.validity_days} 天` : ""
      return `${result.message || "兑换成功"}${group}${days}`
    }
    if (result.type === "concurrency") {
      const extra = result.new_concurrency != null ? ` · 当前并发 ${result.new_concurrency}` : ""
      return `${result.message || "兑换成功"}${extra}`
    }
    const extra = result.new_balance != null ? ` · 当前余额 ${money(result.new_balance)}` : ""
    return `${result.message || "兑换成功"}${extra}`
  }

  return (
    <section>
      <div className="mb-3 flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
        {variant === "cards" ? (
          <div className="flex items-baseline gap-3">
            <h2 className="text-base font-semibold text-foreground">{"渠道"}</h2>
            <p className="text-xs text-muted-foreground">{"实时健康、余额与同步状态"}</p>
          </div>
        ) : (
          <span className="text-xs text-muted-foreground tabular-nums">
            显示 {tableChannels.length} / {channels?.length ?? 0} 个渠道
          </span>
        )}
        <div className="flex flex-wrap items-center gap-2 sm:gap-3">
          {variant === "cards" ? (
            <span className="text-xs text-muted-foreground">
              {totalChannels}{" 个渠道"}
            </span>
          ) : null}
          <Button
            variant="outline"
            size="sm"
            className="gap-1.5 text-xs"
            disabled={anySyncRunning}
            onClick={() => void startBulkSync()}
          >
            <RefreshCw className={cn("size-3.5", bulkSync.running && "animate-spin")} />
            {bulkSync.running ? `同步中 ${bulkSync.completed}/${bulkSync.total}` : "同步"}
          </Button>
          <Button
            variant="outline"
            size="sm"
            className="gap-1.5 text-xs"
            asChild
          >
            <Link to="/groups">
              <Tags className="size-3.5" />
              {"分组"}
            </Link>
          </Button>
          <Button
            size="sm"
            className="gap-1.5 text-xs"
            onClick={() => {
              setEditing(null)
              setCreating(true)
            }}
          >
            <Plus className="size-3.5" />
            {"新增"}
          </Button>
        </div>
      </div>

      {variant === "table" ? (
        <div className="mb-3 grid gap-2 sm:grid-cols-[minmax(0,1fr)_10rem_10rem]">
          <div className="relative min-w-0">
            <Search className="pointer-events-none absolute left-2.5 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" />
            <Input
              value={tableQuery}
              onChange={(event) => setTableQuery(event.target.value)}
              placeholder="搜索渠道名称、地址、账号或分组"
              className="h-9 pl-8 text-xs"
            />
          </div>
          <Select
            value={tableType}
            onValueChange={(value) => setTableType(value as "all" | Channel["type"])}
          >
            <SelectTrigger className="h-9 w-full text-xs">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="all">全部类型</SelectItem>
              <SelectItem value="newapi">NewAPI</SelectItem>
              <SelectItem value="sub2api">Sub2API</SelectItem>
            </SelectContent>
          </Select>
          <Select
            value={tableStatus}
            onValueChange={(value) => setTableStatus(value as ChannelStatusFilter)}
          >
            <SelectTrigger className="h-9 w-full text-xs">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="all">全部状态</SelectItem>
              <SelectItem value="healthy">健康</SelectItem>
              <SelectItem value="low">低余额</SelectItem>
              <SelectItem value="failed">采集失败</SelectItem>
              <SelectItem value="idle">尚未采集</SelectItem>
              <SelectItem value="paused">已暂停</SelectItem>
            </SelectContent>
          </Select>
        </div>
      ) : null}

      {variant === "table" && channelsLoading && !channels ? (
        <p className="rounded-lg border border-dashed border-border px-4 py-8 text-center text-sm text-muted-foreground">
          {"加载中…"}
        </p>
      ) : variant === "table" && channelsError && !channels ? (
        <p className="rounded-lg border border-danger/30 bg-danger/5 px-4 py-8 text-center text-sm text-danger">
          {channelsError}
        </p>
      ) : variant === "table" ? (
        <div className="overflow-x-auto rounded-lg border border-border bg-background">
          <Table className="min-w-[880px] text-xs xl:min-w-[1060px]">
            <TableHeader>
              <TableRow>
                <SortableHead label="渠道" sortKey="name" activeKey={tableSortKey} dir={tableSortDir} onSort={toggleTableSort} className="h-10" />
                <TableHead className="h-10">类型</TableHead>
                <TableHead className="h-10">分组</TableHead>
                <TableHead className="hidden h-10 xl:table-cell">站点地址</TableHead>
                <SortableHead label="余额" sortKey="balance" activeKey={tableSortKey} dir={tableSortDir} onSort={toggleTableSort} className="h-10 text-right [&>button]:justify-end" />
                <SortableHead label="今日 / 累计消费" sortKey="today_cost" activeKey={tableSortKey} dir={tableSortDir} onSort={toggleTableSort} className="h-10 text-right [&>button]:justify-end" />
                <TableHead className="h-10">状态</TableHead>
                <SortableHead label="最近同步" sortKey="updated" activeKey={tableSortKey} dir={tableSortDir} onSort={toggleTableSort} className="h-10 text-right [&>button]:justify-end" />
                <TableHead className="sticky right-0 z-10 h-10 bg-background text-right shadow-[-8px_0_12px_-12px_rgba(0,0,0,0.35)]">
                  操作
                </TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {tableChannels.length === 0 ? (
                <TableStateRow colSpan={9} variant="empty">
                  {(channels?.length ?? 0) === 0 ? "还没有任何渠道。" : "没有匹配的渠道。"}
                </TableStateRow>
              ) : (
                tableChannels.map((channel) => {
                  const status = statusOf(channel)
                  const meta = statusMap[status]
                  const syncing = syncState[channel.id]?.running
                  return (
                    <TableRow key={channel.id} className="h-14">
                      <TableCell>
                        <div className="max-w-48">
                          <p className="truncate font-medium text-foreground">{channel.name}</p>
                          <p className="truncate text-[11px] text-muted-foreground">{channel.username || "未配置账号"}</p>
                          {syncState[channel.id]?.latest ? (
                            <p className={cn("mt-0.5 truncate text-[10px]", syncState[channel.id]?.finalOk === false ? "text-danger" : "text-muted-foreground")}>
                              {syncState[channel.id]?.latest?.message}
                            </p>
                          ) : null}
                        </div>
                      </TableCell>
                      <TableCell>
                        <ChannelTypeBadge type={channel.type} />
                      </TableCell>
                      <TableCell>
                        <GroupsCell rates={ratesMap.data?.[String(channel.id)]} />
                      </TableCell>
                      <TableCell className="hidden xl:table-cell">
                        <a
                          href={channel.site_url}
                          target="_blank"
                          rel="noopener noreferrer"
                          className="inline-flex max-w-56 items-center gap-1 text-muted-foreground hover:text-foreground"
                        >
                          <span className="truncate">{channel.site_url}</span>
                          <ExternalLink className="size-3 shrink-0" />
                        </a>
                      </TableCell>
                      <TableCell className="text-right font-medium tabular-nums">
                        {money(channel.last_balance)}
                      </TableCell>
                      <TableCell className="text-right tabular-nums">
                        <span className="font-medium text-foreground">{money(channel.today_cost)}</span>
                        <span className="mx-1 text-muted-foreground">/</span>
                        <span className="text-muted-foreground">{money(channel.total_cost)}</span>
                      </TableCell>
                      <TableCell>
                        <div className="space-y-1">
                          <span className={cn(
                            "inline-flex rounded-full px-2 py-0.5 text-[10px] font-medium ring-1 ring-inset",
                            channel.monitor_enabled ? meta.cls : "bg-warning/10 text-warning ring-warning/20",
                          )}>
                            {channel.monitor_enabled ? statusLabel(channel, status) : "已暂停"}
                          </span>
                          {channel.last_error ? (
                            <p className="max-w-40 truncate text-[10px] text-danger" title={channel.last_error}>
                              {channel.last_error}
                            </p>
                          ) : null}
                        </div>
                      </TableCell>
                      <TableCell className="text-right text-muted-foreground tabular-nums">
                        {relativeTime(channel.last_balance_at ?? channel.updated_at)}
                      </TableCell>
                      <TableCell className="sticky right-0 z-10 bg-background shadow-[-8px_0_12px_-12px_rgba(0,0,0,0.35)]">
                        <div className="flex justify-end gap-1">
                          <Tooltip delayDuration={150}>
                            <TooltipTrigger asChild>
                              <Button
                                variant="ghost"
                                size="icon"
                                className="size-10"
                                disabled={!!syncing || anySyncRunning}
                                onClick={() => startStream(channel, "sync")}
                                aria-label={`同步 ${channel.name}`}
                              >
                                <RefreshCw className={cn("size-4", syncing && "animate-spin")} />
                              </Button>
                            </TooltipTrigger>
                            <TooltipContent>同步渠道</TooltipContent>
                          </Tooltip>
                          <DropdownMenu>
                            <DropdownMenuTrigger asChild>
                              <Button variant="ghost" size="icon" className="size-10" aria-label={`${channel.name} 操作`}>
                                <MoreHorizontal className="size-4" />
                              </Button>
                            </DropdownMenuTrigger>
                            <DropdownMenuContent align="end" className="w-44">
                              <DropdownMenuItem disabled={!!syncing || anySyncRunning} onSelect={() => startStream(channel, "test-login")}>
                                <LogIn className="size-3.5" />测试登录
                              </DropdownMenuItem>
                              <DropdownMenuItem onSelect={() => setRecharging(channel)}>
                                <CreditCard className="size-3.5" />充值
                              </DropdownMenuItem>
                              <DropdownMenuItem onSelect={() => setRedeeming(channel)}>
                                <Gift className="size-3.5" />兑换
                              </DropdownMenuItem>
                              <DropdownMenuItem onSelect={() => setAPIKeyChannel(channel)}>
                                <KeyRound className="size-3.5" />密钥
                              </DropdownMenuItem>
                              <DropdownMenuItem onSelect={() => { setEditing(channel); setCreating(true) }}>
                                <Pencil className="size-3.5" />编辑
                              </DropdownMenuItem>
                              <DropdownMenuSeparator />
                              <DropdownMenuItem
                                disabled={busyAction === `toggle-${channel.id}`}
                                onSelect={() => void withBusy(`toggle-${channel.id}`, () =>
                                  apiFetch(`/channels/${channel.id}/${channel.monitor_enabled ? "disable" : "enable"}`, { method: "POST" }),
                                )}
                              >
                                {channel.monitor_enabled ? <Pause className="size-3.5" /> : <Play className="size-3.5" />}
                                {channel.monitor_enabled ? "暂停监控" : "恢复监控"}
                              </DropdownMenuItem>
                              <DropdownMenuItem
                                disabled={busyAction === `clear-login-${channel.id}`}
                                onSelect={async (event) => {
                                  event.preventDefault()
                                  const ok = await confirm({
                                    title: `清空 ${channel.name} 的登录信息？`,
                                    description: "将清空缓存会话和已保存的 Token；账号密码本身不会删除。",
                                    confirmLabel: "清空",
                                    destructive: true,
                                  })
                                  if (!ok) return
                                  void withBusy(`clear-login-${channel.id}`, async () => {
                                    await apiFetch(`/channels/${channel.id}/clear-login-info`, { method: "POST" })
                                    toast.success("已清空登录信息")
                                  })
                                }}
                              >
                                <XCircle className="size-3.5" />清空登录信息
                              </DropdownMenuItem>
                              <DropdownMenuSeparator />
                              <DropdownMenuItem
                                variant="destructive"
                                disabled={busyAction === `delete-${channel.id}`}
                                onSelect={async (event) => {
                                  event.preventDefault()
                                  const ok = await confirm({
                                    title: `删除渠道 ${channel.name}？`,
                                    description: "删除后余额历史、倍率快照与登录凭据都将一并清除，且无法恢复。",
                                    confirmLabel: "删除",
                                    destructive: true,
                                  })
                                  if (!ok) return
                                  void withBusy(`delete-${channel.id}`, () =>
                                    apiFetch(`/channels/${channel.id}`, { method: "DELETE" }),
                                  )
                                }}
                              >
                                <Trash2 className="size-3.5" />删除
                              </DropdownMenuItem>
                            </DropdownMenuContent>
                          </DropdownMenu>
                        </div>
                      </TableCell>
                    </TableRow>
                  )
                })
              )}
            </TableBody>
          </Table>
        </div>
      ) : pageQuery.loading && !channelPage ? (
        <p className="rounded-lg border border-dashed border-border px-4 py-8 text-center text-sm text-muted-foreground">
          {"加载中…"}
        </p>
      ) : totalChannels === 0 ? (
        <div className="rounded-lg border border-dashed border-border px-4 py-10 text-center">
          <p className="text-sm text-muted-foreground">{"还没有任何渠道。"}</p>
          <Button
            size="sm"
            className="mt-3 gap-1.5"
            onClick={() => {
              setEditing(null)
              setCreating(true)
            }}
          >
            <Plus className="size-3.5" />
            {"添加第一个渠道"}
          </Button>
        </div>
      ) : (
        <>
          <div className="grid grid-cols-1 items-start gap-3 sm:grid-cols-2 lg:grid-cols-3 xl:grid-cols-3">
            {visibleChannels.map((c) => {
              const status = statusOf(c)
              const meta = statusMap[status]
              return (
                <Card key={c.id} className="flex flex-col gap-0 border border-border p-3 shadow-none sm:p-4">
                  <div className="flex items-start justify-between gap-3">
                    <div className="flex min-w-0 flex-wrap items-center gap-2">
                      <span className="truncate text-sm font-semibold text-foreground">{c.name}</span>
                      <ChannelTypeBadge type={c.type} />
                      {!c.monitor_enabled ? (
                        <span className="inline-flex items-center rounded bg-warning/10 px-1.5 py-0.5 text-[10px] font-medium text-warning ring-1 ring-inset ring-warning/20">
                          {"已暂停"}
                        </span>
                      ) : null}
                    </div>
                    <div className="flex shrink-0 items-center gap-1.5">
                      <div className="text-right text-[10px] leading-4 text-muted-foreground">
                        <p>{relativeTime(c.last_balance_at ?? c.updated_at)}</p>
                      </div>
                      <Tooltip delayDuration={150}>
                        <TooltipTrigger asChild>
                          <Button
                            asChild
                            variant="ghost"
                            size="icon-sm"
                            className="size-7 text-muted-foreground hover:text-foreground"
                          >
                            <a
                              href={c.site_url}
                              target="_blank"
                              rel="noopener noreferrer"
                              aria-label={`新窗口打开 ${c.name} 站点地址`}
                            >
                              <ExternalLink className="size-3.5" />
                            </a>
                          </Button>
                        </TooltipTrigger>
                        <TooltipContent side="top" className="text-xs">
                          {"新窗口打开站点地址"}
                        </TooltipContent>
                      </Tooltip>
                    </div>
                  </div>

                  <div className="mt-3 grid grid-cols-2 gap-2 sm:grid-cols-3">
                    <StatTile label="余额">
                      <Tooltip delayDuration={150}>
                        <TooltipTrigger asChild>
                          <span className="block truncate">{money(c.last_balance)}</span>
                        </TooltipTrigger>
                        <TooltipContent side="top" className="text-xs">
                          {rechargeMultiplierTip(c)}
                        </TooltipContent>
                      </Tooltip>
                    </StatTile>
                    <StatTile label="今日消费">{money(c.today_cost)}</StatTile>
                    <StatTile label="累计消费">{money(c.total_cost)}</StatTile>
                    <StatTile label="阈值 / 状态">
                      <div className="flex min-w-0 items-center gap-1.5">
                        <Tooltip delayDuration={150}>
                          <TooltipTrigger asChild>
                            <span className="truncate text-[11px] font-medium text-foreground">
                              {c.balance_threshold > 0 ? money(c.balance_threshold) : "未设置"}
                            </span>
                          </TooltipTrigger>
                          <TooltipContent side="top" className="text-xs">
                            {c.balance_threshold > 0
                              ? `余额低于 ${money(c.balance_threshold)} 时通知`
                              : "未开启低余额通知"}
                          </TooltipContent>
                        </Tooltip>
                        <span className="text-[10px] text-muted-foreground">/</span>
                        <span className={cn("inline-flex shrink-0 items-center rounded-full px-1.5 py-0.5 text-[10px] font-medium ring-1 ring-inset", meta.cls)}>
                          {statusLabel(c, status)}
                        </span>
                      </div>
                    </StatTile>
                    <ChannelSubscriptionUsageMetricTiles channel={c} />
                    {c.last_error ? (
                      <div className="col-span-3 rounded-md border border-border bg-muted/20 px-2.5 py-2">
                        <p className="max-h-16 overflow-y-auto whitespace-pre-wrap break-words pr-1 text-[11px] leading-4 text-danger" title={c.last_error}>
                          {c.last_error}
                        </p>
                      </div>
                    ) : null}
                  </div>

                  <InlineRates rates={ratesMap.data?.[String(c.id)]} />

                  <div className="mt-3 grid grid-cols-2 gap-2 sm:grid-cols-3">
                    <Button
                      variant="outline"
                      size="sm"
                      className="gap-1 text-xs"
                      disabled={!!syncState[c.id]?.running || anySyncRunning}
                      onClick={() => startStream(c, "sync")}
                    >
                      <RefreshCw
                        className={cn("size-3", syncState[c.id]?.running && "animate-spin")}
                      />
                      {"同步"}
                    </Button>
                    <Button
                      variant="outline"
                      size="sm"
                      className="gap-1 text-xs"
                      disabled={!!syncState[c.id]?.running || anySyncRunning}
                      onClick={() => startStream(c, "test-login")}
                      >
                        <LogIn className="size-3" />
                        {"测试登录"}
                    </Button>
                    <Button
                      variant="outline"
                      size="sm"
                      className="gap-1 text-xs"
                      onClick={() => setRecharging(c)}
                    >
                      <CreditCard className="size-3" />
                      {"充值"}
                    </Button>
                    <Button
                      variant="outline"
                      size="sm"
                      className="gap-1 text-xs"
                      onClick={() => setRedeeming(c)}
                    >
                      <Gift className="size-3" />
                      {"兑换"}
                    </Button>
                    <Button
                      variant="outline"
                      size="sm"
                      className="gap-1 text-xs"
                      onClick={() => setAPIKeyChannel(c)}
                    >
                      <KeyRound className="size-3" />
                      {"密钥"}
                    </Button>
                    <Button
                      variant="outline"
                      size="sm"
                      className="gap-1 text-xs"
                      onClick={() => {
                        setEditing(c)
                        setCreating(true)
                      }}
                    >
                      <Pencil className="size-3" />
                      {"编辑"}
                    </Button>
                  </div>

                  <SyncProgressStrip state={syncState[c.id] ?? emptySyncState()} />

                  <div className="mt-3 flex items-center justify-between gap-2 border-t border-border pt-2.5">
                    <Button
                      variant="ghost"
                      size="sm"
                      className="gap-1 text-xs text-muted-foreground"
                      disabled={busyAction === `toggle-${c.id}`}
                      onClick={() =>
                        withBusy(`toggle-${c.id}`, () =>
                          apiFetch(`/channels/${c.id}/${c.monitor_enabled ? "disable" : "enable"}`, {
                            method: "POST",
                          }),
                        )
                      }
                    >
                      {c.monitor_enabled ? (
                        <Pause className="size-3" />
                      ) : (
                        <Play className="size-3" />
                      )}
                      {c.monitor_enabled ? "暂停监控" : "恢复监控"}
                    </Button>
                    <DropdownMenu>
                      <DropdownMenuTrigger asChild>
                        <Button
                          variant="ghost"
                          size="sm"
                          className="gap-1 text-xs text-muted-foreground"
                          disabled={busyAction === `clear-login-${c.id}` || busyAction === `delete-${c.id}`}
                        >
                          <MoreHorizontal className="size-3" />
                          {"更多"}
                        </Button>
                      </DropdownMenuTrigger>
                      <DropdownMenuContent align="end" className="w-44">
                        <DropdownMenuItem
                          disabled={busyAction === `clear-login-${c.id}`}
                          onSelect={async (e) => {
                            e.preventDefault()
                            const ok = await confirm({
                              title: `清空 ${c.name} 的登录信息？`,
                              description: "将清空缓存会话；Token 模式还会清空已保存的 Access Token、Refresh Token 和 NewAPI Cookie。账号密码本身不会删除。",
                              confirmLabel: "清空",
                              destructive: true,
                            })
                            if (!ok) return
                            void withBusy(`clear-login-${c.id}`, async () => {
                              await apiFetch(`/channels/${c.id}/clear-login-info`, { method: "POST" })
                              toast.success("已清空登录信息")
                            })
                          }}
                        >
                          <XCircle className="size-3.5" />
                          {"清空登录信息"}
                        </DropdownMenuItem>
                        <DropdownMenuSeparator />
                        <DropdownMenuItem
                          variant="destructive"
                          disabled={busyAction === `delete-${c.id}`}
                          onSelect={async (e) => {
                            e.preventDefault()
                            const ok = await confirm({
                              title: `删除渠道 ${c.name}？`,
                              description: "删除后该渠道的余额历史、倍率快照与登录凭据都将一并清除，且无法恢复。",
                              confirmLabel: "删除",
                              destructive: true,
                            })
                            if (!ok) return
                            void withBusy(`delete-${c.id}`, () =>
                              apiFetch(`/channels/${c.id}`, { method: "DELETE" }),
                            )
                          }}
                        >
                          <Trash2 className="size-3.5" />
                          {"删除"}
                        </DropdownMenuItem>
                      </DropdownMenuContent>
                    </DropdownMenu>
                  </div>
                </Card>
              )
            })}
          </div>

          <div className="mt-3 flex flex-col gap-2 rounded-lg border border-border bg-muted/10 px-3 py-2 sm:flex-row sm:items-center sm:justify-between">
            <div className="text-xs text-muted-foreground">
              {pageSizeAll
                ? `显示全部 ${totalChannels} 个渠道`
                : `显示 ${rangeStart}-${rangeEnd} / ${totalChannels} 个渠道`}
            </div>
            <div className="flex flex-wrap items-center gap-2 sm:justify-end">
              <div className="flex items-center gap-1.5 text-xs text-muted-foreground">
                <span>{"每页"}</span>
                <Select
                  value={String(pageSize)}
                  onValueChange={(value) => {
                    setPageSize(value === "all" ? "all" : Number(value) as ChannelPageSize)
                    setPage(1)
                  }}
                >
                  <SelectTrigger size="sm" className="h-8 w-20 text-xs">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent align="end">
                    {channelPageSizeOptions.map((value) => (
                      <SelectItem key={value} value={String(value)}>
                        {value === "all" ? "全部" : value}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
              <div className="flex flex-wrap items-center gap-1.5">
                <Button
                  variant="outline"
                  size="sm"
                  className="h-8 px-2 text-xs"
                  disabled={pageSizeAll || currentPage <= 1}
                  onClick={() => setPage(1)}
                >
                  <ChevronsLeft className="size-3.5" />
                  <span className="hidden sm:inline">{"首页"}</span>
                </Button>
                <Button
                  variant="outline"
                  size="sm"
                  className="h-8 px-2 text-xs"
                  disabled={pageSizeAll || currentPage <= 1}
                  onClick={() => setPage((prev) => Math.max(1, prev - 1))}
                >
                  {"上一页"}
                </Button>
                {pageSizeAll ? (
                  <span className="min-w-12 text-center text-xs text-muted-foreground">
                    {"全部"}
                  </span>
                ) : (
                  pagerNumbers.map((pageNumber) => (
                    <Button
                      key={pageNumber}
                      variant={pageNumber === currentPage ? "default" : "outline"}
                      size="sm"
                      className="h-8 min-w-8 px-2 text-xs"
                      onClick={() => setPage(pageNumber)}
                    >
                      {pageNumber}
                    </Button>
                  ))
                )}
                <Button
                  variant="outline"
                  size="sm"
                  className="h-8 px-2 text-xs"
                  disabled={pageSizeAll || currentPage >= totalPages}
                  onClick={() => setPage((prev) => Math.min(totalPages, prev + 1))}
                >
                  {"下一页"}
                </Button>
                <Button
                  variant="outline"
                  size="sm"
                  className="h-8 px-2 text-xs"
                  disabled={pageSizeAll || currentPage >= totalPages}
                  onClick={() => setPage(totalPages)}
                >
                  <span className="hidden sm:inline">{"末页"}</span>
                  <ChevronsRight className="size-3.5" />
                </Button>
              </div>
            </div>
          </div>
        </>
      )}

      <ChannelFormDialog
        open={creating}
        onOpenChange={(v) => {
          setCreating(v)
          if (!v) setEditing(null)
        }}
        channel={editing}
      />

      <ChannelRedeemDialog
        open={redeeming != null}
        onOpenChange={(v) => {
          if (!v) setRedeeming(null)
        }}
        channel={redeeming}
        onSuccess={(result) => {
          toast.success(renderRedeemSummary(result))
        }}
      />

      <ChannelRechargeDialog
        open={recharging != null}
        onOpenChange={(v) => {
          if (!v) setRecharging(null)
        }}
        channel={recharging}
      />

      <ChannelAPIKeysDialog
        open={apiKeyChannel != null}
        onOpenChange={(v) => {
          if (!v) setAPIKeyChannel(null)
        }}
        channel={apiKeyChannel}
      />

      {confirmDialog}
    </section>
  )
}
