// The workspace of a session and of a run, in a browser's place: the
// real routes and the real reads, on a server that answers from memory.
import { QueryClient } from "@tanstack/react-query"
import {
  Outlet,
  RouterProvider,
  createMemoryHistory,
  createRouter,
} from "@tanstack/react-router"
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react"
import { afterEach, beforeAll, beforeEach, expect, it, vi } from "vitest"

import type {
  CallLine,
  Conversation,
  ConversationTurn,
  Issue,
  RunDetail,
  SessionRow,
  StepLine,
} from "@/lib/api/types"
import { routeTree } from "@/routeTree.gen"

import failedDoc from "./fixtures/conversation-failed.json"
import runFail from "./fixtures/run-fail.json"
import step1 from "./fixtures/step-1.json"

vi.mock("@/components/ui/sonner", () => ({ Toaster: () => null }))
vi.mock("@/components/console/auth-gate", () => ({
  AuthGate: () => <Outlet />,
}))

const at = (s: number) => new Date(Date.UTC(2026, 0, 1, 0, 0, s)).toISOString()

const call = (id: string, over: Partial<CallLine> = {}): CallLine => ({
  call_id: id,
  name: "lookup_order",
  status: "ok",
  args: '{"order_id":"1042"}',
  args_bytes: 19,
  result_line: '{"status":"shipped"}',
  result_bytes: 20,
  started: at(1),
  finished: at(2),
  child: null,
  waits: [],
  ...over,
})
const step = (n: number, over: Partial<StepLine> = {}): StepLine => ({
  step: n,
  run_id: "r1",
  restarts: [],
  status: "ok",
  started: at(0),
  finished: at(2),
  latency_ms: 800,
  model: { requested: "gpt" },
  usage: { input_tokens: 10, output_tokens: 5 },
  cost_usd: 0.01,
  cost_known: true,
  tries: 1,
  issues: 0,
  text: null,
  text_bytes: 0,
  calls: [],
  ...over,
})
const turn = (over: Partial<ConversationTurn>): ConversationTurn => ({
  ...(failedDoc.turns[0] as unknown as ConversationTurn),
  key: "k1",
  position: 1,
  turn: 1,
  status: "succeeded",
  run_count: 1,
  first_run_id: "r1",
  last_run_id: "r1",
  steps: 2,
  issues: 0,
  input: "Where is my order?",
  input_known: true,
  reply: null,
  waits: [],
  waiting: undefined,
  marks: [],
  err: undefined,
  error_type: undefined,
  ...over,
})

/** What the server has. */
let turns: ConversationTurn[]
let sessions: Partial<SessionRow>[]
let steps: Record<string, StepLine[]>
let issues: Issue[]
let runs: Record<string, Partial<RunDetail>>
let docs: Record<string, object>
let conversation: Partial<Conversation>
/** The paths that were read. */
let read: string[]

const page = (all: StepLine[], q: URLSearchParams) => {
  const limit = Number(q.get("limit") ?? 100)
  const tool = q.get("tool")
  const from = q.has("tail")
    ? Math.max(0, all.length - limit)
    : Number(q.get("from") ?? 0)
  return {
    total: all.length,
    prev_from: from > 0 ? Math.max(0, from - limit) : null,
    next_from: from + limit < all.length ? from + limit : null,
    steps: tool
      ? all.filter((s) => s.calls.some((c) => c.name.includes(tool)))
      : all.slice(from, from + limit),
    spans: [],
  }
}

const stepDoc = (n: string) =>
  docs[n] ?? { ...step1, step: Number(n), tool_calls: [] }

function answer(url: URL): object | undefined {
  const path = url.pathname.replace("/v1/", "")
  const parts = path.split("/").map(decodeURIComponent)
  if (path.startsWith("approvals/")) return docs[path]
  if (path === "meta") return { principal: { kind: "local", id: "local" } }
  if (path.startsWith("sessions/s/turns/")) {
    const all = steps[parts[3]] ?? []
    if (parts[5] !== undefined) return stepDoc(parts[5])
    if (parts[4] === "steps") return page(all, url.searchParams)
    return { session_id: "s", turn: turns[0], nested: [], compactions: [] }
  }
  if (path === "sessions/s/conversation")
    return {
      session_id: "s",
      agent: "support",
      status: turns.at(-1)?.status,
      total_turns: turns.length,
      offset: 0,
      next_offset: null,
      session_marks: [],
      skipped_turns: [],
      turns,
      ...conversation,
    }
  if (path === "sessions")
    return { sessions, total: sessions.length, next_cursor: null }
  if (path === "sessions/s/issues") return { total: issues.length, issues }
  if (parts[0] === "runs" && parts[3] !== undefined) return stepDoc(parts[3])
  if (parts[0] === "runs" && parts[2] === "steps")
    return steps[parts[1]] && page(steps[parts[1]], url.searchParams)
  if (parts[0] === "runs" && parts.length === 2 && runs[parts[1]])
    return {
      ...runFail,
      children: [],
      session_id: undefined,
      parent_run_id: undefined,
      id: parts[1],
      ...runs[parts[1]],
    }
  return undefined
}

