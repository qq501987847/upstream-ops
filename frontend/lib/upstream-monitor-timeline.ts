import type { UpstreamMonitorTimelinePoint } from "./api-types"

// 当前页面行为抽成纯函数，便于锁定采样窗口与时间方向。
export function normalizeMonitorTimeline(
  timeline: UpstreamMonitorTimelinePoint[],
): UpstreamMonitorTimelinePoint[] {
  // 上游当前按“最新 → 最旧”返回，但这里不依赖该隐含约定：统一按绝对
  // 时间升序，再保留最新 60 点，保证视觉方向始终是左旧右新。
  return timeline
    .slice()
    .sort((a, b) => Date.parse(a.checked_at) - Date.parse(b.checked_at))
    .slice(-60)
}
