"use client"

import { useEffect, useMemo, useState } from "react"
import {
  Activity,
  CircleAlert,
  Clock3,
  ExternalLink,
  Gauge,
  RadioTower,
  RotateCcw,
  Search,
  Server,
  SlidersHorizontal,
} from "lucide-react"
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert"
import { Badge } from "@/components/ui/badge"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Button } from "@/components/ui/button"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import { Skeleton } from "@/components/ui/skeleton"
import { cn } from "@/lib/utils"
import { relativeTime } from "@/lib/format"
import { useUpstreamMonitors } from "@/lib/queries"
import { normalizeMonitorTimeline } from "@/lib/upstream-monitor-timeline"
import type { UpstreamMonitorItem, UpstreamMonitorSource } from "@/lib/api-types"

type StatusTone = "ok" | "warn" | "bad" | "unknown"
type SortMode = "availability_desc" | "latency_asc" | "latest_desc" | "channel_asc" | "name_asc"

function statusTone(status: string): StatusTone {
  switch (status.toLowerCase()) {
    case "operational":
    case "success":
    case "healthy":
      return "ok"
    case "degraded":
    case "pending":
      return "warn"
    case "failed":
    case "error":
    case "down":
      return "bad"
    default:
      return "unknown"
  }
}

const toneClass: Record<StatusTone, string> = {
  ok: "bg-emerald-500",
  warn: "bg-amber-500",
  bad: "bg-rose-500",
  unknown: "bg-slate-400",
}

const toneLabel: Record<StatusTone, string> = {
  ok: "正常",
  warn: "波动",
  bad: "故障",
  unknown: "未知",
}

function latency(value: number | null | undefined) {
  return value == null ? "—" : `${value.toLocaleString()} ms`
}

function sampleTime(value: string) {
  return new Date(value).toLocaleString("zh-CN", {
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  })
}

function latestSampleAt(item: UpstreamMonitorItem) {
  let latest = 0
  for (const point of item.timeline ?? []) {
    const timestamp = Date.parse(point.checked_at)
    if (Number.isFinite(timestamp) && timestamp > latest) latest = timestamp
  }
  return latest
}

function MonitorCard({ source, item }: { source: UpstreamMonitorSource; item: UpstreamMonitorItem }) {
  const tone = statusTone(item.primary_status)
  const timeline = normalizeMonitorTimeline(item.timeline ?? [])
  return (
    <Card className="overflow-hidden shadow-sm">
      <CardHeader className="space-y-3 pb-3">
        <div className="flex min-w-0 items-start justify-between gap-3">
          <div className="min-w-0">
            <CardTitle className="truncate text-sm text-balance">{item.name}</CardTitle>
            <p className="mt-1 truncate text-xs text-muted-foreground">
              {source.channel_name} · {item.group_name || "未分组"}
            </p>
          </div>
          <Badge variant="outline" className="shrink-0 gap-1.5 font-medium">
            <span className={cn("size-1.5 rounded-full", toneClass[tone])} />
            {toneLabel[tone]}
          </Badge>
        </div>
        <div className="flex flex-wrap gap-1.5">
          <Badge variant="secondary" className="font-normal">{item.provider || "未知平台"}</Badge>
          <Badge variant="secondary" className="max-w-full truncate font-mono font-normal">{item.primary_model || "未知模型"}</Badge>
        </div>
      </CardHeader>
      <CardContent className="space-y-4">
        <div className="grid grid-cols-3 gap-2 text-xs">
          <div className="rounded-lg bg-muted/70 p-2.5">
            <p className="text-muted-foreground">7 天可用率</p>
            <p className="mt-1 font-semibold tabular-nums">{item.availability_7d.toFixed(2)}%</p>
          </div>
          <div className="rounded-lg bg-muted/70 p-2.5">
            <p className="text-muted-foreground">模型延迟</p>
            <p className="mt-1 font-semibold tabular-nums">{latency(item.primary_latency_ms)}</p>
          </div>
          <div className="rounded-lg bg-muted/70 p-2.5">
            <p className="text-muted-foreground">网络延迟</p>
            <p className="mt-1 font-semibold tabular-nums">{latency(item.primary_ping_latency_ms)}</p>
          </div>
        </div>

        <div>
          <div className="mb-2 flex items-center justify-between text-[11px] text-muted-foreground">
            <span>最近 60 次采样</span>
            <span className="tabular-nums">{timeline.length}/60 · 最新在右</span>
          </div>
          {timeline.length > 0 ? (
            <div className="flex h-5 gap-0.5" aria-label="最近监控状态时间线">
              {timeline.map((point, index) => (
                <span
                  key={`${point.checked_at}-${index}`}
                  className={cn("min-w-0 flex-1 rounded-sm", toneClass[statusTone(point.status)])}
                  title={`${new Date(point.checked_at).toLocaleString()} · ${toneLabel[statusTone(point.status)]} · ${latency(point.latency_ms)}`}
                />
              ))}
            </div>
          ) : (
            <p className="text-xs text-muted-foreground">上游尚未返回时间线</p>
          )}
          {timeline.length > 0 ? (
            <div className="mt-1.5 flex justify-between text-[10px] tabular-nums text-muted-foreground">
              <span>{sampleTime(timeline[0].checked_at)}</span>
              <span>{sampleTime(timeline[timeline.length - 1].checked_at)}</span>
            </div>
          ) : null}
        </div>

        {(item.extra_models ?? []).length > 0 ? (
          <div className="flex flex-wrap gap-1.5">
            {item.extra_models.map((model) => (
              <span key={model.model} className="inline-flex items-center gap-1.5 rounded-md bg-muted px-2 py-1 text-[11px]">
                <span className={cn("size-1.5 rounded-full", toneClass[statusTone(model.status)])} />
                <span className="font-mono">{model.model}</span>
                <span className="tabular-nums text-muted-foreground">{latency(model.latency_ms)}</span>
              </span>
            ))}
          </div>
        ) : null}
      </CardContent>
    </Card>
  )
}