beforeAll(() => {
  // The page's own <html> is the browser's: here it would be in a <div>.
  routeTree.update({ shellComponent: undefined } as never)
  vi.stubGlobal("scrollTo", () => {})
  // A wide page: both sides are beside the conversation.
  Object.defineProperty(HTMLElement.prototype, "clientWidth", {
    configurable: true,
    value: 1400,
  })
})
beforeEach(() => {
  turns = [
    turn({ key: "k1", position: 1 }),
    turn({
      key: "k2",
      position: 2,
      turn: 2,
      status: "failed",
      input: "And the other one?",
      issues: 2,
      err: "weft: run failed at step 1: boom",
      first_run_id: "r2",
      last_run_id: "r2",
    }),
  ]
  steps = {
    k1: [step(0, { calls: [call("c1")] }), step(1, { text: "It shipped." })],
    k2: [
      step(0, {
        run_id: "r2",
        calls: [
          call("c2", {
            name: "pay_invoice",
            status: "unknown",
            started: null,
            finished: null,
            result_line: null,
            result_bytes: null,
          }),
        ],
      }),
      step(1, {
        run_id: "r2",
        status: "error",
        error: "openai: 503 try later",
      }),
    ],
  }
  sessions = []
  issues = [
    {
      kind: "unknown",
      turn_key: "k2",
      step: 0,
      call_id: "c2",
      tool: "pay_invoice",
    },
    { kind: "run_failed", turn_key: "k2", step: 1 },
  ] as Issue[]
  runs = { r1: {}, r2: {} }
  docs = {}
  conversation = {}
  read = []
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      disconnect() {}
    }
  )
  vi.stubGlobal(
    "fetch",
    vi.fn((input: string | URL | Request) => {
      const url = new URL(
        input instanceof Request ? input.url : input,
        "http://localhost"
      )
      // A stream stays open and says nothing.
      if (/\/(stream|events)$/.test(url.pathname)) return new Promise(() => {})
      read.push(url.pathname.replace("/v1/", "") + url.search)
      const body = answer(url)
      return Promise.resolve(
        new Response(
          JSON.stringify(
            body ?? { error: { code: "not_found", message: "x" } }
          ),
          { status: body ? 200 : 404 }
        )
      )
    })
  )
})
afterEach(() => {
  cleanup()
  localStorage.clear()
  vi.unstubAllGlobals()
})

async function open(path: string, shows = "tree") {
  const router = createRouter({
    routeTree,
    history: createMemoryHistory({ initialEntries: [path] }),
    context: {
      queryClient: new QueryClient({
        defaultOptions: { queries: { retry: false } },
      }),
    },
  })
  render(<RouterProvider router={router as never} />)
  await screen.findByRole(shows)
  return { router, search: () => router.state.location.search as object }
}
const key = (k: string) =>
  act(async () => {
    fireEvent.keyDown(document.activeElement ?? document.body, { key: k })
    await Promise.resolve()
  })
const inspector = () => screen.getByRole("region", { name: /^(Chosen:|This )/ })
/** Wait until the inspector says so. */
const inspected = (what: string | RegExp) =>
  waitFor(() => expect(text(inspector())).toMatch(what))
const text = (el: HTMLElement) => el.textContent.replace(/\s+/g, " ")

it("opens what the address names, again after a reload, and goes Back", async () => {
  const path = "/sessions/s?turn=k1&step=0&call=c1"
  const { router, search } = await open(path)
  await inspected("lookup_order")
  expect(
    screen.getByRole("treeitem", { selected: true }).textContent
  ).toContain("lookup_order")

  fireEvent.click(await screen.findByRole("button", { name: "Step 2.2" }))
  await inspected("Step 2.2")
  expect(search()).toEqual({ turn: "k2", step: 1 })
  // What was read of the page stays where it was: only the choice moves.
  act(() => router.history.back())
  await inspected("lookup_order")

  const { href } = router.state.location
  cleanup()
  await open(href)
  await inspected("lookup_order")
})

