import type { ReactNode } from "react"
import { channelTypeLabel } from "@/lib/format"
import { cn } from "@/lib/utils"

/**
 * ChannelTypeBadge 渠道类型角标，全站统一一种样式：
 *   newapi → 品牌色；其它类型（sub2api 等）默认天蓝，muted 时改用中性灰（适合弱化场景）。
 * 默认显示 channelTypeLabel(type)，也可传 children 自定义内容（配色仍按 type 区分）。
 */
export function ChannelTypeBadge({
  type,
  muted = false,
  className,
  children,
}: {
  type: string
  /** 非 newapi 类型改用中性灰配色。 */
  muted?: boolean
  className?: string
  children?: ReactNode
}) {
  return (
    <span
      className={cn(
        "inline-flex items-center rounded px-1.5 py-0.5 text-[10px] font-medium ring-1 ring-inset",
        type === "newapi"
          ? "bg-brand/10 text-brand ring-brand/20"
          : muted
            ? "bg-foreground/5 text-foreground ring-border"
            : "bg-sky-500/10 text-sky-700 ring-sky-500/25 dark:text-sky-300",
        className,
      )}
    >
      {children ?? channelTypeLabel(type)}
    </span>
  )
}
