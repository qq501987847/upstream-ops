"use client"

import { useEffect, useMemo, useState } from "react"
import {
  Activity,
  ArrowRight,
  Check,
  ChevronsUpDown,
  CircleAlert,
  Clock3,
  Link2,
  Search,
  ShieldCheck,
  SlidersHorizontal,
  Unlink,
} from "lucide-react"
import { Link } from "react-router-dom"
import { toast } from "sonner"

import { UpstreamPlatformIcon } from "@/components/upstream-platform-icon"
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import {
  DropdownMenu,
  DropdownMenuCheckboxItem,
  DropdownMenuContent,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import { Input } from "@/components/ui/input"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import { Skeleton } from "@/components/ui/skeleton"
import { Switch } from "@/components/ui/switch"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table"
import { apiFetch } from "@/lib/api"
import type {
  UpstreamMonitorItem,
  UpstreamMonitorRateCandidate,
  UpstreamMonitorSource,
} from "@/lib/api-types"
import { relativeTime } from "@/lib/format"
import { useUpstreamMonitors } from "@/lib/queries"
import { normalizeMonitorTimeline } from "@/lib/upstream-monitor-timeline"
import {
  isUpstreamPlatform,
  normalizeUpstreamPlatform,
  upstreamPlatformLabel,
  upstreamPlatformOptions,
  type UpstreamPlatform,
} from "@/lib/upstream-platform"
import {
  isStableMonitor,
  monitorFreshness,
  monitorHealth,
  type MonitorHealth,
} from "@/lib/upstream-stability"
import { cn } from "@/lib/utils"

type SortMode = "stability" | "rate" | "latency" | "latest"

interface MonitorRow {
  source: UpstreamMonitorSource
  item: UpstreamMonitorItem
  platform: UpstreamPlatform
  stable: boolean
  freshness: ReturnType<typeof monitorFreshness>
}

const healthLabel: Record<MonitorHealth, string> = {
  ok: "正常",
  warn: "波动",
  bad: "故障",
  unknown: "未知",
}

const healthDot: Record<MonitorHealth, string> = {
  ok: "bg-emerald-500",
  warn: "bg-amber-500",
  bad: "bg-rose-500",
  unknown: "bg-slate-400",
}

function formatRate(value: number | null | undefined) {
  if (value == null) return "未关联"
  return `${Number(value.toFixed(4))}x`
}

function formatLatency(value: number | null | undefined) {
  return value == null ? "—" : `${value.toLocaleString()} ms`
}

function shanghaiTime(value: string | number) {
  return new Date(value).toLocaleString("zh-CN", {
    timeZone: "Asia/Shanghai",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  })
}

function freshnessLabel(row: MonitorRow) {
  if (row.freshness.reason === "insufficient") return "样本不足"
  if (row.freshness.reason === "future") return "采样时间异常"
  if (row.freshness.reason === "stale") return "采样已过期"
  if (monitorHealth(row.item.primary_status) !== "ok") return healthLabel[monitorHealth(row.item.primary_status)]
  return "稳定"
}

function compareRows(left: MonitorRow, right: MonitorRow, sortMode: SortMode) {
  const leftRate = left.item.rate_match?.ratio ?? Number.POSITIVE_INFINITY
  const rightRate = right.item.rate_match?.ratio ?? Number.POSITIVE_INFINITY
  const leftLatency = left.item.primary_latency_ms ?? Number.POSITIVE_INFINITY
  const rightLatency = right.item.primary_latency_ms ?? Number.POSITIVE_INFINITY
  let compared = 0
  if (sortMode === "rate") compared = leftRate - rightRate
  else if (sortMode === "latency") compared = leftLatency - rightLatency
  else if (sortMode === "latest") compared = right.freshness.latestAt - left.freshness.latestAt
  else {
    compared = right.item.availability_7d - left.item.availability_7d
    if (!compared) compared = leftRate - rightRate
    if (!compared) compared = leftLatency - rightLatency
    if (!compared) compared = right.freshness.latestAt - left.freshness.latestAt
  }
  return compared || left.source.channel_name.localeCompare(right.source.channel_name, "zh-CN") ||
    left.item.name.localeCompare(right.item.name, "zh-CN")
}

function TimelineStrip({ item }: { item: UpstreamMonitorItem }) {
  const timeline = normalizeMonitorTimeline(item.timeline ?? [])
  return (
    <div className="min-w-36">
      <div className="flex h-3 gap-px" aria-label={`最近 ${timeline.length} 次采样，最新在右`}>
        {timeline.map((point, index) => {
          const health = monitorHealth(point.status)
          return (
            <span
              key={`${point.checked_at}-${index}`}
              className={cn("min-w-0 flex-1 rounded-[2px]", healthDot[health])}
              title={`${shanghaiTime(point.checked_at)} · ${healthLabel[health]} · ${formatLatency(point.latency_ms)}`}
            />
          )
        })}
      </div>
      <div className="mt-1 flex justify-between text-[10px] tabular-nums text-muted-foreground">
        <span>{timeline.length}/60</span>
        <span>{timeline.length ? shanghaiTime(timeline.at(-1)!.checked_at) : "无采样"}</span>
      </div>
    </div>
  )
}

function MultiFilter({
  label,
  values,
  options,
  onChange,
}: {
  label: string
  values: string[]
  options: { value: string; label: string }[]
  onChange: (values: string[]) => void
}) {
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button variant="outline" className="min-h-10 justify-between gap-2 font-normal active:scale-[0.96] transition-transform">
          <span className="truncate">{values.length ? `${label} ${values.length} 项` : `全部${label}`}</span>
          <ChevronsUpDown className="size-3.5 shrink-0 text-muted-foreground" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="start" className="min-w-56">
        <DropdownMenuLabel>{label}（可多选）</DropdownMenuLabel>
        <DropdownMenuSeparator />
        {options.map((option) => (
          <DropdownMenuCheckboxItem
            key={option.value}
            checked={values.includes(option.value)}
            onSelect={(event) => event.preventDefault()}
            onCheckedChange={(checked) => onChange(
              checked
                ? [...values, option.value]
                : values.filter((value) => value !== option.value),
            )}
            className="min-h-10"
          >
            {option.label}
          </DropdownMenuCheckboxItem>
        ))}
        {values.length ? (
          <>
            <DropdownMenuSeparator />
            <Button variant="ghost" size="sm" className="min-h-10 w-full justify-start" onClick={() => onChange([])}>
              清除选择
            </Button>
          </>
        ) : null}
      </DropdownMenuContent>
    </DropdownMenu>
  )
}

