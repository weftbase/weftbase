// The workspace of a session and of a run, in a browser's place: the
// real routes and the real reads, on a server that answers from memory.
import { Outlet } from "@tanstack/react-router"
import {
  act,
  cleanup,
  fireEvent,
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

import runFail from "./fixtures/run-fail.json"
import step1 from "./fixtures/step-1.json"
import {
  at,
  browser,
  call,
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
    if (parts[4] === "steps") return stepsPage(all, url.searchParams)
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
    return steps[parts[1]] && stepsPage(steps[parts[1]], url.searchParams)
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

beforeAll(browser)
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
  read = serve(answer)
})
afterEach(() => {
  cleanup()
  localStorage.clear()
  vi.unstubAllGlobals()
})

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

it("says a step's error without the runtime's own number for the step", async () => {
  const raw = "weft: run failed at step 1: weft: over the limit"
  steps.k2 = [step(0), step(1, { status: "error", error: raw, tries: 1 })]
  docs["1"] = { ...step1, step: 1, tool_calls: [], attempts: [] }
  turns[1] = { ...turns[1], err: raw }
  issues = []
  await open("/sessions/s?turn=k2&step=1")
  await inspected(/over the limit/)
  expect(text(document.body)).toMatch(/2\.2.*over the limit/)
  expect(text(document.body)).not.toContain("run failed at step")
  // All of it is one click away.
  fireEvent.click(
    within(inspector()).getByRole("button", { name: "As recorded" })
  )
  expect(text(inspector())).toContain(raw)
})

