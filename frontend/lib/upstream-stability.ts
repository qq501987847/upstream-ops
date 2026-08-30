import type { UpstreamMonitorItem } from "./api-types"
import { normalizeMonitorTimeline } from "./upstream-monitor-timeline"

export type MonitorHealth = "ok" | "warn" | "bad" | "unknown"

export function monitorHealth(status: string): MonitorHealth {
  switch (status.trim().toLowerCase()) {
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

export interface MonitorFreshness {
  latestAt: number
  staleAfterMs: number
  sampleCount: number
  fresh: boolean
  reason: "fresh" | "insufficient" | "stale" | "future"
}

export function monitorFreshness(item: UpstreamMonitorItem, now = Date.now()): MonitorFreshness {
  const timeline = normalizeMonitorTimeline(item.timeline ?? [])
  const timestamps = timeline
    .map((point) => Date.parse(point.checked_at))
    .filter(Number.isFinite)
  const latestAt = timestamps.at(-1) ?? 0

  if (timestamps.length < 3) {
    return { latestAt, staleAfterMs: 0, sampleCount: timestamps.length, fresh: false, reason: "insufficient" }
  }

  const recent = timestamps.slice(-11)
  const intervals = recent
    .slice(1)
    .map((timestamp, index) => timestamp - recent[index])
    .filter((interval) => interval > 0)
    .sort((a, b) => a - b)
  if (intervals.length < 2) {
    return { latestAt, staleAfterMs: 0, sampleCount: timestamps.length, fresh: false, reason: "insufficient" }
  }

  const middle = Math.floor(intervals.length / 2)
  const median = intervals.length % 2 === 0
    ? (intervals[middle - 1] + intervals[middle]) / 2
    : intervals[middle]
  const staleAfterMs = Math.min(6 * 60 * 60_000, Math.max(15 * 60_000, median * 3))
  if (latestAt > now + 5 * 60_000) {
    return { latestAt, staleAfterMs, sampleCount: timestamps.length, fresh: false, reason: "future" }
  }
  const fresh = now - latestAt <= staleAfterMs
  return { latestAt, staleAfterMs, sampleCount: timestamps.length, fresh, reason: fresh ? "fresh" : "stale" }
}

export function isStableMonitor(item: UpstreamMonitorItem, threshold: number, now = Date.now()) {
  return monitorHealth(item.primary_status) === "ok" &&
    item.availability_7d >= threshold &&
    monitorFreshness(item, now).fresh
}