export default function UpstreamMonitorsPage() {
  const query = useUpstreamMonitors()
  const [search, setSearch] = useState("")
  const [channelFilter, setChannelFilter] = useState("all")
  const [statusFilter, setStatusFilter] = useState("all")
  const [providerFilter, setProviderFilter] = useState("all")
  const [sortMode, setSortMode] = useState<SortMode>("availability_desc")
  const sources = query.data?.sources ?? []
  const supported = sources.filter((source) => source.supported)
  const failedSources = supported.filter((source) => source.error)
  const unsupported = sources.filter((source) => !source.supported)
  const allRows = useMemo(
    () => sources.flatMap((source) => (source.items ?? []).map((item) => ({ source, item }))),
    [sources],
  )
  const providerOptions = useMemo(
    () => Array.from(new Set(allRows.map(({ item }) => item.provider).filter(Boolean))).sort((a, b) => a.localeCompare(b, "zh-CN")),
    [allRows],
  )
  const rows = useMemo(() => {
    const needle = search.trim().toLowerCase()
    return allRows
      .filter(({ source, item }) => (
        (channelFilter === "all" || String(source.channel_id) === channelFilter) &&
        (statusFilter === "all" || statusTone(item.primary_status) === statusFilter) &&
        (providerFilter === "all" || item.provider === providerFilter) &&
        (!needle || [source.channel_name, item.name, item.provider, item.group_name, item.primary_model]
          .some((value) => value?.toLowerCase().includes(needle)))
      ))
      .sort((a, b) => {
        let compared = 0
        switch (sortMode) {
          case "latency_asc":
            compared = (a.item.primary_latency_ms ?? Number.POSITIVE_INFINITY) - (b.item.primary_latency_ms ?? Number.POSITIVE_INFINITY)
            break
          case "latest_desc":
            compared = latestSampleAt(b.item) - latestSampleAt(a.item)
            break
          case "channel_asc":
            compared = a.source.channel_name.localeCompare(b.source.channel_name, "zh-CN")
            break
          case "name_asc":
            compared = a.item.name.localeCompare(b.item.name, "zh-CN")
            break
          default:
            compared = b.item.availability_7d - a.item.availability_7d
        }
        return compared || a.source.channel_name.localeCompare(b.source.channel_name, "zh-CN") || a.item.name.localeCompare(b.item.name, "zh-CN")
      })
  }, [allRows, channelFilter, providerFilter, search, sortMode, statusFilter])
  const degraded = allRows.filter(({ item }) => statusTone(item.primary_status) !== "ok").length
  const hasFilters = search.trim() !== "" || channelFilter !== "all" || statusFilter !== "all" || providerFilter !== "all" || sortMode !== "availability_desc"

  // 首次进入时后端立即返回空快照并在后台逐站读取；仅在仍有来源刷新时
  // 短轮询，结果到齐后自动停止，不产生常驻请求。
  useEffect(() => {
    if (!query.data?.refreshing) return
    const timer = window.setTimeout(query.refetch, 1500)
    return () => window.clearTimeout(timer)
  }, [query.data?.refreshing, query.refetch])

  return (
    <section className="space-y-4">
      <header>
        <div className="space-y-1">
          <h1 className="text-lg font-semibold text-foreground text-balance">上游渠道状态</h1>
          <p className="max-w-3xl text-xs text-muted-foreground text-pretty">
            聚合上游已经完成的监控结果，不主动调用模型探活。状态准确性与更新时间由各上游负责。
          </p>
        </div>
      </header>

      <Card className="shadow-sm">
        <CardContent className="p-3">
          <div className="mb-2 flex items-center justify-between gap-3">
            <div className="flex items-center gap-2 text-xs font-medium">
              <SlidersHorizontal className="size-3.5 text-muted-foreground" />
              筛选与排序
              <span className="font-normal tabular-nums text-muted-foreground">{rows.length}/{allRows.length} 项</span>
            </div>
            {hasFilters ? (
              <Button
                type="button"
                variant="ghost"
                size="sm"
                className="min-h-10 gap-1.5 active:scale-[0.96] transition-transform"
                onClick={() => {
                  setSearch("")
                  setChannelFilter("all")
                  setStatusFilter("all")
                  setProviderFilter("all")
                  setSortMode("availability_desc")
                }}
              >
                <RotateCcw className="size-3.5" />重置
              </Button>
            ) : null}
          </div>
          <div className="grid gap-2 sm:grid-cols-2 xl:grid-cols-[minmax(240px,1.5fr)_repeat(4,minmax(150px,1fr))]">
            <div className="relative">
              <Search className="pointer-events-none absolute left-3 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" />
              <Input value={search} onChange={(event) => setSearch(event.target.value)} placeholder="搜索渠道、平台或模型" className="min-h-10 pl-9" />
            </div>
            <Select value={channelFilter} onValueChange={setChannelFilter}>
              <SelectTrigger className="min-h-10 w-full"><SelectValue placeholder="上游渠道" /></SelectTrigger>
              <SelectContent>
                <SelectItem value="all">全部上游渠道</SelectItem>
                {supported.map((source) => <SelectItem key={source.channel_id} value={String(source.channel_id)}>{source.channel_name}</SelectItem>)}
              </SelectContent>
            </Select>
            <Select value={statusFilter} onValueChange={setStatusFilter}>
              <SelectTrigger className="min-h-10 w-full"><SelectValue placeholder="状态" /></SelectTrigger>
              <SelectContent>
                <SelectItem value="all">全部状态</SelectItem>
                <SelectItem value="ok">正常</SelectItem>
                <SelectItem value="warn">波动</SelectItem>
                <SelectItem value="bad">故障</SelectItem>
                <SelectItem value="unknown">未知</SelectItem>
              </SelectContent>
            </Select>
            <Select value={providerFilter} onValueChange={setProviderFilter}>
              <SelectTrigger className="min-h-10 w-full"><SelectValue placeholder="平台" /></SelectTrigger>
              <SelectContent>
                <SelectItem value="all">全部平台</SelectItem>
                {providerOptions.map((provider) => <SelectItem key={provider} value={provider}>{provider}</SelectItem>)}
              </SelectContent>
            </Select>
            <Select value={sortMode} onValueChange={(value) => setSortMode(value as SortMode)}>
              <SelectTrigger className="min-h-10 w-full"><SelectValue placeholder="排序" /></SelectTrigger>
              <SelectContent>
                <SelectItem value="availability_desc">7 天可用率：高到低</SelectItem>
                <SelectItem value="latency_asc">模型延迟：低到高</SelectItem>
                <SelectItem value="latest_desc">最新采样：新到旧</SelectItem>
                <SelectItem value="channel_asc">上游渠道名称</SelectItem>
                <SelectItem value="name_asc">监控项目名称</SelectItem>
              </SelectContent>
            </Select>
          </div>
        </CardContent>
      </Card>

      <div className="grid grid-cols-2 gap-2 lg:grid-cols-4">
        {[
          [Server, "可读取上游", supported.length, "个"],
          [Activity, "监控项目", allRows.length, "项"],
          [CircleAlert, "异常项目", degraded, "项"],
          [Clock3, query.data?.refreshing ? "正在后台读取" : "聚合时间", query.data?.refreshing ? "更新中" : relativeTime(query.data?.fetched_at ?? null), ""],
        ].map(([Icon, label, value, suffix]) => {
          const KpiIcon = Icon as typeof Server
          return (
            <Card key={String(label)} className="shadow-sm">
              <CardContent className="flex items-center gap-3 p-3.5">
                <div className="flex size-9 shrink-0 items-center justify-center rounded-lg bg-muted"><KpiIcon className="size-4" /></div>
                <div className="min-w-0">
                  <p className="truncate text-[11px] text-muted-foreground">{String(label)}</p>
                  <p className="truncate text-sm font-semibold tabular-nums">{String(value)}{String(suffix)}</p>
                </div>
              </CardContent>
            </Card>
          )
        })}
      </div>

      {query.error ? (
        <Alert variant="destructive"><CircleAlert className="size-4" /><AlertTitle>聚合失败</AlertTitle><AlertDescription>{query.error}</AlertDescription></Alert>
      ) : null}
      {failedSources.length > 0 ? (
        <Alert><CircleAlert className="size-4" /><AlertTitle>{failedSources.length} 个上游读取失败</AlertTitle><AlertDescription>{failedSources.map((source) => `${source.channel_name}：${source.error}`).join("；")}</AlertDescription></Alert>
      ) : null}

      {query.loading && !query.data ? (
        <div className="grid gap-3 md:grid-cols-2 xl:grid-cols-3">{Array.from({ length: 6 }).map((_, index) => <Skeleton key={index} className="h-64 rounded-xl" />)}</div>
      ) : rows.length > 0 ? (
        <div className="grid gap-3 md:grid-cols-2 xl:grid-cols-3">{rows.map(({ source, item }) => <MonitorCard key={`${source.channel_id}-${item.id}`} source={source} item={item} />)}</div>
      ) : (
        <Card className="shadow-sm"><CardContent className="flex min-h-48 flex-col items-center justify-center gap-2 text-center"><RadioTower className="size-8 text-muted-foreground" /><p className="text-sm font-medium">{search ? "没有匹配的监控项目" : "上游尚未返回监控项目"}</p><p className="max-w-lg text-xs text-muted-foreground">只有开启用户侧渠道监控接口的 Sub2API 上游会出现在这里。</p></CardContent></Card>
      )}

      {unsupported.length > 0 ? (
        <Card className="shadow-sm">
          <CardHeader className="pb-2"><CardTitle className="text-sm">暂不支持被动读取</CardTitle></CardHeader>
          <CardContent className="flex flex-wrap gap-2">
            {unsupported.map((source) => (
              <a key={source.channel_id} href={source.site_url || undefined} target="_blank" rel="noopener noreferrer" className="inline-flex min-h-10 items-center gap-2 rounded-lg bg-muted px-3 text-xs transition-colors hover:bg-muted/70">
                <Gauge className="size-3.5 text-muted-foreground" />{source.channel_name}<Badge variant="outline">{source.channel_type}</Badge>{source.site_url ? <ExternalLink className="size-3 text-muted-foreground" /> : null}
              </a>
            ))}
          </CardContent>
        </Card>
      ) : null}
    </section>
  )
}