it("shows a run of a session on the session's page, at its step", async () => {
  runs.r2 = { session_id: "s", turn_key: "k2", first_step: 1, steps: 1 }
  const { router, search } = await open("/runs/r2")
  await inspected("Step 2.2")
  expect(router.state.location.pathname).toBe("/sessions/s")
  expect(search()).toEqual({ turn: "k2", step: 1 })
  // The run's own address is not left behind in the history.
  expect(router.history.length).toBe(1)
})

it("reads one page of the steps of a long turn", async () => {
  turns = [turn({ steps: 10_000 })]
  issues = []
  steps.k1 = Array.from({ length: 10_000 }, (_, n) =>
    step(n, { calls: [call(`c${n}`)] })
  )
  await open("/sessions/s")
  await screen.findByRole("button", { name: "Step 1.10000" })
  expect(read.filter((u) => u.includes("/steps"))).toEqual([
    "sessions/s/turns/k1/steps?limit=100&tail=1",
  ])
  expect(document.querySelectorAll("*").length).toBeLessThan(6000)
})

it("goes to a step by its number, of the turn it names", async () => {
  turns[1].steps = 1500
  steps.k2 = Array.from({ length: 1500 }, (_, n) => step(n))
  const { search } = await open("/sessions/s")
  const box = screen.getByRole("textbox", { name: /Find a step/ })
  const go = async (what: string) => {
    fireEvent.change(box, { target: { value: what } })
    await act(async () => {
      fireEvent.submit(box)
      await Promise.resolve()
    })
  }
  await go("1,200")
  await inspected("Step 2.1200")
  expect(search()).toEqual({ turn: "k2", step: 1199 })
  box.focus()
  await go("1.2")
  await inspected("Step 1.2")
  expect(search()).toEqual({ turn: "k1", step: 1 })
  // The box is the same one: the focus is still in it.
  expect(document.activeElement).toBe(box)
  await go("1.9")
  expect(screen.getByText(/There is no such step/)).toBeTruthy()
  expect(search()).toEqual({ turn: "k1", step: 1 })
})

it("shows a mark of a kind it does not know, and opens it", async () => {
  turns[0].marks = [
    {
      at: at(2),
      kind: "budget_raised",
      event: "weft.thread.budget_raised",
      record: "thread",
      turn_key: "k1",
      turn: 1,
      fields: { limit_usd: 5 },
    },
  ] as never
  await open("/sessions/s")
  const mark = await screen.findByRole("button", { name: /budget.raised/i })
  fireEvent.click(mark)
  expect(document.body.textContent).toMatch(/limit.usd/i)
})

it("says of an unknown call that it may have happened, and no more", async () => {
  const { search } = await open("/sessions/s?turn=k2&step=0&call=c2")
  const said = "No record that it started. It may have."
  await inspected(said)
  expect(text(inspector())).not.toMatch(/fail/i)
  const line = (await screen.findAllByRole("button")).find((b) =>
    b.dataset.place?.includes("c2")
  )!
  expect(text(line)).toContain(said)
  expect(text(line)).not.toMatch(/fail/i)
  expect(text(screen.getByRole("treeitem", { selected: true }))).toContain(
    "Not known"
  )
  expect(search()).toEqual({ turn: "k2", step: 0, call: "c2" })
})

it("says the failed step and its reason, and the keys go to each problem", async () => {
  const { search } = await open("/sessions/s")
  const head = await screen.findByRole("button", { name: "Go to step 2.2" })
  expect(screen.getByText("Failed at step 2.2")).toBeTruthy()
  expect(screen.getAllByText(/openai: 503 try later/).length).toBeGreaterThan(0)
  await key("n")
  await waitFor(() =>
    expect(search()).toEqual({ turn: "k2", step: 0, call: "c2" })
  )
  await key("n")
  await waitFor(() => expect(search()).toEqual({ turn: "k2", step: 1 }))
  await key("Escape")
  await waitFor(() => expect(search()).toEqual({}))
  // The answer to the button is in the inspector: the focus goes there.
  fireEvent.click(head)
  await inspected("Step 2.2")
  await waitFor(() =>
    expect(document.activeElement?.contains(inspector())).toBe(true)
  )
  // Closed again, the focus is on the step that was open.
  await key("Escape")
  await waitFor(() =>
    expect(document.activeElement?.getAttribute("aria-label")).toBe("Step 2.2")
  )
})

