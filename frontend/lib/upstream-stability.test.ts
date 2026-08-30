import assert from "node:assert/strict"
import test from "node:test"

import type { UpstreamMonitorItem } from "./api-types"
import { isStableMonitor, monitorFreshness } from "./upstream-stability"

function monitor(overrides: Partial<UpstreamMonitorItem> = {}): UpstreamMonitorItem {
  return {
    id: 1,
    name: "OpenAI Pro",
    provider: "openai",
    group_name: "",
    primary_model: "gpt-5",
    primary_status: "operational",
    primary_latency_ms: 800,
    primary_ping_latency_ms: 30,
    availability_7d: 99.9,
    extra_models: [],
    timeline: [],
    ...overrides,
  }
}

function timeline(latest: number, interval = 5 * 60_000, count = 5) {
  return Array.from({ length: count }, (_, index) => ({
    status: "operational",
    latency_ms: 800,
    ping_latency_ms: 30,
    checked_at: new Date(latest - (count - index - 1) * interval).toISOString(),
  }))
}

test("uses adaptive freshness and rejects stale samples", () => {
  const now = Date.UTC(2026, 7, 8, 8)
  const fresh = monitor({ timeline: timeline(now - 10 * 60_000) })
  const stale = monitor({ timeline: timeline(now - 16 * 60_000) })

  assert.equal(monitorFreshness(fresh, now).staleAfterMs, 15 * 60_000)
  assert.equal(monitorFreshness(fresh, now).fresh, true)
  assert.equal(monitorFreshness(stale, now).reason, "stale")
})

test("requires enough samples, healthy current status, and threshold", () => {
  const now = Date.UTC(2026, 7, 8, 8)
  assert.equal(isStableMonitor(monitor({ timeline: timeline(now, 60_000, 2) }), 99, now), false)
  assert.equal(isStableMonitor(monitor({ timeline: timeline(now), primary_status: "failed" }), 99, now), false)
  assert.equal(isStableMonitor(monitor({ timeline: timeline(now), availability_7d: 98.99 }), 99, now), false)
  assert.equal(isStableMonitor(monitor({ timeline: timeline(now) }), 99, now), true)
})
