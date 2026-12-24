// The records of a session: each one is reached, in the order they were
// written, and every field of one is shown.
import { Outlet } from "@tanstack/react-router"
import {
  act,
  cleanup,
  fireEvent,
  screen,
  waitFor,
} from "@testing-library/react"
import { afterEach, beforeAll, beforeEach, expect, it, vi } from "vitest"

import type { ConversationTurn, SessionMark } from "@/lib/api/types"

import {
  at,
  browser,
  inspected,
  inspector,
  key,
  open,
  serve,
  step,
  stepsPage,
  text,
  turn,
} from "./page"

vi.mock("@/components/ui/sonner", () => ({ Toaster: () => null }))
vi.mock("@/components/console/auth-gate", () => ({
  AuthGate: () => <Outlet />,
}))

const mark = (n: number, over: Partial<SessionMark> = {}): SessionMark => ({
  at: at(n),
  fact_at: at(n),
  record: "thread",
  kind: "label",
  event: "weft.thread.label",
  lane: "branch_fork",
  turn_key: "k1",
  turn: 1,
  entry: `e${n}`,
  content_mark: "none",
  fields: { name: `mark ${n}` },
  ...over,
})

let marks: SessionMark[]
let turns: ConversationTurn[]
let read: string[]

function answer(url: URL): object | undefined {
  const p = url.pathname.replace("/v1/", "").split("/").map(decodeURIComponent)
  const q = url.searchParams
  if (p[2] === "entries") {
    const from = Number(q.get("offset") ?? 0)
    const limit = Number(q.get("limit"))
    const entries = marks.slice(from, from + limit)
    const next = from + entries.length
    return {
      session_id: "s",
      entries,
      total: marks.length,
      offset: from,
      next_offset: next < marks.length ? next : null,
      holes: [],
    }
  }
  if (p[2] === "conversation")
    return {
      session_id: "s",
      agent: "desk",
      status: "succeeded",
      total_turns: turns.length,
      offset: 0,
      next_offset: null,
      session_marks: [],
      skipped_turns: [],
      turns,
    }
  if (p[2] === "issues") return { total: 0, issues: [] }
  if (p[4] === "steps") return stepsPage([step(0)], q)
  return undefined
}

beforeAll(browser)
beforeEach(() => {
  turns = [turn({})]
  marks = Array.from({ length: 450 }, (_, n) => mark(n))
  read = serve(answer)
})
afterEach(() => {
  cleanup()
  localStorage.clear()
  vi.unstubAllGlobals()
})

const RECORDS = "/sessions/s?view=records"
const rows = () => screen.getAllByRole("row").slice(1)
const more = () => screen.queryByRole("button", { name: /^Show .* more/ })

it("reaches every record, each once, a page at a time", async () => {
  await open(RECORDS, "grid")
  await waitFor(() => expect(rows()).toHaveLength(200))
  expect(screen.getByText("200 of 450")).toBeTruthy()
  while (more()) {
    const n = rows().length
    fireEvent.click(more()!)
    await waitFor(() => expect(rows().length).toBeGreaterThan(n))
  }
  expect(rows()).toHaveLength(450)
  expect(new Set(rows().map(text)).size).toBe(450)
  // A tick may read the newest of them again.
  expect(new Set(read.filter((u) => /entries/.test(u)))).toEqual(
    new Set(
      [0, 200, 400].map((n) => `sessions/s/entries?offset=${n}&limit=200`)
    )
  )
  // The button went with the last page: the focus is on what it brought.
  expect(document.activeElement).toBe(rows()[400])
})

it("shows every field of the record that is chosen, also after a reload", async () => {
  marks = [
    mark(0),
    mark(1, {
      kind: "order.hold",
      event: "weft.thread.order.hold",
      lane: "other",
      entry: undefined,
      fields: { order_id: "1042", until: "2026-11-09" },
    }),
  ]
  const { router, search } = await open(RECORDS, "grid")
  await waitFor(() => expect(rows()).toHaveLength(2))
  expect(text(rows()[1])).toMatch(/order\.hold.*does not know/)
  screen.getByRole("grid").focus()
  await key("ArrowDown")
  await key("Enter")
  await inspected(/order id\s*1042.*until\s*2026-11-09/i)
  expect(text(inspector())).toMatch(/does not know/)
  expect(search()).toEqual({ view: "records", record: 1 })
  expect(document.activeElement).toBe(rows()[1])
  const { href } = router.state.location
  cleanup()
  await open(href, "grid")
  await inspected(/1042/)
})

it("shows a record a link names that is on no page read yet", async () => {
  await open(`${RECORDS}&record=430`, "grid")
  await inspected(/mark 430/)
})

it("says of a record what was removed from it", async () => {
  marks = [
    mark(0, {
      kind: "receipt",
      content_mark: "stripped",
      fields: { input: "steer", state: "delivered" },
    }),
  ]
  await open(`${RECORDS}&record=0`, "grid")
  await waitFor(() =>
    expect(text(rows()[0])).toMatch(/content was removed before it got here/)
  )
  await inspected(/removed before it got here/)
})

it("reads the newest page only when something is added", async () => {
  const { router } = await open(RECORDS, "grid")
  await waitFor(() => expect(rows()).toHaveLength(200))
  fireEvent.click(more()!)
  await waitFor(() => expect(rows()).toHaveLength(400))
  const before = read.length
  marks = [...marks, mark(450)]
  await act(async () => {
    await router.options.context.queryClient.invalidateQueries({
      queryKey: ["session"],
    })
  })
  await screen.findByText("400 of 451")
  expect(read.slice(before).filter((u) => /entries/.test(u))).toEqual([
    "sessions/s/entries?offset=200&limit=200",
  ])
  // One that comes in the middle moves every record after it.
  marks = [marks[0], mark(1000), ...marks.slice(1)]
  await act(async () => {
    await router.options.context.queryClient.invalidateQueries({
      queryKey: ["session"],
    })
  })
  await waitFor(() => expect(text(rows()[1])).toMatch(/mark 1000/))
  expect(new Set(rows().map(text)).size).toBe(400)
})

it("says where the records of a session are that has none of its own", async () => {
  marks = []
  await open(RECORDS)
  expect(await screen.findByText(/No records of its own/)).toBeTruthy()
})

it("names the step of a record's own call, not of another with its id", async () => {
  const held = (wait_id: string | undefined, step: number) => ({
    wait_id,
    call_id: "call_1",
    tool: "pay",
    step,
    state: "approved",
    approvers_counted: 1,
    decisions: [],
  })
  turns = [turn({ waits: [held("w1", 0), held("w2", 2)] as never })]
  const asked = (n: number, kind: string, fields: object) =>
    mark(n, { kind, fields: { call_id: "call_1", ...fields } })
  marks = [
    asked(0, "approval.request", { wait_id: "w1" }),
    asked(1, "approval.request", { wait_id: "w2" }),
    // No record says which of the two it is.
    asked(2, "approval.request", {}),
    asked(3, "subagent.call", { child_session: "h" }),
  ]
  await open(RECORDS, "grid")
  await waitFor(() => expect(rows()).toHaveLength(4))
  const places = rows().map((r) =>
    text(r.querySelectorAll<HTMLElement>("[role=gridcell]")[1])
  )
  expect(places).toEqual(["1.1", "1.3", "1", "1"])
})