it("says why a turn failed the same way, and keeps the whole text", async () => {
  await open("/sessions/s?turn=k2")
  await inspected(/boom/)
  expect(text(inspector())).not.toContain("run failed at step")
  fireEvent.click(
    within(inspector()).getByRole("button", { name: "As recorded" })
  )
  expect(text(inspector())).toContain("weft: run failed at step 1: boom")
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
  // A question takes no answer at once.
  await act(() => new Promise((r) => setTimeout(r, 520)))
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
  await open("/sessions", "grid")
  const table = await screen.findByRole("grid", { name: "Sessions" })
  await within(table).findByText("Hello")
  const [head, ...rows] = within(table)
    .getAllByRole("row")
    .map((r) =>
      Array.from(r.children)
        .filter((c) => c.getAttribute("role"))
        .map((c) => text(c as HTMLElement))
    )
  expect(head).toEqual([
    "Status",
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
  // A session is a conversation, not a job.
  expect(rows[0][0]).toBe("Answered")
  expect(rows[2][0]).toBe("Waiting")
  const dot = within(table).getAllByRole("img", { name: "Answered" })
  expect(dot).toHaveLength(3)
  expect(rows[0][1]).toMatch(/Returning the kettle.*My kettle leaks\./)
  expect(rows[2][1].match(/Same/g)).toHaveLength(1)
  expect(rows[3][1]).toMatch(/fork$/)
  expect(within(table).getByTitle("Fork of ses_a")).toBeTruthy()
  const pick = screen.getByRole("combobox", { name: /status/i })
  fireEvent.keyDown(pick, { key: "Enter" })
  const words = (await screen.findAllByRole("option")).map((o) => text(o))
  expect(words).toEqual(
    expect.arrayContaining(["Answered", "Working", "Waiting"])
  )
})

it("says of a session what its head says, and of a run what a run does", async () => {
  turns = [turn({ key: "k1", position: 1 })]
  issues = []
  await open("/sessions/s")
  await screen.findAllByText("Answered", { selector: "p" })
  expect(text(document.body)).toContain("Answered")
  expect(text(document.body)).not.toMatch(/succeeded/i)
  cleanup()
  turns = [turn({ key: "k1", position: 1, status: "running", finished: null })]
  await open("/sessions/s")
  await screen.findAllByText("Working")
  expect(text(document.body)).not.toMatch(/Running/)
  cleanup()
  runs.r1 = { status: "succeeded", steps: 0 }
  steps.r1 = []
  await open("/runs/r1")
  await screen.findAllByText("Succeeded")
})

it("shows a call the approvals of its own step", async () => {
  issues = []
  const held = {
    wait_id: "w1",
    call_id: "call_1",
    tool: "lookup_order",
    step: null,
    state: "denied",
    requested_at: at(5),
    closed_at: at(6),
    approvers_needed: 1,
    approvers_counted: 0,
    decisions: [],
  }
  turns = [turn({ waits: [held] as never })]
  steps.k1 = [
    step(0, { calls: [call("call_1")] }),
    step(1, { calls: [call("call_1")] }),
  ]
  await open("/sessions/s?turn=k1&step=0&call=call_1")
  await inspected("lookup_order")
  expect(text(inspector())).not.toMatch(/refused|denied/i)
})

it("opens a run whose records are gone, though the link names a step", async () => {
  runs = {
    gone: {
      status: "failed",
      steps: 0,
      ledger_only: true,
      holes: [],
      finished: at(9),
    },
  }
  await open("/runs/gone?step=0&call=c1")
  expect(
    await screen.findByText(/its records were deleted, or never arrived/)
  ).toBeTruthy()
  await inspected("This run")
  expect(document.body.textContent).not.toMatch(/not found|no such step/i)
})

it("keeps the list when it cannot be read again, and says so", async () => {
  sessions = [
    {
      session_id: "a",
      agent: "support",
      turns: 1,
      status: "succeeded",
      outcomes: ["succeeded"],
      title: "Returning the kettle",
      first_seen: at(0),
      last_seen: at(1),
      cost_usd: 0.01,
      cost_known: true,
      usage: { input_tokens: 1, output_tokens: 1 },
    },
  ] as Partial<SessionRow>[]
  const { again } = await open("/sessions", "grid")
  await screen.findByText("Returning the kettle")
  const works = fetch
  vi.stubGlobal("fetch", () => Promise.reject(new TypeError("Failed to fetch")))
  await again()
  await screen.findByText(
    /The sessions may be out of date: .* The server cannot be reached\./
  )
  expect(screen.getByText("Returning the kettle")).toBeTruthy()
  vi.stubGlobal("fetch", works)
  fireEvent.click(screen.getByRole("button", { name: "Try again" }))
  await waitFor(() => expect(screen.queryByText(/out of date/)).toBeNull())
})

it("does not call unrecorded what it could not read", async () => {
  turns = [turn({ key: "k1", steps: 1 })]
  steps = {
    k1: [
      step(0, { calls: [call("c1", { status: "error", result_line: null })] }),
    ],
  }
  const { search } = await (async () => {
    const works = fetch
    vi.stubGlobal("fetch", (u: string, init: RequestInit) =>
      /steps\/0(\?|$)/.test(u)
        ? Promise.reject(new TypeError("Failed to fetch"))
        : works(u, init)
    )
    return open("/sessions/s?turn=k1&step=0&call=c1")
  })()
  await inspected(/Error.*This could not be read\./)
  expect(text(inspector())).not.toMatch(/No result was recorded/)
  expect(search()).toMatchObject({ call: "c1" })
})

it("tells a call nobody decided in time from a refused one", async () => {
  turns = [turn({ key: "k1", steps: 1 })]
  steps = {
    k1: [
      step(0, {
        calls: [
          call("c1", {
            status: "denied",
            result_line: "DENIED: approval expired",
          }),
          call("c2", { status: "denied", result_line: "DENIED: too much" }),
        ],
      }),
    ],
  }
  await open("/sessions/s?turn=k1&step=0&call=c1")
  await inspected(/Not decided in time/)
  expect(text(inspector())).not.toMatch(/Refused/)
  cleanup()
  await open("/sessions/s?turn=k1&step=0&call=c2")
  await inspected(/Refused: too much/)
})
