// What a session's own records say, where a reader looks for it: a
// version that took over, a compaction, calls allowed in advance, steps
// tried twice, a worker that was lost, and what is cut or missing.
import { Outlet } from "@tanstack/react-router"
import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react"
import { afterEach, beforeAll, beforeEach, expect, it, vi } from "vitest"

import { LivePill } from "@/components/console/status"
import type { ConversationTurn, SessionMark, StepLine } from "@/lib/api/types"

import runFail from "./fixtures/run-fail.json"
import step1 from "./fixtures/step-1.json"
import {
  at,
  browser,
  call,
  inspected,
  inspector,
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

let turns: ConversationTurn[]
let steps: Record<string, StepLine[]>
let docs: Record<string, object>
let facts: object
let read: string[]

function answer(url: URL): object | undefined {
  const p = url.pathname.replace("/v1/", "").split("/").map(decodeURIComponent)
  if (p[2] === "conversation")
    return {
      session_id: "s",
      agent: "desk",
      status: turns.at(-1)?.status,
      total_turns: turns.length,
      offset: 0,
      next_offset: null,
      session_marks: [],
      skipped_turns: [],
      turns,
    }
  if (p[2] === "issues") return { total: 0, issues: [] }
  if (p[0] === "sessions" && p.length === 2) return facts
  if (p[4] === "steps" && p[5] !== undefined)
    return {
      ...step1,
      ...docs[`${p[3]}/${p[5]}${url.search}`],
      step: Number(p[5]),
    }
  if (p[4] === "steps") return stepsPage(steps[p[3]] ?? [], url.searchParams)
  if (p[0] === "runs" && p.length === 2)
    return { ...runFail, children: [], holes: [], id: p[1] }
  return undefined
}

const mark = (over: Partial<SessionMark>): SessionMark => ({
  at: at(5),
  fact_at: at(5),
  record: "thread",
  kind: "label",
  event: "",
  lane: "other",
  turn_key: "k1",
  turn: 1,
  content_mark: "none",
  fields: {},
  ...over,
})

beforeAll(browser)
beforeEach(() => {
  turns = [turn({ key: "k1" }), turn({ key: "k2", position: 2, turn: 2 })]
  steps = { k1: [step(0), step(1)], k2: [step(0)] }
  docs = {}
  facts = {
    session_id: "s",
    agent: "desk",
    service: "shop-api",
    here: false,
    turns: 2,
    runs: 2,
    status: "succeeded",
    first_seen: at(0),
    last_seen: at(9),
    usage: { input_tokens: 10, output_tokens: 2 },
    cost_usd: 0.01,
    cost_known: true,
    delegated_sessions_usage: { input_tokens: 0, output_tokens: 0 },
    outcomes: ["succeeded", "succeeded"],
  }
  read = serve(answer)
})
afterEach(() => {
  cleanup()
  localStorage.clear()
  vi.unstubAllGlobals()
})

it("says Live only while something goes on, and always that it is down", () => {
  const shown = (
    state: "connecting" | "live" | "reconnecting",
    going: boolean
  ) => {
    const { container } = render(<LivePill state={state} going={going} />)
    const said = text(container)
    cleanup()
    return said
  }
  expect(shown("live", true)).toBe("Live")
  expect(shown("live", false)).toBe("")
  expect(shown("connecting", true)).toBe("")
  expect(shown("reconnecting", true)).toMatch(/not live.*connecting again/i)
  expect(shown("reconnecting", false)).toMatch(/not live/i)
})

it("gives a call that waits no duration", async () => {
  turns = [turn({ key: "k1", status: "waiting" })]
  steps.k1 = [
    step(0, {
      status: "waiting",
      calls: [
        call("c1", {
          status: "waiting",
          result_line: null,
          started: at(1),
          finished: at(1),
        }),
      ],
    }),
  ]
  await open("/sessions/s")
  const rows = await screen.findAllByRole("treeitem", { name: /Waits/ })
  expect(rows.length).toBeGreaterThan(0)
  for (const r of rows) expect(text(r)).not.toMatch(/\d+ ?ms/)
  const line = screen
    .getAllByRole("button")
    .find((b) => b.dataset.place?.includes('"c1"'))!
  expect(text(line)).not.toMatch(/\d+ ?ms/)
})

it("says in words that the worker was lost, never by the code", async () => {
  const err = "worker_lost: the worker disconnected: exit status 1"
  turns = [
    turn({ key: "k1", status: "failed", error_type: "worker_lost", err }),
  ]
  steps.k1 = [step(0, { status: "unknown" })]
  await open("/sessions/s?turn=k1")
  await screen.findByText(/^The worker was lost at step 1\.1\./)
  await inspected("the worker disconnected: exit status 1")
  expect(
    screen.getByText("No reply: the turn failed because its worker was lost.")
  ).toBeTruthy()
  expect(document.body.textContent).not.toMatch(/worker_lost/)
})

it("says where the session runs", async () => {
  await open("/sessions/s")
  const figures = await screen.findByRole("list", { name: "Figures" })
  await waitFor(() => expect(text(figures)).toContain("runs in shop-api"))
})

it("says that a version took over, and what of the prompt changed", async () => {
  const v = (n: number) => ({ id: `v_${n}`, number: n, labels: [] })
  steps = {
    k1: [step(0, { agent_version: v(1) }), step(1, { agent_version: v(1) })],
    k2: [step(0, { agent_version: v(2) })],
  }
  const prompt = (t: string) => ({
    request: { ...step1.request, prompt: { hash: t, text: t } },
  })
  docs = {
    "k1/1": prompt("You sell kettles.\nBe short."),
    "k2/0": prompt("You sell kettles.\nBe kind."),
  }
  await open("/sessions/s")
  const line = await screen.findByRole("button", {
    name: "Version 2 took over from version 1",
  })
  // It stands in the turn that the new one began.
  expect(line.closest("article")?.getAttribute("aria-label")).toBe("Turn 2")
  fireEvent.click(line)
  const diff = await screen.findByRole("list", {
    name: "What changed in the prompt",
  })
  expect(within(diff).getAllByRole("listitem").map(text)).toEqual([
    "You sell kettles.",
    "Removed: Be short.",
    "Added: Be kind.",
  ])
})

it("says nothing of versions that are the same, or not recorded", async () => {
  steps = {
    k1: [step(0), step(1, { manifest_hash: "m1", instructions_hash: "a" })],
    k2: [step(0, { manifest_hash: "m1", instructions_hash: "b" })],
  }
  await open("/sessions/s")
  await waitFor(() =>
    expect(screen.getAllByRole("button", { name: /^Step 2\.1/ })).toHaveLength(
      1
    )
  )
  expect(screen.queryByText(/took over|configuration changed/)).toBeNull()
})

it("leads from a compaction to what the model saw on each side of it", async () => {
  steps.k1 = [step(0), step(1, { started: at(6), finished: at(8) })]
  turns[0].marks = [
    mark({
      record: "compaction",
      kind: "compaction",
      fields: {
        messages_before: 17,
        messages_after: 2,
        tokens_before: 520,
        tokens_after: 96,
        reason: "manual",
        summarizer_model: { provider: "openai", name: "gpt-4o-mini" },
      },
    }),
  ]
  await open("/sessions/s")
  fireEvent.click(await screen.findByRole("button", { name: /compacted/ }))
  const said = document.body.textContent
  expect(said).toMatch(/Messages before\s*17/)
  expect(said).toMatch(/Reason\s*manual/)
  expect(said).toMatch(/What it removed is not reported by weft/)
  expect(screen.getByRole("button", { name: /before.*step 1\.1/ })).toBeTruthy()
  fireEvent.click(screen.getByRole("button", { name: /after.*step 1\.2/ }))
  await inspected(/Step 1\.2/)
  // What it saw is open, not only the step.
  expect(
    within(inspector())
      .getByRole("button", { name: /What the model saw/ })
      .getAttribute("aria-expanded")
  ).toBe("true")
})

it("lists the calls that were allowed in advance", async () => {
  const grant = (kind: string, fields: object, over = {}) =>
    mark({
      kind,
      fields: { grant_id: "g1", tool: "gift_wrap", ...fields },
      ...over,
    })
  turns[0].marks = [
    grant(
      "grant.mint",
      { max_uses: 2, args: 1, scope: "session" },
      { content: { who: "op_maria", reason: "free this month" } }
    ),
    grant("grant.use", { uses: 1, max_uses: 2 }),
    grant("grant.use", { uses: 2, max_uses: 2 }),
    grant("grant.expire", { uses: 2, max_uses: 2, reason: "max_uses" }),
    mark({
      kind: "grant.mint",
      fields: { grant_id: "g2", tool: "refund", args: 0, deny: true },
    }),
    mark({
      kind: "grant.revoke",
      fields: { grant_id: "g2", tool: "refund", uses: 0 },
    }),
  ]
  await open("/sessions/s")
  await inspected(/Decided in advance/)
  const said = text(inspector())
  expect(said).toMatch(
    /gift_wrap may run without asking.*by op_maria.*Used 2 of 2 times.*Used up/
  )
  expect(said).toMatch(
    /1 condition on the arguments, which weft does not report/
  )
  expect(said).toMatch(/refund is refused without asking.*Never used.*Revoked/)
})

it("opens each run that tried a step", async () => {
  steps.k1 = [step(0, { run_id: "r2", restarts: ["r1"] })]
  docs = {
    "k1/0": { turn: { key: "k1", turn: 1, step: 0, attempts: ["r1", "r2"] } },
    "k1/0?attempt=1": {
      run_id: "r1",
      step: 0,
      status: "running",
      attempts: [],
      tool_calls: [],
    },
  }
  await open("/sessions/s?turn=k1&step=0")
  await inspected("Step 1.1 was tried by 2 runs")
  expect(text(inspector())).toMatch(/Why is not recorded/)
  fireEvent.click(within(inspector()).getByRole("button", { name: /^Run 1/ }))
  await waitFor(() =>
    expect(read.some((u) => u.endsWith("steps/0?attempt=1"))).toBe(true)
  )
  await inspected(/It asked for no call/)
})

it("says of a result that it is not whole", async () => {
  steps.k1 = [step(0, { calls: [call("c1")] })]
  docs = {
    "k1/0": {
      tool_calls: [
        {
          call_id: "c1",
          name: "lookup_order",
          args: {},
          result: {
            content: "abc",
            is_error: false,
            bytes: 3,
            truncated: true,
          },
        },
      ],
    },
  }
  await open("/sessions/s?turn=k1&step=0&call=c1")
  await inspected(/This is not the whole result: it was cut/)
})
