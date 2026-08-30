"use client"

import { useMemo, useState } from "react"
import { useSearchParams } from "react-router-dom"
import {
  ArrowRightLeft,
  Filter,
  KeyRound,
  Plus,
  Search,
} from "lucide-react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { TableStateRow } from "@/components/table-state-row"
import { SortableHead, type SortDir } from "@/components/sortable-head"
import { ChannelTypeBadge } from "@/components/channel-type-badge"
import { useChannels, useMultiChannelRates } from "@/lib/queries"
import { channelTypeLabel, formatRatio, ratioTone, relativeTime } from "@/lib/format"
import { cn } from "@/lib/utils"
import {
  groupPlatformClassName,
  rateSnapshotPlatforms,
  upstreamPlatformLabel,
  upstreamPlatformOptions,
  type UpstreamPlatform,
} from "@/lib/upstream-platform"
import { UpstreamPlatformIcon } from "@/components/upstream-platform-icon"
import {
  ChannelAPIKeysDialog,
  type ChannelAPIKeyInitialAction,
} from "@/components/monitor/channel-api-keys-dialog"
import type { Channel, RateSnapshot } from "@/lib/api-types"

type SortKey = "channel" | "group" | "ratio" | "updated"
type PlatformFilter = "all" | UpstreamPlatform

// URL 参数的合法取值集合：未知/非法值静默回退到默认值。
const validSortKeys = new Set<string>(["channel", "group", "ratio", "updated"])
const validPlatforms = new Set<string>(upstreamPlatformOptions.map(({ value }) => value))

interface GroupRow {
  key: string
  channel: Channel
  rate: RateSnapshot
  platforms: UpstreamPlatform[]
}

interface APIKeyDialogState {
  channel: Channel
  initialAction: ChannelAPIKeyInitialAction
}