it("says what the attempts of a step got from the provider", async () => {
  docs["1"] = {
    ...step1,
    step: 1,
    status: "error",
    tool_calls: [],
    attempts: [
      {
        attempt: 1,
        model: "gpt",
        outcome: "error",
        http_status: 503,
        error: "the engine is overloaded",
      },
      {
        attempt: 2,
        model: "gpt",
        outcome: "error",
        http_status: 503,
        error: "503 openai: try later",
      },
    ],
  }
  await open("/sessions/s?turn=k2&step=1")
  await inspected(/the engine is overloaded/)
  expect(text(inspector())).toMatch(/HTTP 503[: ]+the engine is overloaded/)
  // A text that begins with the status does not say it twice.
  expect(text(inspector())).toContain("503 openai: try later")
  expect(text(inspector())).not.toContain("503 503")
})

it("says that the cost is not known", async () => {
  const unknown = { cost_usd: null, cost_known: false } as const
  turns = [turn({ ...unknown, cost_reason: "no price for acme-1" })]
  issues = []
  await open("/sessions/s")
  expect((await screen.findAllByText(/cost unknown/)).length).toBeGreaterThan(0)
  expect(document.body.textContent).not.toContain("$0")
})

it("says which marks and turns are missing", async () => {
  const note = "Turns 2 to 3 were not recorded."
  conversation = {
    marks_capped: true,
    skipped_turns: [{ turn: 2, to: 3, reason: "not_recorded", note }],
  }
  turns[1] = { ...turns[1], turn: 4 }
  await open("/sessions/s")
  const page_ = await screen.findByText(new RegExp(note))
  expect(page_).toBeTruthy()
  expect(screen.getByText(/more .*(marks|records)/i)).toBeTruthy()
})

it("waits for a decision: its arguments once, and the focus stays after it", async () => {
  const held = {
    approval_id: "a1",
    call_id: "c9",
    tool: "issue_refund",
    run_id: "r2",
    step: 1,
    state: "waiting",
    requested_at: at(5),
    args: { order_id: "1077" },
    args_sha256: "ab".repeat(32),
    approvers_needed: 1,
    decisions: [],
    answer: { here: true },
  }
  const approval = {
    id: "a1",
    run_id: "r2",
    call_id: "c9",
    agent: "support",
    tool: "issue_refund",
    args: held.args,
    args_sha256: held.args_sha256,
    status: "pending",
    requested_at: at(5),
    context: {
      session_id: "s",
      turn_key: "k2",
      position: 2,
      step: 1,
      input: "And the other one?",
      input_bytes: 18,
      text: "",
      text_bytes: 0,
      before: [],
      before_more: 0,
      tool_description: "Refund an order.",
      others: [],
      after: null,
    },
  }
  docs["approvals/a1"] = approval
  issues = []
  turns[1] = turn({
    key: "k2",
    position: 2,
    status: "waiting",
    finished: null,
    duration_ms: null,
    waits: [held] as never,
    waiting: { count: 1, oldest: at(5) },
    first_run_id: "r2",
    last_run_id: "r2",
  })
  const { args: _, ...bare } = held
  steps.k2 = [
    step(0, { calls: [call("c8")] }),
    step(1, {
      status: "waiting",
      calls: [
        call("c9", {
          name: "issue_refund",
          status: "waiting",
          args: '{"order_id":"1077"}',
          result_line: null,
          finished: null,
          waits: [bare] as never,
        }),
      ],
    }),
  ]
  const { router, search } = await open("/sessions/s")
  expect(
    await screen.findByText("Waits for your decision: issue_refund")
  ).toBeTruthy()
  await key("w")
  await waitFor(() =>
    expect(search()).toEqual({ turn: "k2", step: 1, call: "c9" })
  )
  const box = await within(inspector()).findByRole("region", {
    name: /issue_refund/,
  })
  expect(box.textContent).toContain("1077")
  // Once in the title and once in full: the input is not shown again.
  expect(text(inspector()).match(/1077/g)).toHaveLength(2)
  expect(inspector().textContent).not.toContain("not recorded")

  const sent: unknown[] = []
  const get = globalThis.fetch
  vi.stubGlobal("fetch", (u: string, init?: RequestInit) => {
    if (init?.method !== "POST") return get(u, init)
    sent.push(JSON.parse(String(init.body)))
    return Promise.resolve(
      new Response(JSON.stringify({ ...approval, status: "approved" }))
    )
  })
  await key("a")
  expect(sent).toEqual([])
  const yes = within(box).getByRole("button", { name: /^Yes, run it/ })
  expect(document.activeElement).toBe(yes)
  fireEvent.click(yes)
  await inspected(/Approved/)
  expect(sent).toEqual([{ decision: "approve", args_sha256: held.args_sha256 }])
  expect(inspector().contains(document.activeElement)).toBe(true)
  // The card is that call's, not the next one's.
  await act(() =>
    router.navigate({
      to: ".",
      search: { turn: "k2", step: 0, call: "c8" },
    } as never)
  )
  await inspected("lookup_order")
  expect(text(inspector())).not.toContain("issue_refund")
})

