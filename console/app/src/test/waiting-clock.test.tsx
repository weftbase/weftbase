// A run waiting on a person: nothing reports, yet the wait goes on.
// Its row's label and the elapsed time must follow the clock, every
// tick, without a refetch.
import { act, cleanup, render, screen } from "@testing-library/react"
import { afterEach, beforeAll, beforeEach, expect, it, vi } from "vitest"

import {
  TraceWaterfall,
  useTraceView,
} from "@/components/console/trace-waterfall"
import type { TraceInput } from "@/components/console/trace-waterfall"
import type { Span } from "@/lib/api/types"

const T0 = Date.parse("2026-01-01T00:00:00Z")
const at = (ms: number) => new Date(T0 + ms).toISOString()
const span = (
  id: string,
  parent: string,
  op: string,
  a: number,
  b: number,
  extra: Record<string, unknown> = {}
): Span => ({
  trace_id: "t",
  span_id: id,
  parent_span_id: parent,
  name: op,
  kind: "internal",
  start: at(a),
  end: at(b),
  status: "ok",
  status_message: "",
  service: "svc",
  attrs: { "gen_ai.operation.name": op, ...extra },
  events: [],
  run_id: "r",
})
const spans = [
  span("a", "", "invoke_agent", 0, 1000, { "gen_ai.agent.name": "refunds" }),
  span("b", "a", "chat", 0, 800, { "weft.step.index": 0 }),
  span("w", "a", "execute_tool", 900, 1000, {
    "gen_ai.tool.name": "issue_refund",
    "weft.step.index": 0,
    "weft.tool.pending": true,
  }),
]
// Parked: the run is over, its wait is not (to: null), nothing runs.
const input: TraceInput = {
  spans,
  rootRunId: "r",
  waits: [{ run: "r", from: T0 + 1000, to: null }],
  running: false,
}

function Page() {
  const view = useTraceView(input)
  return (
    <>
      <output data-testid="elapsed">{view.stats.elapsed}</output>
      <output data-testid="ticking">{String(view.ticking)}</output>
      <TraceWaterfall view={view} selected="w" />
    </>
  )
}

beforeAll(() => {
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      disconnect() {}
      unobserve() {}
    }
  )
})
beforeEach(() => {
  vi.useFakeTimers()
  // 12.5 s after the pending call started (the row starts with it).
  vi.setSystemTime(T0 + 13_400)
})
afterEach(() => {
  cleanup()
  vi.useRealTimers()
})

it("ticks the wait's row and the elapsed time while it waits", async () => {
  render(<Page />)
  const row = () => screen.getByRole("treeitem", { selected: true }).textContent
  const elapsed = () => Number(screen.getByTestId("elapsed").textContent)
  expect(row()).toContain("waiting 12.5s")
  const e0 = elapsed()
  expect(screen.getByTestId("ticking").textContent).toBe("true")
  await act(async () => {
    await vi.advanceTimersByTimeAsync(5000)
  })
  expect(row()).toContain("waiting 17.5s")
  expect(elapsed() - e0).toBeGreaterThanOrEqual(4800)
})
