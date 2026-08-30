import assert from "node:assert/strict"
import test from "node:test"
import { normalizeMonitorTimeline } from "./upstream-monitor-timeline"

test("keeps 60 newest samples and displays oldest to newest", () => {
  // Sub2API returns newest first.
  const input = Array.from({ length: 70 }, (_, index) => ({
    status: "operational",
    latency_ms: index,
    ping_latency_ms: null,
    checked_at: new Date(Date.UTC(2026, 7, 8, 5, 0) - index * 60_000).toISOString(),
  }))

  const result = normalizeMonitorTimeline(input)
  assert.equal(result.length, 60)
  assert.equal(result[0].checked_at, input[59].checked_at)
  assert.equal(result.at(-1)?.checked_at, input[0].checked_at)
})