it("keeps the decided call on a run's page while the next run starts", async () => {
  const wait = {
    approval_id: "a1",
    call_id: "c9",
    tool: "issue_refund",
    run_id: "solo",
    step: 0,
    state: "waiting",
    args: { order_id: "1077" },
    args_sha256: "ab",
    approvers_needed: 1,
    decisions: [],
    answer: { here: true },
  }
  const refund = (over: Partial<CallLine>) =>
    step(0, { calls: [call("c9", { name: "issue_refund", ...over })] })
  const approval = {
    id: "a1",
    run_id: "solo",
    call_id: "c9",
    agent: "refunds",
    tool: "issue_refund",
    args: wait.args,
    args_sha256: "ab",
    status: "pending",
    requested_at: at(5),
  }
  issues = []
  docs["approvals/a1"] = approval
  runs = { solo: { status: "waiting", steps: 1, finished: null } }
  steps = { solo: [refund({ status: "waiting", waits: [wait] as never })] }
  const { router } = await open("/runs/solo?step=0&call=c9")
  await inspected("Refuse")
  // The run that goes on is in the ledger before any record of it is.
  const chain = {
    status: "running",
    runs: [{ id: "solo" }, { id: "next" }],
  } as never
  docs["approvals/a1"] = { ...approval, status: "approved", resumed_by: "next" }
  runs.solo = { ...runs.solo, status: "resumed", chain } as never
  runs.next = { status: "running", steps: 0, ledger_only: true, chain }
  steps.solo = [refund({ waits: [{ ...wait, state: "approved" }] as never })]
  const again = () =>
    act(async () => {
      await router.options.context.queryClient.invalidateQueries()
      await new Promise((r) => setTimeout(r, 50))
    })
  await again()
  await inspected(/Approved/)
  expect(screen.queryByText(/not found/)).toBeNull()
  runs.next = { status: "running", steps: 1, chain }
  steps.next = [step(0, { run_id: "next", text: "Refunded." })]
  await again()
  await waitFor(() => expect(document.body.textContent).toContain("Refunded."))
  expect(
    within(inspector()).getByRole("region", { name: /issue_refund/ })
  ).toBeTruthy()
})

it("says of a call that an app answers where that is, without buttons", async () => {
  issues = []
  const held = {
    wait_id: "w1",
    call_id: "c9",
    tool: "start_return",
    step: 0,
    state: "waiting",
    requested_at: at(5),
    approvers_needed: 1,
    approvers_counted: 0,
    decisions: [],
    answer: { here: false, reason: "The app answers it with weft." },
  }
  turns = [turn({ status: "waiting", finished: null, waits: [held] as never })]
  steps.k1 = [
    step(0, {
      status: "waiting",
      calls: [
        call("c9", { name: "start_return", status: "waiting", waits: [] }),
      ],
    }),
  ]
  await open("/sessions/s?turn=k1&step=0&call=c9")
  await inspected(/answered in its app, not here.*The app answers it with weft/)
  await key("a")
  expect(
    within(inspector()).queryByRole("button", { name: /Approve|Yes/ })
  ).toBeNull()
})

it("names the calls the timeline has no time of", async () => {
  steps.k1[0].calls[0] = call("c1", { started: null, finished: null })
  await open("/sessions/s?view=timeline&turn=k1")
  const note = await screen.findByText(/No time is recorded/)
  expect(text(note)).toContain("lookup_order 1.1")
})

