"use client"

import { ArrowUpRight, DollarSign, Layers, MessageSquare, Wallet } from "lucide-react"
import { Card } from "@/components/ui/card"
import { cn } from "@/lib/utils"
import {
  useDashboardSummary,
  useGatewayUsageStatsToday,
} from "@/lib/queries"
import { formatTokens, money } from "@/lib/format"
import type { LucideIcon } from "lucide-react"
import type { ReactNode } from "react"

interface Kpi {
  label: string
  value: ReactNode
  icon: LucideIcon
  iconBg: string
  iconColor: string
  footer: ReactNode
  emphasis?: "danger" | "warning"
}

export function KpiRow() {
  const summary = useDashboardSummary()
  const gatewayToday = useGatewayUsageStatsToday()

  const data = summary.data
  const total = data?.total_channels ?? 0
  const active = data?.active_channels ?? 0
  const failed = data?.failed_channels ?? 0
  const totalBalance = data?.total_balance ?? 0
  const todayTotalCost = data?.today_total_cost ?? 0
  const totalCost = data?.total_cost ?? 0
  const lowest = data?.lowest_balance ?? null

  // 今日变动数由 summary 直接下发（服务端 COUNT），不再拉 100 条变更记录前端过滤
  const todayChangeCount = data?.today_rate_change_count ?? 0

  const todayTokens = gatewayToday.data?.total_tokens ?? 0
  const todayInput = gatewayToday.data?.total_input_tokens ?? 0
  const todayOutput = gatewayToday.data?.total_output_tokens ?? 0

  const kpis: Kpi[] = [
    {
      label: "渠道状态",
      value: (
        <span>
          {active}
          <span className="mx-1 text-base font-normal text-muted-foreground sm:text-lg">{"/"}</span>
          <span className="text-base font-normal text-muted-foreground sm:text-lg">{total}</span>
        </span>
      ),
      icon: MessageSquare,
      iconBg: failed > 0 ? "bg-danger/10" : "bg-success/10",
      iconColor: failed > 0 ? "text-danger" : "text-success",
      footer: (
        <span className="text-muted-foreground">
          <span className="font-medium text-success">{active} 健康</span>
          {failed > 0 ? (
            <>
              {" · "}
              <span className="font-medium text-danger">{failed} 采集失败</span>
            </>
          ) : null}
        </span>
      ),
      emphasis: failed > 0 ? "danger" : undefined,
    },
    {
      label: "总余额",
      value: money(totalBalance),
      icon: DollarSign,
      iconBg: "bg-brand/10",
      iconColor: "text-brand",
      footer: lowest ? (
        <span className="text-pretty text-muted-foreground">
          {"最低："}
          <span className="font-medium text-foreground">{lowest.name}</span>
          {" "}
          <span className="text-warning">{money(lowest.balance)}</span>
        </span>
      ) : (
        <span className="text-muted-foreground">{"—"}</span>
      ),
    },
    {
      label: "今日总消费",
      value: money(todayTotalCost),
      icon: Wallet,
      iconBg: "bg-warning/10",
      iconColor: "text-warning",
      footer: (
        <span className="text-muted-foreground">
          {todayTotalCost > 0 ? "按实际扣费统计" : "今日暂无消费"}
        </span>
      ),
    },
    {
      label: "今日倍率变动",
      value: (
        <span className={cn(todayChangeCount > 0 ? "text-danger" : "text-foreground")}>
          {todayChangeCount}
        </span>
      ),
      icon: ArrowUpRight,
      iconBg: todayChangeCount > 0 ? "bg-danger/10" : "bg-muted",
      iconColor: todayChangeCount > 0 ? "text-danger" : "text-muted-foreground",
      footer: (
        <span className="text-muted-foreground">
          {todayChangeCount > 0 ? `检测到 ${todayChangeCount} 次变动` : "今日无变动"}
        </span>
      ),
      emphasis: todayChangeCount > 0 ? "warning" : undefined,
    },
    {
      label: "累计消费",
      value: money(totalCost),
      icon: DollarSign,
      iconBg: "bg-brand/10",
      iconColor: "text-brand",
      footer: (
        <span className="text-muted-foreground">
          {totalCost > 0 ? "全渠道累计实际扣费" : "暂无累计消费"}
        </span>
      ),
    },
    {
      label: "今日 Token",
      value: formatTokens(todayTokens),
      icon: Layers,
      iconBg: "bg-brand/10",
      iconColor: "text-brand",
      footer: (
        <span className="text-muted-foreground">
          {todayTokens > 0
            ? `输入: ${formatTokens(todayInput)} / 输出: ${formatTokens(todayOutput)}`
            : "网关今日暂无调用"}
        </span>
      ),
    },
  ]

  return (
    <div className="grid grid-cols-2 gap-2.5 sm:gap-3 lg:grid-cols-3 2xl:grid-cols-6">
      {kpis.map((k) => (
        <Card
          key={k.label}
          className={cn(
            "flex min-h-28 flex-row items-start justify-between gap-2 border border-border p-3 shadow-none sm:min-h-32 sm:p-4",
            k.emphasis === "danger" && "border-danger/35 bg-danger/[0.025]",
            k.emphasis === "warning" && "border-warning/35 bg-warning/[0.025]",
          )}
        >
          <div className="flex min-w-0 flex-col">
            <span className="text-xs text-muted-foreground">{k.label}</span>
            <p className="mt-1 text-xl font-bold tracking-tight text-foreground tabular-nums sm:text-2xl">{k.value}</p>
            <p className="mt-1 min-w-0 text-xs leading-4" title={typeof k.footer === "string" ? k.footer : undefined}>
              {k.footer}
            </p>
          </div>
          <span className={cn("hidden size-9 shrink-0 items-center justify-center rounded-lg min-[430px]:flex sm:size-10", k.iconBg)}>
            <k.icon className={cn("size-5", k.iconColor)} />
          </span>
        </Card>
      ))}
    </div>
  )
}