function RateLinkDialog({
  row,
  open,
  onOpenChange,
  onSaved,
}: {
  row: MonitorRow | null
  open: boolean
  onOpenChange: (open: boolean) => void
  onSaved: () => void
}) {
  const [candidates, setCandidates] = useState<UpstreamMonitorRateCandidate[]>([])
  const [selected, setSelected] = useState<number | null>(null)
  const [loading, setLoading] = useState(false)
  const [saving, setSaving] = useState(false)

  useEffect(() => {
    if (!open || !row) return
    let cancelled = false
    setLoading(true)
    setSelected(row.item.rate_match?.id ?? null)
    apiFetch<UpstreamMonitorRateCandidate[]>(
      `/upstream-monitors/${row.source.channel_id}/items/${row.item.id}/rate-candidates`,
    ).then((data) => {
      if (!cancelled) setCandidates(data)
    }).catch((error) => {
      if (!cancelled) toast.error(error instanceof Error ? error.message : "倍率候选读取失败")
    }).finally(() => {
      if (!cancelled) setLoading(false)
    })
    return () => { cancelled = true }
  }, [open, row])

  async function save() {
    if (!row || selected == null) return
    setSaving(true)
    try {
      await apiFetch(`/upstream-monitors/${row.source.channel_id}/items/${row.item.id}/rate-link`, {
        method: "PUT",
        body: JSON.stringify({ rate_snapshot_id: selected }),
      })
      toast.success("倍率关联已保存")
      onOpenChange(false)
      onSaved()
    } catch (error) {
      toast.error(error instanceof Error ? error.message : "保存关联失败")
    } finally {
      setSaving(false)
    }
  }

  async function unlink() {
    if (!row) return
    setSaving(true)
    try {
      await apiFetch(`/upstream-monitors/${row.source.channel_id}/items/${row.item.id}/rate-link`, { method: "DELETE" })
      toast.success("倍率关联已解除")
      onOpenChange(false)
      onSaved()
    } catch (error) {
      toast.error(error instanceof Error ? error.message : "解除关联失败")
    } finally {
      setSaving(false)
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle className="text-balance">关联倍率分组</DialogTitle>
          <DialogDescription className="text-pretty">
            {row ? `${row.source.channel_name} · ${row.item.name}` : ""}。系统只提供同渠道、同平台候选，选择后才会永久关联。
          </DialogDescription>
        </DialogHeader>
        <div className="max-h-[55dvh] space-y-2 overflow-y-auto p-0.5">
          {loading ? Array.from({ length: 3 }).map((_, index) => <Skeleton key={index} className="h-16 rounded-lg" />) : null}
          {!loading && candidates.length === 0 ? (
            <div className="rounded-lg bg-muted/60 px-4 py-8 text-center text-sm text-muted-foreground">该渠道没有兼容的倍率分组</div>
          ) : null}
          {!loading && candidates.map((candidate) => {
            const active = selected === candidate.id
            return (
              <button
                key={candidate.id}
                type="button"
                onClick={() => setSelected(candidate.id)}
                className={cn(
                  "flex min-h-16 w-full items-center gap-3 rounded-lg px-3 py-2 text-left shadow-[0_0_0_1px_rgba(0,0,0,0.06)] transition-[box-shadow,background-color,transform] active:scale-[0.96] dark:shadow-[0_0_0_1px_rgba(255,255,255,0.08)]",
                  active ? "bg-primary/8 shadow-[0_0_0_2px_var(--primary)]" : "hover:bg-muted/60",
                )}
              >
                <span className={cn("flex size-5 shrink-0 items-center justify-center rounded-full ring-1 ring-inset", active ? "bg-primary text-primary-foreground ring-primary" : "ring-border")}>
                  {active ? <Check className="size-3.5" /> : null}
                </span>
                <span className="min-w-0 flex-1">
                  <span className="block truncate text-sm font-medium">{candidate.model_name}</span>
                  <span className="mt-1 flex flex-wrap items-center gap-1.5 text-xs text-muted-foreground">
                    <span className="font-semibold tabular-nums text-foreground">{formatRate(candidate.ratio)}</span>
                    {(candidate.platforms ?? []).map((platform) => <Badge key={platform} variant="secondary" className="font-normal">{upstreamPlatformLabel(platform)}</Badge>)}
                    <Badge variant="outline" className="font-normal">匹配{candidate.confidence === "high" ? "高" : candidate.confidence === "medium" ? "中" : "低"}</Badge>
                  </span>
                </span>
              </button>
            )
          })}
        </div>
        <DialogFooter className="sm:justify-between">
          <div>
            {row?.item.rate_link_state !== "unmatched" ? (
              <Button variant="ghost" className="min-h-10 gap-2 text-destructive active:scale-[0.96] transition-transform" disabled={saving} onClick={unlink}>
                <Unlink className="size-4" />解除关联
              </Button>
            ) : null}
          </div>
          <div className="flex flex-col-reverse gap-2 sm:flex-row">
            <Button variant="outline" className="min-h-10" onClick={() => onOpenChange(false)}>取消</Button>
            <Button className="min-h-10 active:scale-[0.96] transition-transform" disabled={selected == null || saving} onClick={save}>
              {saving ? "保存中…" : "确认关联"}
            </Button>
          </div>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

export function StableUpstreamOverview() {
  const query = useUpstreamMonitors()
  const [threshold, setThreshold] = useState("99")
  const [sortMode, setSortMode] = useState<SortMode>("stability")
  const [channels, setChannels] = useState<string[]>([])
  const [platforms, setPlatforms] = useState<string[]>([])
  const [maxRate, setMaxRate] = useState("")
  const [search, setSearch] = useState("")
  const [showUnstable, setShowUnstable] = useState(false)
  const [linkingRow, setLinkingRow] = useState<MonitorRow | null>(null)
  const now = Date.now()

  useEffect(() => {
    if (!query.data?.refreshing) return
    const timer = window.setTimeout(query.refetch, 1500)
    return () => window.clearTimeout(timer)
  }, [query.data?.refreshing, query.refetch])

  const allRows = useMemo(() => {
    const minimum = Number(threshold)
    return (query.data?.sources ?? []).flatMap((source) => (source.items ?? []).flatMap((item) => {
      const platform = normalizeUpstreamPlatform(item.provider)
      if (!isUpstreamPlatform(platform)) return []
      const freshness = monitorFreshness(item, now)
      return [{ source, item, platform, freshness, stable: isStableMonitor(item, minimum, now) }]
    }))
  }, [now, query.data?.sources, threshold])

  const channelOptions = useMemo(() => Array.from(new Map(
    allRows.map((row) => [String(row.source.channel_id), row.source.channel_name]),
  )).map(([value, label]) => ({ value, label })), [allRows])
  const detectedPlatforms = useMemo(() => upstreamPlatformOptions.filter((option) => allRows.some((row) => row.platform === option.value)), [allRows])

  const baseFiltered = useMemo(() => {
    const needle = search.trim().toLowerCase()
    const maximum = maxRate.trim() === "" ? null : Number(maxRate)
    return allRows.filter((row) => {
      if (channels.length && !channels.includes(String(row.source.channel_id))) return false
      if (platforms.length && !platforms.includes(row.platform)) return false
      if (maximum != null && (!Number.isFinite(maximum) || row.item.rate_match == null || row.item.rate_match.ratio > maximum)) return false
      if (needle && ![row.source.channel_name, row.item.name, row.item.group_name, row.item.primary_model, row.item.rate_match?.model_name]
        .some((value) => value?.toLowerCase().includes(needle))) return false
      return true
    })
  }, [allRows, channels, maxRate, platforms, search])

  const platformStats = useMemo(() => detectedPlatforms.map((platform) => {
    const rows = baseFiltered.filter((row) => row.platform === platform.value)
    const stableRows = rows.filter((row) => row.stable)
    const knownRates = stableRows.flatMap((row) => row.item.rate_match ? [row.item.rate_match.ratio] : [])
    return {
      ...platform,
      total: rows.length,
      stable: stableRows.length,
      best: stableRows.length ? Math.max(...stableRows.map((row) => row.item.availability_7d)) : null,
      lowestRate: knownRates.length ? Math.min(...knownRates) : null,
    }
  }), [baseFiltered, detectedPlatforms])

  const groupedRows = useMemo(() => detectedPlatforms.flatMap((platform) => {
    const rows = baseFiltered
      .filter((row) => row.platform === platform.value && (showUnstable || row.stable))
      .sort((left, right) => compareRows(left, right, sortMode))
      .slice(0, 3)
    return rows.length ? [{ platform: platform.value, label: platform.label, rows }] : []
  }), [baseFiltered, detectedPlatforms, showUnstable, sortMode])

  return (
    <div className="space-y-3">
      <div className="flex flex-col gap-2 sm:flex-row sm:items-end sm:justify-between">
        <div>
          <div className="flex items-center gap-2">
            <span className="flex size-8 items-center justify-center rounded-lg bg-emerald-500/10 text-emerald-700 dark:text-emerald-300"><ShieldCheck className="size-4" /></span>
            <h2 className="text-base font-semibold text-balance">稳定优选</h2>
          </div>
          <p className="mt-1 text-xs text-muted-foreground text-pretty">按平台选出最稳定的上游，只读取上游已有监控，不产生模型调用费用。</p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <div className="flex items-center gap-2 text-xs text-muted-foreground">
            <Clock3 className="size-3.5" />
            <span>{query.data?.refreshing ? "正在读取上游快照" : `聚合于 ${relativeTime(query.data?.fetched_at ?? null)}`}</span>
          </div>
          <Button asChild variant="ghost" size="sm" className="min-h-10 gap-1.5 active:scale-[0.96] transition-transform">
            <Link to="/upstream-monitors">完整状态<ArrowRight className="size-3.5" /></Link>
          </Button>
        </div>
      </div>

      {query.error ? <Alert variant="destructive"><CircleAlert className="size-4" /><AlertTitle>稳定优选读取失败</AlertTitle><AlertDescription>{query.error}</AlertDescription></Alert> : null}

      {query.loading && !query.data ? (
        <div className="grid gap-2 sm:grid-cols-2 xl:grid-cols-3">{Array.from({ length: 3 }).map((_, index) => <Skeleton key={index} className="h-28 rounded-xl" />)}</div>
      ) : (
        <div className="grid gap-2 sm:grid-cols-2 xl:grid-cols-3">
          {platformStats.map((stat) => {
            const selected = platforms.length === 1 && platforms[0] === stat.value
            return (
              <button
                key={stat.value}
                type="button"
                onClick={() => setPlatforms(selected ? [] : [stat.value])}
                className={cn(
                  "min-h-28 rounded-xl bg-card p-3 text-left shadow-[0_0_0_1px_rgba(0,0,0,0.06),0_1px_2px_-1px_rgba(0,0,0,0.06),0_2px_4px_rgba(0,0,0,0.04)] transition-[box-shadow,transform,background-color] hover:shadow-[0_0_0_1px_rgba(0,0,0,0.08),0_1px_2px_-1px_rgba(0,0,0,0.08),0_2px_4px_rgba(0,0,0,0.06)] active:scale-[0.96] dark:shadow-[0_0_0_1px_rgba(255,255,255,0.08)] dark:hover:shadow-[0_0_0_1px_rgba(255,255,255,0.13)]",
                  selected && "bg-primary/5 shadow-[0_0_0_2px_var(--primary)]",
                )}
              >
                <span className="flex items-center justify-between gap-3">
                  <span className="flex items-center gap-2 font-medium"><UpstreamPlatformIcon platform={stat.value} className="size-5 outline outline-1 -outline-offset-1 outline-black/10 dark:outline-white/10" />{stat.label}</span>
                  <Badge variant="outline" className="tabular-nums">{stat.stable}/{stat.total} 达标</Badge>
                </span>
                <span className="mt-4 grid grid-cols-2 gap-3 text-xs">
                  <span><span className="block text-muted-foreground">最佳可用率</span><span className="mt-1 block font-semibold tabular-nums">{stat.best == null ? "—" : `${stat.best.toFixed(2)}%`}</span></span>
                  <span><span className="block text-muted-foreground">最低已知倍率</span><span className="mt-1 block font-semibold tabular-nums">{formatRate(stat.lowestRate)}</span></span>
                </span>
              </button>
            )
          })}
        </div>
      )}

      <Card className="shadow-sm">
        <CardHeader className="space-y-3 p-3 pb-0">
          <div className="flex items-center justify-between gap-3">
            <CardTitle className="flex items-center gap-2 text-sm"><SlidersHorizontal className="size-4 text-muted-foreground" />筛选与排序</CardTitle>
            <label className="flex min-h-10 cursor-pointer items-center gap-2 text-xs text-muted-foreground">
              <Switch checked={showUnstable} onCheckedChange={setShowUnstable} />显示未达标
            </label>
          </div>
          <div className="grid gap-2 sm:grid-cols-2 xl:grid-cols-[minmax(220px,1.5fr)_repeat(5,minmax(130px,1fr))]">
            <div className="relative">
              <Search className="pointer-events-none absolute left-3 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" />
              <Input value={search} onChange={(event) => setSearch(event.target.value)} placeholder="搜索渠道、分组或模型" className="min-h-10 pl-9" />
            </div>
            <MultiFilter label="渠道" values={channels} options={channelOptions} onChange={setChannels} />
            <MultiFilter label="平台" values={platforms} options={detectedPlatforms.map((item) => ({ value: item.value, label: item.label }))} onChange={setPlatforms} />
            <Select value={threshold} onValueChange={setThreshold}>
              <SelectTrigger className="min-h-10 w-full"><SelectValue /></SelectTrigger>
              <SelectContent><SelectItem value="100">可用率 100%</SelectItem><SelectItem value="99">可用率 ≥99%</SelectItem><SelectItem value="95">可用率 ≥95%</SelectItem><SelectItem value="0">全部可用率</SelectItem></SelectContent>
            </Select>
            <Input type="number" min="0" step="0.01" value={maxRate} onChange={(event) => setMaxRate(event.target.value)} placeholder="最大倍率" className="min-h-10 tabular-nums" />
            <Select value={sortMode} onValueChange={(value) => setSortMode(value as SortMode)}>
              <SelectTrigger className="min-h-10 w-full"><SelectValue /></SelectTrigger>
              <SelectContent><SelectItem value="stability">稳定优先</SelectItem><SelectItem value="rate">倍率低到高</SelectItem><SelectItem value="latency">延迟低到高</SelectItem><SelectItem value="latest">采样新到旧</SelectItem></SelectContent>
            </Select>
          </div>
        </CardHeader>
        <CardContent className="p-3">
          {groupedRows.length === 0 ? (
            <div className="flex min-h-32 flex-col items-center justify-center gap-2 rounded-lg bg-muted/35 text-center">
              <Activity className="size-7 text-muted-foreground" />
              <p className="text-sm font-medium">当前条件下没有达标线路</p>
              <p className="text-xs text-muted-foreground">不会用过期、样本不足或低于门槛的线路补位。</p>
            </div>
          ) : (
            <div className="space-y-4">
              {groupedRows.map((group) => (
                <section key={group.platform} className="space-y-2">
                  <div className="flex min-h-10 items-center justify-between gap-3 rounded-lg bg-muted/50 px-3">
                    <div className="flex items-center gap-2 text-sm font-medium"><UpstreamPlatformIcon platform={group.platform} className="size-4" />{group.label} {showUnstable ? "候选前三" : "稳定前三"}</div>
                    <span className="text-xs tabular-nums text-muted-foreground">{showUnstable ? `显示 ${group.rows.length} 条` : group.rows.length < 3 ? `仅 ${group.rows.length} 条达标` : "3 条达标"}</span>
                  </div>
                  <div className="hidden md:block">
                    <Table>
                      <TableHeader><TableRow><TableHead>渠道 / 监控分组</TableHead><TableHead>状态</TableHead><TableHead>7天可用率</TableHead><TableHead>倍率</TableHead><TableHead>模型延迟</TableHead><TableHead>最近60次</TableHead><TableHead className="text-right">操作</TableHead></TableRow></TableHeader>
                      <TableBody>{group.rows.map((row) => {
                        const health = monitorHealth(row.item.primary_status)
                        return (
                          <TableRow key={`${row.source.channel_id}-${row.item.id}`}>
                            <TableCell><div className="max-w-56"><p className="truncate font-medium">{row.item.name}</p><p className="truncate text-xs text-muted-foreground">{row.source.channel_name} · {row.item.primary_model || "未知模型"}</p></div></TableCell>
                            <TableCell><Badge variant="outline" className="gap-1.5 font-normal"><span className={cn("size-1.5 rounded-full", row.stable ? "bg-emerald-500" : healthDot[health])} />{freshnessLabel(row)}</Badge></TableCell>
                            <TableCell className="font-semibold tabular-nums">{row.item.availability_7d.toFixed(2)}%</TableCell>
                            <TableCell><div><span className="font-semibold tabular-nums">{formatRate(row.item.rate_match?.ratio)}</span>{row.item.rate_link_state === "invalid" ? <p className="text-[10px] text-destructive">关联已失效</p> : null}</div></TableCell>
                            <TableCell className="tabular-nums">{formatLatency(row.item.primary_latency_ms)}</TableCell>
                            <TableCell><TimelineStrip item={row.item} /></TableCell>
                            <TableCell className="text-right"><Button variant="ghost" size="sm" className="min-h-10 gap-1.5 active:scale-[0.96] transition-transform" onClick={() => setLinkingRow(row)}><Link2 className="size-3.5" />{row.item.rate_match ? "改绑" : "关联"}</Button></TableCell>
                          </TableRow>
                        )
                      })}</TableBody>
                    </Table>
                  </div>
                  <div className="grid gap-2 md:hidden">
                    {group.rows.map((row) => (
                      <div key={`${row.source.channel_id}-${row.item.id}`} className="rounded-xl bg-card p-3 shadow-[0_0_0_1px_rgba(0,0,0,0.06)] dark:shadow-[0_0_0_1px_rgba(255,255,255,0.08)]">
                        <div className="flex items-start justify-between gap-3"><div className="min-w-0"><p className="truncate text-sm font-medium">{row.item.name}</p><p className="truncate text-xs text-muted-foreground">{row.source.channel_name}</p></div><Badge variant="outline">{freshnessLabel(row)}</Badge></div>
                        <div className="my-3 grid grid-cols-3 gap-2 text-xs"><span><span className="block text-muted-foreground">可用率</span><span className="font-semibold tabular-nums">{row.item.availability_7d.toFixed(2)}%</span></span><span><span className="block text-muted-foreground">倍率</span><span className="font-semibold tabular-nums">{formatRate(row.item.rate_match?.ratio)}</span></span><span><span className="block text-muted-foreground">延迟</span><span className="font-semibold tabular-nums">{formatLatency(row.item.primary_latency_ms)}</span></span></div>
                        <TimelineStrip item={row.item} />
                        <Button variant="ghost" size="sm" className="mt-2 min-h-10 w-full gap-1.5 active:scale-[0.96] transition-transform" onClick={() => setLinkingRow(row)}><Link2 className="size-3.5" />{row.item.rate_match ? "修改倍率关联" : "关联倍率"}</Button>
                      </div>
                    ))}
                  </div>
                </section>
              ))}
            </div>
          )}
        </CardContent>
      </Card>

      <RateLinkDialog row={linkingRow} open={linkingRow != null} onOpenChange={(open) => { if (!open) setLinkingRow(null) }} onSaved={query.refetch} />
    </div>
  )
}