it("shows a run of no session as one turn, its steps from 1", async () => {
  runs = {
    solo: { status: "failed", steps: 2, prompt_preview: "Refund it", err: "x" },
  }
  steps = {
    solo: [
      step(0, { calls: [call("c1")] }),
      step(1, { status: "error", error: "openai: 500" }),
    ],
  }
  const { router, search } = await open("/runs/solo")
  expect(await screen.findByText("Failed at step 2")).toBeTruthy()
  expect(screen.getAllByText("Refund it").length).toBeGreaterThan(0)
  await key("n")
  await waitFor(() => expect(search()).toEqual({ step: 1 }))
  expect(router.state.location.pathname).toBe("/runs/solo")
  await inspected("Step 2")
  await act(() => new Promise((r) => setTimeout(r, 100)))
  expect(read.filter((u) => u.startsWith("runs/solo/steps?"))).toHaveLength(1)
})

it("shows a queued run before anything of it is recorded", async () => {
  runs = {
    solo: {
      status: "queued",
      steps: 0,
      ledger_only: true,
      prompt_preview: "Refund it",
      finished: null,
      chain: undefined,
    },
  }
  await open("/runs/solo")
  expect(await screen.findByText("Waits for a worker")).toBeTruthy()
  expect(screen.queryByText("The run was not found")).toBeNull()
})

it("lets a queued turn be cancelled, and does not say it is at work", async () => {
  // The queue has the run; no record of it exists: its id is the key.
  turns = [
    turn({
      key: "r9",
      status: "queued",
      run_count: 0,
      steps: 0,
      first_run_id: null,
      last_run_id: null,
      finished: null,
      duration_ms: null,
      agent_version: { id: "v", number: 1, labels: [] },
    }),
  ]
  issues = []
  runs = { r9: { status: "queued", ledger_only: true, holes: [] } }
  await open("/sessions/s")
  expect(await screen.findByText("Waits for a worker")).toBeTruthy()
  expect(await screen.findByRole("button", { name: "Cancel" })).toBeTruthy()
  const figures = text(screen.getByRole("list", { name: "Figures" }))
  expect(figures).toMatch(/in the queue/)
  expect(figures).not.toMatch(/at work/)
})

it("does not say that a turn cancelled in the queue was at work", async () => {
  turns = [
    turn({ status: "cancelled", run_count: 0, steps: 0, duration_ms: 1650 }),
  ]
  issues = []
  await open("/sessions/s")
  const figures = await screen.findByRole("list", { name: "Figures" })
  expect(text(figures)).not.toMatch(/at work/)
})

it("gives / to the find box, also beside the Timeline's own search", async () => {
  // On screen, for the listeners that ask: jsdom has no layout.
  vi.spyOn(HTMLElement.prototype, "offsetParent", "get").mockReturnValue(
    document.body
  )
  await open("/sessions/s?view=timeline")
  expect(await screen.findByLabelText("Search steps")).toBeTruthy()
  fireEvent.keyDown(document.body, { key: "/" })
  await waitFor(() =>
    expect(document.activeElement).toBe(screen.getByLabelText(/^Find a step/))
  )
})

// ── The list of sessions ────────────────────────────────────────────

it("lists the sessions with where they run and what they are of", async () => {
  const row = (id: string, over: Partial<SessionRow>) => ({
    session_id: id,
    agent: "desk",
    here: false,
    turns: 2,
    status: "succeeded",
    outcomes: ["failed", "succeeded"],
    usage: { input_tokens: 1234, output_tokens: 1 },
    last_seen: at(1),
    ...over,
  })
  sessions = [
    row("a", {
      title: "Returning the kettle",
      first_prompt: "My kettle leaks.",
      service: "shop-app",
    }),
    row("b", { first_prompt: "Hello", here: true, service: "x" }),
    row("c", { title: "Same", first_prompt: "Same", status: "waiting" }),
    row("d", { title: "The other way", forked_from_session: "ses_a#12" }),
  ] as Partial<SessionRow>[]
  await open("/sessions", "table")
  const table = await screen.findByRole("table", { name: "Sessions" })
  await within(table).findByText("Hello")
  const [head, ...rows] = within(table)
    .getAllByRole("row")
    .map((r) =>
      Array.from(r.children)
        .filter((c) => c.getAttribute("role"))
        .map((c) => text(c as HTMLElement))
    )
  expect(head).toEqual([
    "State",
    "Session",
    "Agent",
    "Runs in",
    "Turns",
    "Cost",
    "Last activity",
  ])
  expect(rows.map((r) => r[3])).toEqual([
    "shop-app",
    "Weftbase",
    "an app",
    "an app",
  ])
  expect(rows[0][1]).toMatch(/Returning the kettle.*My kettle leaks\./)
  expect(rows[2][1].match(/Same/g)).toHaveLength(1)
  expect(rows[3][1]).toMatch(/fork of ses_a/)
})
