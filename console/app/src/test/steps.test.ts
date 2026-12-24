// The window of a turn's steps: what is read, and what is kept.
import { QueryClient } from "@tanstack/react-query"
import { afterEach, describe, expect, it, vi } from "vitest"

import { api } from "@/lib/api/http"
import type { StepsQuery } from "@/lib/api/http"
import {
  growSteps,
  partOf,
  readSteps,
  refreshSteps,
  stepRequest,
  stepRequestBadge,
  stepsKey,
} from "@/lib/api/steps"
import type { StepsOf, StepsWindow } from "@/lib/api/steps"
import type { StepDoc, StepLine, StepLines } from "@/lib/api/types"

import step1 from "./fixtures/step-1.json"

const turn: StepsOf = { session: { session_id: "s" }, turn: "k" }

/** pageOf answers as the server does for a place of `total` steps. */
function pageOf(total: number, q: StepsQuery, status = "ok"): StepLines {
  const limit = q.limit ?? 100
  const from = q.tail ? Math.max(0, total - limit) : (q.from ?? 0)
  const steps = Array.from(
    { length: Math.max(0, Math.min(limit, total - from)) },
    (_, i) => ({ step: from + i, status, calls: [] }) as unknown as StepLine
  )
  return {
    total,
    prev_from: from > 0 ? Math.max(0, from - limit) : null,
    next_from: from + limit < total ? from + limit : null,
    steps,
  }
}

const span = (w: StepsWindow | StepLines | undefined) =>
  w && [w.steps[0].step, w.steps.at(-1)!.step, w.total]

afterEach(() => vi.restoreAllMocks())

describe("the window of a turn's steps", () => {
  const serve = (total: () => number) =>
    vi
      .spyOn(api, "turnSteps")
      .mockImplementation((_s, _k, q = {}) =>
        Promise.resolve(pageOf(total(), q))
      )

  it("opens a turn of 10,000 steps at its end, with one request", async () => {
    const read = serve(() => 10_000)
    const w = await refreshSteps(turn, () => undefined, { revision: "1" })
    expect(span(w)).toEqual([9900, 9999, 10_000])
    expect(read).toHaveBeenCalledTimes(1)
  })

  it("opens at the step a link names", async () => {
    serve(() => 10_000)
    const w = await refreshSteps(turn, () => undefined, {
      revision: "1",
      want: 5000,
    })
    expect(span(w)).toEqual([4980, 5079, 10_000])
  })

  it("reads the newest page only when the turn moves, and keeps the rest", async () => {
    let total = 150
    const read = serve(() => total)
    const qc = new QueryClient()
    const cached = () => qc.getQueryData<StepsWindow>(stepsKey(turn))
    const put = (w: StepsWindow) => qc.setQueryData(stepsKey(turn), w)
    put(await refreshSteps(turn, cached, { revision: "1" }))
    await growSteps(qc, turn, "earlier")
    expect(span(cached())).toEqual([0, 149, 150])
    expect(cached()!.prev).toBeNull()
    const early = cached()!.steps[3]
    read.mockClear()

    total = 170
    put(await refreshSteps(turn, cached, { revision: "2" }))
    expect(span(cached())).toEqual([0, 169, 170])
    expect(cached()!.steps[3]).toBe(early)
    expect(read.mock.calls.map((c) => c[2])).toEqual([
      { limit: 100, tail: true },
    ])
  })

  it("does not follow the end when the window is elsewhere", async () => {
    let total = 1000
    serve(() => total)
    let w = await refreshSteps(turn, () => undefined, {
      revision: "1",
      want: 300,
    })
    total = 1010
    w = await refreshSteps(turn, () => w, { revision: "2", want: 300 })
    expect(span(w)).toEqual([280, 379, 1010])
  })

  it("has no hole when more than a page arrived at once", async () => {
    let total = 100
    serve(() => total)
    let w = await refreshSteps(turn, () => undefined, { revision: "1" })
    total = 400
    w = await refreshSteps(turn, () => w, { revision: "2" })
    expect(span(w)).toEqual([300, 399, 400])
    expect(w.prev).toBe(200)
  })

  it("moves to a step outside it", async () => {
    serve(() => 1000)
    let w = await refreshSteps(turn, () => undefined, { revision: "1" })
    w = await refreshSteps(turn, () => w, { revision: "1", want: 10 })
    expect(span(w)).toEqual([0, 99, 1000])
  })
})

describe("runs that are one run to the reader", () => {
  // Waited after 2 steps, went on for 1, waited again, went on for 1.
  const runs = [
    { id: "a", before: 0 },
    { id: "b", before: 2 },
    { id: "c", before: 3 },
  ]
  const totals: Record<string, number> = { a: 2, b: 1, c: 1 }

  it("have their steps numbered through", async () => {
    vi.spyOn(api, "runSteps").mockImplementation((id, q = {}) =>
      Promise.resolve(pageOf(totals[id], q, id))
    )
    const all = await readSteps({ runs }, { tail: true })
    expect(all.steps.map((s) => [s.step, s.status])).toEqual([
      [0, "a"],
      [1, "a"],
      [2, "b"],
      [3, "c"],
    ])
    expect([all.total, all.prev_from, all.next_from]).toEqual([4, null, null])
    const middle = await readSteps({ runs }, { from: 1, limit: 2 })
    expect(middle.steps.map((s) => s.step)).toEqual([1, 2])
    expect([middle.prev_from, middle.next_from]).toEqual([0, 3])
  })

  it("say the span of a decided call once", async () => {
    vi.spyOn(api, "runSteps").mockImplementation((id, q = {}) =>
      Promise.resolve({
        ...pageOf(totals[id], q, id),
        // Both a run that waited and the one that went on have it.
        spans: ["decided", `own-${id}`].map((s) => ({ span_id: s })) as never,
      })
    )
    const all = await readSteps({ runs }, { tail: true })
    expect(all.spans?.map((s) => s.span_id).sort()).toEqual([
      "decided",
      "own-a",
      "own-b",
      "own-c",
    ])
  })

  it("map a step back to the run that took it", () => {
    expect([0, 1, 2, 3].map((n) => partOf(runs, n))).toEqual([
      { id: "a", step: 0 },
      { id: "a", step: 1 },
      { id: "b", step: 0 },
      { id: "c", step: 0 },
    ])
  })
})

describe("a step's request", () => {
  it("is the record when the server has one", () => {
    const s = step1 as unknown as StepDoc
    expect(stepRequest(s)?.step).toBe(1)
    expect(stepRequestBadge(s)).toBeUndefined()
  })
  it("is a badge when it has none", () => {
    // For a derived run, or a call whose record was never stored.
    const s = {
      request: { badge: "gap", reason: "no record was stored", fix: "…" },
    } as StepDoc
    expect(stepRequest(s)).toBeUndefined()
    expect(stepRequestBadge(s)?.badge).toBe("gap")
  })
})