export default function GroupsPage() {
  const { data: channels, loading: channelsLoading, error: channelsError } = useChannels()
  const channelIDs = useMemo(() => (channels ?? []).map((c) => c.id), [channels])
  const { data: rates, loading: ratesLoading, error: ratesError } = useMultiChannelRates(channelIDs)

  // 视图状态（搜索 / 平台筛选 / 排序）放进 URL 参数，刷新、前进后退、分享链接都能还原视图。
  // 与默认值相同的参数不写入 URL，保持链接干净；非法值静默回退到默认值。
  const [searchParams, setSearchParams] = useSearchParams()
  const query = searchParams.get("q") ?? ""
  const rawPlatform = searchParams.get("platform")
  const platformFilter: PlatformFilter =
    rawPlatform != null && validPlatforms.has(rawPlatform) ? (rawPlatform as UpstreamPlatform) : "all"
  const rawSort = searchParams.get("sort")
  const sortKey: SortKey = rawSort != null && validSortKeys.has(rawSort) ? (rawSort as SortKey) : "channel"
  const sortDir: SortDir = searchParams.get("dir") === "desc" ? "desc" : "asc"
  const [apiKeyDialog, setAPIKeyDialog] = useState<APIKeyDialogState | null>(null)

  // 统一写 URL：值为 null 时删除参数（即回到默认值）；replace 供搜索框逐字输入使用，避免每个按键都产生历史记录。
  function updateParams(patch: Record<string, string | null>, options?: { replace?: boolean }) {
    setSearchParams(
      (prev) => {
        const next = new URLSearchParams(prev)
        for (const [key, value] of Object.entries(patch)) {
          if (value == null) next.delete(key)
          else next.set(key, value)
        }
        return next
      },
      { replace: options?.replace },
    )
  }

  const rows = useMemo<GroupRow[]>(() => {
    const channelByID = new Map((channels ?? []).map((c) => [c.id, c]))
    return (rates ?? []).flatMap((rate) => {
      const channel = channelByID.get(rate.channel_id)
      if (!channel) return []
      return [{
        key: `${rate.channel_id}-${rate.id}`,
        channel,
        rate,
        platforms: rateSnapshotPlatforms(rate),
      }]
    })
  }, [channels, rates])

  const filteredRows = useMemo(() => {
    const q = query.trim().toLowerCase()
    const compare = (a: GroupRow, b: GroupRow) => {
      switch (sortKey) {
        case "ratio":
          return a.rate.ratio - b.rate.ratio
        case "updated":
          return new Date(a.rate.last_seen_at).getTime() - new Date(b.rate.last_seen_at).getTime()
        case "group":
          return a.rate.model_name.localeCompare(b.rate.model_name, "zh-CN")
            || a.channel.name.localeCompare(b.channel.name, "zh-CN")
        default:
          return a.channel.name.localeCompare(b.channel.name, "zh-CN")
            || a.rate.model_name.localeCompare(b.rate.model_name, "zh-CN")
      }
    }
    return rows
      .filter(({ channel, rate, platforms }) => {
        if (platformFilter !== "all" && !platforms.includes(platformFilter)) return false
        if (!q) return true
        return [
          channel.name,
          channelTypeLabel(channel.type),
          ...platforms,
          ...platforms.map((platform) => upstreamPlatformLabel(platform)),
          rate.model_name,
          rate.description ?? "",
          formatRatio(rate.ratio),
        ].some((value) => value.toLowerCase().includes(q))
      })
      .sort((a, b) => (sortDir === "asc" ? compare(a, b) : compare(b, a)))
  }, [platformFilter, query, rows, sortDir, sortKey])

  const availablePlatforms = useMemo(() => {
    const platforms = new Set(rows.flatMap((row) => row.platforms))
    return upstreamPlatformOptions.filter(({ value }) => platforms.has(value))
  }, [rows])

  const channelCount = useMemo(
    () => new Set(rows.map((row) => row.channel.id)).size,
    [rows],
  )

  const error = channelsError && !channels ? channelsError : ratesError
  // rates 尚未拿到且没有报错时一律视为加载中，避免 effect 首帧前误判为失败。
  const loading = !error && (
    (channelsLoading && !channels) || (ratesLoading && channelIDs.length > 0 && rates == null)
  )

  function toggleSort(key: SortKey) {
    // 再次点击当前列翻转方向；切换到新列时"更新"默认降序（最新在前），其余默认升序。
    const nextDir: SortDir =
      sortKey === key ? (sortDir === "asc" ? "desc" : "asc") : key === "updated" ? "desc" : "asc"
    updateParams({
      sort: key === "channel" ? null : key,
      dir: nextDir === "asc" ? null : "desc",
    })
  }

  function openAPIKeyAction(row: GroupRow, type: "create" | "migrate") {
    setAPIKeyDialog({
      channel: row.channel,
      initialAction: {
        type,
        targetGroup: {
          id: row.rate.remote_group_id ?? null,
          name: row.rate.model_name,
        },
      },
    })
  }

  return (
    <section className="space-y-4">
      <header className="space-y-1">
        <h1 className="text-lg font-semibold text-foreground text-balance">
          渠道分组
        </h1>
        <p className="text-xs text-muted-foreground text-pretty">
          汇总所有渠道的分组与倍率，点击表头排序，快速定位最划算的分组。
        </p>
      </header>

      <div className="flex flex-col gap-2 sm:flex-row sm:items-center">
        <div className="relative min-w-0 flex-1">
          <Search className="pointer-events-none absolute left-2.5 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" />
          <Input
            value={query}
            onChange={(e) => updateParams({ q: e.target.value || null }, { replace: true })}
            placeholder="搜索渠道、平台、分组或倍率"
            className="h-9 pl-8 text-xs"
          />
        </div>
        <Select
          value={platformFilter}
          onValueChange={(value) => updateParams({ platform: value === "all" ? null : value })}
        >
          <SelectTrigger className="h-9 w-full gap-2 text-xs sm:w-32">
            <Filter className="size-4 text-muted-foreground" />
            <SelectValue />
          </SelectTrigger>
          <SelectContent align="end">
            <SelectItem value="all">全部平台</SelectItem>
            {availablePlatforms.map((platform) => (
              <SelectItem key={platform.value} value={platform.value}>
                {platform.label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        <span className="shrink-0 text-xs text-muted-foreground tabular-nums">
          显示 {filteredRows.length} / {rows.length} 个分组 · {channelCount} 个渠道
        </span>
      </div>

      <div className="overflow-x-auto rounded-lg border border-border bg-background">
        <Table className="min-w-[820px] text-xs">
          <TableHeader>
            <TableRow>
              <SortableHead label="渠道" sortKey="channel" activeKey={sortKey} dir={sortDir} onSort={toggleSort} />
              <TableHead className="hidden h-9 font-medium text-muted-foreground sm:table-cell">{"类型"}</TableHead>
              <TableHead className="h-9 font-medium text-muted-foreground">{"平台"}</TableHead>
              <SortableHead label="分组" sortKey="group" activeKey={sortKey} dir={sortDir} onSort={toggleSort} />
              <SortableHead label="倍率" sortKey="ratio" activeKey={sortKey} dir={sortDir} onSort={toggleSort} className="text-right [&>button]:justify-end" />
              <SortableHead label="更新" sortKey="updated" activeKey={sortKey} dir={sortDir} onSort={toggleSort} className="hidden text-right sm:table-cell" />
              <TableHead className="h-9 text-right font-medium text-muted-foreground">{"操作"}</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {loading ? (
              <TableStateRow colSpan={7} variant="loading" />
            ) : error ? (
              <TableStateRow colSpan={7} variant="error">
                {error}
              </TableStateRow>
            ) : filteredRows.length === 0 ? (
              <TableStateRow colSpan={7} variant="empty">
                {rows.length === 0 ? "暂无分组数据，先同步渠道以采集倍率。" : "没有匹配的分组。"}
              </TableStateRow>
            ) : (
              filteredRows.map((row) => (
                <TableRow key={row.key}>
                  <TableCell className="font-medium text-foreground">{row.channel.name}</TableCell>
                  <TableCell className="hidden sm:table-cell">
                    <ChannelTypeBadge type={row.channel.type} />
                  </TableCell>
                  <TableCell>
                    <div className="flex max-w-44 flex-wrap gap-1">
                      {row.platforms.map((platform) => (
                        <span
                          key={platform}
                          className={cn(
                            "inline-flex items-center gap-1 whitespace-nowrap rounded px-1.5 py-0.5 text-[10px] font-medium ring-1 ring-inset",
                            groupPlatformClassName[platform],
                          )}
                        >
                          <UpstreamPlatformIcon platform={platform} className="size-3" />
                          {upstreamPlatformLabel(platform)}
                        </span>
                      ))}
                    </div>
                  </TableCell>
                  <TableCell className="min-w-40 whitespace-normal sm:min-w-60">
                    <div>{row.rate.model_name}</div>
                    {row.rate.description ? (
                      <div className="mt-0.5 line-clamp-2 text-xs text-muted-foreground">
                        {row.rate.description}
                      </div>
                    ) : null}
                  </TableCell>
                  <TableCell className="text-right tabular-nums">
                    <span className={cn("rounded px-1.5 py-0.5 ring-1 ring-inset", ratioTone(row.rate.ratio))}>
                      {formatRatio(row.rate.ratio)}
                    </span>
                  </TableCell>
                  <TableCell className="hidden text-right text-muted-foreground sm:table-cell">
                    {relativeTime(row.rate.last_seen_at)}
                  </TableCell>
                  <TableCell className="text-right">
                    <DropdownMenu>
                      <DropdownMenuTrigger asChild>
                        <Button
                          type="button"
                          variant="ghost"
                          size="icon"
                          className="touch-manipulation"
                          aria-label="API Key 操作"
                          title="API Key 操作"
                        >
                          <KeyRound className="size-4" />
                        </Button>
                      </DropdownMenuTrigger>
                      <DropdownMenuContent
                        align="end"
                        sideOffset={6}
                        onCloseAutoFocus={(event) => event.preventDefault()}
                      >
                        <DropdownMenuItem className="cursor-pointer py-2" onSelect={() => openAPIKeyAction(row, "create")}>
                          <Plus className="size-4" />
                          新建到此分组
                        </DropdownMenuItem>
                        <DropdownMenuItem className="cursor-pointer py-2" onSelect={() => openAPIKeyAction(row, "migrate")}>
                          <ArrowRightLeft className="size-4" />
                          将现有 API Key 移到此分组
                        </DropdownMenuItem>
                      </DropdownMenuContent>
                    </DropdownMenu>
                  </TableCell>
                </TableRow>
              ))
            )}
          </TableBody>
        </Table>
      </div>

      <ChannelAPIKeysDialog
        open={apiKeyDialog != null}
        onOpenChange={(v) => {
          if (!v) setAPIKeyDialog(null)
        }}
        channel={apiKeyDialog?.channel ?? null}
        initialAction={apiKeyDialog?.initialAction}
      />
    </section>
  )
}
