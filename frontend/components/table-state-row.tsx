import type { ReactNode } from "react"
import { Loader2 } from "lucide-react"
import { TableCell, TableRow } from "@/components/ui/table"
import { cn } from "@/lib/utils"

/**
 * TableStateRow 表格的加载 / 错误 / 空态占位行：
 * 用 colSpan 铺满整行、内容居中，三种状态与分组页原实现保持同一套样式。
 *   loading → 转圈 + "加载中…"（可用 children 覆盖文案）
 *   error   → 红色错误文案
 *   empty   → 灰色提示文案
 */
export function TableStateRow({
  colSpan,
  variant,
  className,
  children,
}: {
  colSpan: number
  variant: "loading" | "error" | "empty"
  className?: string
  children?: ReactNode
}) {
  return (
    <TableRow>
      <TableCell
        colSpan={colSpan}
        className={cn(
          "h-28 text-center",
          variant === "error" ? "text-danger" : "text-muted-foreground",
          className,
        )}
      >
        {variant === "loading" ? (
          children ?? (
            <>
              <Loader2 className="mx-auto mb-2 size-4 animate-spin" />
              {"加载中…"}
            </>
          )
        ) : (
          children
        )}
      </TableCell>
    </TableRow>
  )
}
