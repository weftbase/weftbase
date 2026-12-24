// Deciding a call: the approvals page and its card, with the real routes
// and the real reads, on a server that answers from memory.
import { QueryClient } from "@tanstack/react-query"
import {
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

import type { HubHandlers } from "@/lib/api/hub"
import type {
  AppWait,
  Approval,
  ApprovalContext,
  CallLine,
  OutboxEvent,
  RunFrame,
  StepLine,
} from "@/lib/api/types"
import { routeTree } from "@/routeTree.gen"

vi.mock("@/components/ui/sonner", () => ({ Toaster: () => null }))
vi.mock("@/components/console/auth-gate", async () => {
  const { AppShell } = await import("@/components/console/app-shell")
  return { AuthGate: () => <AppShell meta={meta() as never} /> }
})
const hub = vi.hoisted(() => ({
  approvals: new Set<unknown>(),
  runs: new Set<unknown>(),
}))
vi.mock("@/lib/api/hub", () => {
  const on = (set: Set<unknown>) => (h: unknown) => {
    set.add(h)
    return () => set.delete(h)
  }
  return {
    subscribeApprovals: on(hub.approvals),
    subscribeRuns: on(hub.runs),
    subscribeRunEvents: () => () => {},
    subscribeSession: () => () => {},
  }
})

const sha = (id: string) => `${id}-hash`
const ask = (id: string, over: Partial<Approval> = {}): Approval => ({
  id,
  object: "approval",
  tenant_id: "t",
  run_id: `run_${id}`,
  call_id: `call_${id}`,
  agent: "refunds",
  agent_version: { id: "agv_1", number: 1, labels: ["prod"] },
  tool: "issue_refund",
  args: { order_id: id, amount_usd: 129 },
  args_sha256: sha(id),
  status: "pending",
  requested_at: new Date(Date.now() - 60_000).toISOString(),
  ...over,
})
const call = (over: Partial<CallLine> = {}): CallLine => ({
  call_id: "c0",
  name: "lookup_order",
  status: "ok",
  args: '{"order_id":"1077"}',
  args_bytes: 19,
  result_line: '{"status":"delivered"}',
  result_bytes: 22,
  started: "2026-01-01T00:00:00Z",
  finished: "2026-01-01T00:00:01Z",
  child: null,
  waits: [],
  ...over,
})
const line = (step: number, calls: CallLine[]): StepLine => ({
  step,
  run_id: "run_1",
  restarts: [],
  status: "ok",
  started: null,
  finished: null,
  latency_ms: null,
  model: { requested: "m" },
  usage: { input_tokens: 0, output_tokens: 0 },
  cost_usd: 0,
  cost_known: true,
  tries: 1,
  issues: 0,
  text: null,
  text_bytes: 0,
  calls,
})
const context = (over: Partial<ApprovalContext> = {}): ApprovalContext => ({
  session_id: "s",
  turn_key: "k",
  position: 2,
  step: 1,
  input: "I was charged twice for order 1077.",
  input_bytes: 35,
  text: "The second payment is a duplicate.",
  text_bytes: 34,
  before: [line(0, [call()])],
  before_more: 0,
  tool_description: "Refund an order to its payment method.",
  others: [],
  after: null,
  ...over,
})
const appWait = (over: Partial<AppWait> = {}): AppWait => ({
  session_id: "s_app",
  namespace: "storefront",
  turn_key: "k9",
  position: 2,
  agent: "desk",
  service: "shop-app",
  wait: {
    wait_id: "w1",
    call_id: "c9",
    tool: "start_return",
    step: 0,
    state: "waiting",
    requested_at: "2026-01-01T00:00:00Z",
    approvers_needed: 1,
    approvers_counted: 0,
    decisions: [],
    answer: { here: false, reason: "The app answers it with weft." },
  },
  ...over,
})

/** What the server has. */
let all: Approval[]
let contexts: Record<string, Partial<ApprovalContext>>
let appWaits: AppWait[]
let projectKey: boolean
/** The ids whose document is held back, and those it fails for. */
let slow: Map<string, () => void>
let broken: Set<string>
/** How the server answers a decision; undefined: it takes it. */
let refusal: (() => Promise<Response>) | undefined
/** What comes instead of an approval's document. */
let unread: (() => Promise<Response>) | undefined
let read: string[]
let sent: { path: string; body: Record<string, unknown> }[]
/** How far the server's clock is from this computer's; undefined: its
 * answers do not say what time it is. */
let ahead: number | undefined

const meta = () => ({
  principal: {
    kind: "operator",
    id: "operator",
    scope: { project: "shop", env: "live", tenant: "t" },
    all_tenants: projectKey,
  },
})
const json = (body: unknown, status = 200) =>
  Promise.resolve(
    new Response(JSON.stringify(body), {
      status,
      headers:
        ahead === undefined
          ? undefined
          : { Date: new Date(Date.now() + ahead).toUTCString() },
    })
  )
const error = (status: number, code: string) =>
  json({ error: { code, message: code } }, status)
const OUTCOME = {
  approve: "approved",
  deny: "denied",
  resolve: "resolved",
} as const

function answer(url: URL, init?: RequestInit): Promise<Response> {
  const path = url.pathname.replace("/v1/", "")
  const q = url.searchParams
  if (path === "meta") return json(meta())
  if (path === "approvals") {
    if (q.get("include") === "app") {
      if (!projectKey) return error(403, "forbidden")
      return json({
        approvals: [],
        total: 0,
        pending: 0,
        next_offset: null,
        app_waits: appWaits,
      })
    }
    const status = q.get("status")
    const rows = all.filter((a) =>
      status === "pending"
        ? a.status === "pending"
        : status === "decided"
          ? a.status !== "pending"
          : !status || a.status === status
    )
    const from = Number(q.get("offset") ?? 0)
    const to = from + Number(q.get("limit") ?? 100)
    return json({
      approvals: rows.slice(from, to),
      total: rows.length,
      pending: all.filter((a) => a.status === "pending").length,
      next_offset: to < rows.length ? to : null,
    })
  }
  const [, id, act_] = path.split("/")
  const a = all.find((x) => x.id === id)
  if (path.startsWith("approvals/") && a && act_ === "decision") {
    const body = JSON.parse(String(init?.body)) as Record<string, unknown>
    sent.push({ path, body })
    if (refusal) return refusal()
    Object.assign(a, {
      status: OUTCOME[body.decision as keyof typeof OUTCOME],
      decided_at: new Date().toISOString(),
      actor: { kind: "operator", id: "operator" },
      reason: body.reason,
      content: body.content,
    })
    return json(a)
  }
  if (path.startsWith("approvals/") && a) {
    if (unread) return unread()
    if (broken.has(id)) return error(503, "unavailable")
    const doc = () => json({ ...a, context: context(contexts[id]) })
    if (!slow.has(id)) return doc()
    const earlier = slow.get(id)
    return new Promise((r) =>
      slow.set(id, () => {
        earlier?.()
        r(doc())
      })
    )
  }
  if (path === "agents/summary") return json({ agents: [] })
  if (path === "tools") return json({ tools: [] })
  if (path === "sessions/s_app/turns/k9/steps/0")
    return json({
      turn: { step: 0 },
      tool_calls: [{ call_id: "c9", args: { order: "1042" } }],
    })
  return error(404, "not_found")
}

beforeAll(() => {
  routeTree.update({ shellComponent: undefined } as never)
})
beforeEach(() => {
  all = [ask("1"), ask("2"), ask("3")]
  contexts = {}
  appWaits = []
  projectKey = true
  slow = new Map()
  broken = new Set()
  refusal = undefined
  unread = undefined
  read = []
  sent = []
  ahead = 0
  width(1400)
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      disconnect() {}
      unobserve() {}
    }
  )
  vi.stubGlobal("matchMedia", () => ({
    matches: false,
    addEventListener() {},
    removeEventListener() {},
  }))
  vi.stubGlobal("scrollTo", () => {})
  HTMLElement.prototype.scrollIntoView = () => {}
  vi.stubGlobal("fetch", (input: string | URL, init?: RequestInit) => {
    const url = new URL(input, "http://localhost")
    if (init?.method !== "POST")
      read.push(url.pathname.replace("/v1/", "") + url.search)
    return answer(url, init)
  })
})
afterEach(() => {
  cleanup()
  vi.useRealTimers()
  localStorage.clear()
  vi.unstubAllGlobals()
})
const width = (value: number) =>
  Object.defineProperty(HTMLElement.prototype, "clientWidth", {
    configurable: true,
    value,
  })

async function open(path = "/approvals") {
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
  await screen.findByRole("heading", { name: "Approvals" })
  return () => router.state.location.search as Record<string, string>
}
const press = (k: string, over: object = {}) =>
  act(async () => {
    const el = document.activeElement ?? document.body
    const go = fireEvent.keyDown(el, { key: k, ...over })
    // What a browser does with Enter on a button or a link.
    if (go && k === "Enter" && el.matches("button, a"))
      fireEvent.click(el, { detail: 0 })
    await Promise.resolve()
  })
/** A yes comes from a person who has read the question. */
const pause = (ms = 520) =>
  act(async () => {
    await new Promise((r) => setTimeout(r, ms))
  })
const yes = async () => {
  await pause()
  await press("Enter")
}
/** The outbox says that an approval moved. */
const moved = (type = "approval.decided") =>
  act(async () => {
    for (const h of hub.approvals)
      (h as HubHandlers<OutboxEvent>).onData({ type, data: {} } as never)
    await new Promise((r) => setTimeout(r, 1100))
  })
const text = (el: Element | null) =>
  (el?.textContent ?? "").replace(/\s+/g, " ")
const card = () => screen.getByRole("region", CARD)
const says = (what: string | RegExp) =>
  waitFor(() => expect(text(card())).toMatch(what))
const CARD = { name: /issue_refund|start_/ }
const ready = async () =>
  within(await screen.findByRole("region", CARD)).findByRole("button", {
    name: /^Approve/,
  })
const theYes = () =>
  within(card()).getByRole("button", { name: /^Yes, run it/ })
const rows = () =>
  within(screen.getByRole("navigation", { name: "Approvals" })).getAllByRole(
    "link"
  )
const operatorDecides = (id: string, over: Partial<Approval> = {}) =>
  Object.assign(
    all.find((a) => a.id === id)!,
    {
      status: "denied",
      decided_at: new Date().toISOString(),
      actor: { kind: "key", id: "key_1" },
      actor_name: "Support desk",
      ...over,
    }
  )

// ── What a key and a decision act on ────────────────────────────────

it("sends nothing for a key pressed while the next card loads", async () => {
  slow.set("2", () => {})
  await open("/approvals?id=1")
  await ready()
  fireEvent.click(rows()[1])
  await says(/order_id 2/)
  await press("d")
  await press("a")
  await press("Enter")
  await press("Enter", { ctrlKey: true })
  expect(within(card()).queryByRole("textbox")).toBeNull()
  expect(sent).toEqual([])
  slow.get("2")!()
  await ready()
  expect(within(card()).queryByRole("textbox")).toBeNull()
  expect(sent).toEqual([])
})

it("leaves the shown card there, without buttons, when it was decided elsewhere", async () => {
  const search = await open("/approvals?id=2")
  await ready()
  await press("d")
  const box = within(card()).getByRole("textbox")
  expect(document.activeElement).toBe(box)
  operatorDecides("2")
  await moved()
  await says(/Refused by Support desk/)
  expect(text(card())).toContain("order_id 2")
  expect(search().id).toBe("2")
  expect(
    within(card()).queryByRole("button", { name: /Approve|Refuse|Give/ })
  ).toBeNull()
  expect(within(card()).queryByRole("textbox")).toBeNull()
  // The box went away under the hand: the focus is still in the card.
  expect(card().contains(document.activeElement)).toBe(true)
  // It keeps its place in the queue until the person goes on.
  expect(rows().map((r) => text(r).match(/order_id (\d)/)?.[1])).toEqual([
    "1",
    "2",
    "3",
  ])
  await press("a")
  expect(sent).toEqual([])
})

it("sends the id and the hash the card was drawn with", async () => {
  await open("/approvals?id=1")
  await ready()
  all[0] = { ...all[0], args: { order_id: "9999" }, args_sha256: "other" }
  await moved("approval.requested")
  await press("a")
  await yes()
  expect(sent).toEqual([
    {
      path: "approvals/1/decision",
      body: { decision: "approve", args_sha256: sha("1") },
    },
  ])
  expect(text(card())).not.toContain("9999")
})

it("says that yes is not enough while another call of the run waits", async () => {
  contexts["1"] = {
    others: [
      { id: "2", tool: "close_account", status: "pending" },
      { id: "x", tool: "send_mail", status: "approved" },
    ],
  }
  await open("/approvals?id=1")
  await ready()
  await says(
    /Yes issue_refund runs with exactly these arguments, once 1 more call of this run is decided too: close_account\./
  )
  contexts["1"] = {}
  await moved()
  await says(/Yes issue_refund runs with exactly these arguments\./)
})

// ── The confirmation ────────────────────────────────────────────────

it("asks before it sends, with the arguments, and Esc takes it back", async () => {
  await open("/approvals?id=1")
  const approve = await ready()
  await press("a")
  expect(sent).toEqual([])
  expect(document.activeElement).toBe(theYes())
  expect(
    text(within(card()).getByRole("group", { name: /Approve/ }))
  ).toContain("order_id 1 · amount_usd 129")
  await press("Escape")
  expect(within(card()).queryByRole("button", { name: /^Yes/ })).toBeNull()
  expect(text(document.activeElement)).toBe(text(approve))
  expect(sent).toEqual([])
})

it.each([
  [
    "a double click on Approve",
    async () => {
      fireEvent.click(await ready(), { detail: 1 })
      fireEvent.click(theYes(), { detail: 1 })
    },
  ],
  [
    "two quick presses of Enter on Approve",
    async () => {
      ;(await ready()).focus()
      await press("Enter")
      await press("Enter")
    },
  ],
  [
    "Enter held down on Approve",
    async () => {
      ;(await ready()).focus()
      await press("Enter")
      await press("Enter", { repeat: true })
      await press("Enter", { repeat: true })
    },
  ],
  [
    "a and at once Enter",
    async () => {
      await ready()
      await press("a")
      await press("Enter")
    },
  ],
  [
    "a run of quick presses, however long",
    async () => {
      await ready()
      await press("a")
      for (let i = 0; i < 6; i++) {
        await pause(150)
        await press("Enter")
      }
    },
  ],
])("does not take %s for a yes", async (_, quick) => {
  await open("/approvals?id=1")
  await quick()
  await pause(100)
  expect(sent).toEqual([])
  expect(theYes()).toBeTruthy()
  await yes()
  await waitFor(() => expect(sent).toHaveLength(1))
})

it("does not take d and at once Ctrl+Enter for a no", async () => {
  await open("/approvals?id=1")
  await ready()
  await press("d")
  await press("Enter", { ctrlKey: true })
  await pause(100)
  expect(sent).toEqual([])
  await pause()
  await press("Enter", { ctrlKey: true })
  await waitFor(() => expect(sent).toHaveLength(1))
})

it("refuses with Ctrl+Enter and the reason; a letter in the box is a letter", async () => {
  await open("/approvals?id=1")
  await ready()
  await press("d")
  const box = within(card()).getByRole("textbox")
  await press("a")
  expect(within(card()).queryByRole("button", { name: /^Yes/ })).toBeNull()
  fireEvent.change(box, { target: { value: "already refunded" } })
  await press("Enter")
  expect(sent).toEqual([])
  await pause()
  await press("Enter", { ctrlKey: true })
  await says(/Refused by you/)
  expect(sent[0].body).toEqual({
    decision: "deny",
    reason: "already refunded",
    args_sha256: sha("1"),
  })
  expect(text(card())).toContain("already refunded")
})

it("closes the confirmation when another call is opened", async () => {
  await open("/approvals?id=1")
  await ready()
  await press("a")
  fireEvent.click(rows()[1])
  await says(/order_id 2/)
  await ready()
  expect(within(card()).queryByRole("button", { name: /^Yes/ })).toBeNull()
})

it("leaves the keys to an open dialog, to fields and to the browser", async () => {
  await open("/approvals?id=1")
  await ready()
  await press("a", { ctrlKey: true })
  await press("a", { repeat: true })
  expect(within(card()).queryByRole("button", { name: /^Yes/ })).toBeNull()
  await press("?")
  await screen.findByRole("dialog")
  await press("a")
  expect(screen.queryByRole("button", { name: /^Yes/ })).toBeNull()
})

// ── After it ────────────────────────────────────────────────────────

it("stays on what was decided, and the next one comes when asked for", async () => {
  const search = await open("/approvals?id=1")
  await ready()
  await press("a")
  await yes()
  await says(/Approved by you/)
  expect(search().id).toBe("1")
  const next = await within(card()).findByRole("button", { name: /^Next/ })
  await waitFor(() => expect(document.activeElement).toBe(next))
  await press("Enter")
  await says(/order_id 2/)
  expect(search().id).toBe("2")
  await waitFor(() =>
    expect(document.activeElement).toBe(
      within(card()).getByRole("heading", { name: /issue_refund/ })
    )
  )
})

it("decides ten waits by the keyboard alone, each its own", async () => {
  all = Array.from({ length: 10 }, (_, i) => ask(String(i + 10)))
  await open()
  for (let i = 0; i < 10; i++) {
    await says(new RegExp(`order_id ${i + 10}\\b`))
    await ready()
    await press("a")
    await yes()
    await says(/Approved by you/)
    if (i < 9) {
      const next = await within(card()).findByRole("button", { name: /^Next/ })
      await waitFor(() => expect(document.activeElement).toBe(next))
      await press("Enter")
    }
  }
  expect(sent.map((s) => s.body.args_sha256)).toEqual(
    all.map((a) => a.args_sha256)
  )
  expect(text(card())).toContain("Nothing else waits")
  expect(card().contains(document.activeElement)).toBe(true)
}, 20_000)

it.each([
  [{ status: "ok" }, /It ran/, /fail|may have/i],
  [
    { status: "error", result_line: "no such charge" },
    /It failed: no such charge/,
    /may have/i,
  ],
  [
    { status: "unknown", started: null, result_line: null },
    /No record that it started\. It may have\./,
    /fail|It ran|done/i,
  ],
  [
    { status: "unknown", result_line: null, finished: null },
    /It may have happened/,
    /fail|It ran|done/i,
  ],
] as const)("says what came of a yes: %o", async (over, said, never) => {
  operatorDecides("1", { status: "approved" })
  contexts["1"] = {
    before: [],
    after: { run_id: "r9", call: call({ name: "issue_refund", ...over }) },
  }
  await open("/approvals?status=decided&id=1")
  await says(said)
  expect(text(card())).not.toMatch(never)
})

it("does not say that a yes ran while the run still waits", async () => {
  operatorDecides("1", { status: "approved" })
  contexts["1"] = {
    others: [{ id: "2", tool: "close_account", status: "pending" }],
  }
  await open("/approvals?id=1")
  await says(
    /It runs once 1 more call of this run is decided too: close_account/
  )
  expect(text(card())).not.toMatch(/It ran/)
})

it("follows the run that goes on until the call has ended", async () => {
  operatorDecides("1", { status: "approved", resumed_by: "r9" })
  contexts["1"] = { after: { run_id: "r9", call: null } }
  await open("/approvals?id=1")
  await says(/No record of this call is stored yet/)
  contexts["1"] = { after: { run_id: "r9", call: call() } }
  await act(async () => {
    for (const h of hub.runs)
      (h as HubHandlers<RunFrame>).onData({
        run: { id: "r9", status: "running" },
      } as never)
    await new Promise((r) => setTimeout(r, 1100))
  })
  await says(/It ran/)
})

const html = (status: number) => () =>
  Promise.resolve(new Response("<html>Bad gateway</html>", { status }))
/** Ways an answer can fail to arrive, or say nothing of the decision. */
const LOST: [string, () => Promise<Response>][] = [
  ["the server's 503", () => error(503, "unavailable")],
  ["the server's 500", () => error(500, "internal")],
  ["a proxy's 502", html(502)],
  ["a proxy's 504", html(504)],
  ["a proxy's 408", html(408)],
  ["a proxy's 403", html(403)],
  ["a proxy's 429", html(429)],
  ["a proxy's 403 in JSON", () => json({ message: "Forbidden" }, 403)],
  [
    "a proxy's 409 with a code of its own",
    () => json({ error: { code: 409, message: "Conflict" } }, 409),
  ],
  ["a page of a proxy", html(200)],
  ["another answer than the approval", () => json({ ok: true })],
  ["a lost connection", () => Promise.reject(new TypeError("Failed to fetch"))],
]
const counted = (id: string, over: Partial<Approval> = {}) =>
  operatorDecides(id, {
    status: "approved",
    actor: { kind: "operator", id: "operator" },
    actor_name: undefined,
    ...over,
  })

it.each(LOST)("reads what counted after %s", async (_, lost) => {
  refusal = () => {
    counted("1")
    return lost()
  }
  await open("/approvals?id=1")
  await ready()
  await press("a")
  await yes()
  await says(/No reply came to your answer/)
  await says(/Approved by someone signed in here/)
  const said = text(card())
  expect(said).not.toMatch(/not taken|nothing was changed|by you/i)
  expect(within(card()).queryByRole("button", { name: /^Yes/ })).toBeNull()
  expect(sent).toHaveLength(1)
  expect(text(within(card()).getByRole("status"))).toMatch(/No reply came/)
})

it.each(LOST.filter(([how]) => /503|502|429|connection/.test(how)))(
  "lets one send again after %s only when the call still waits",
  async (_, lost) => {
    refusal = () => {
      slow.set("1", () => {})
      return lost()
    }
    await open("/approvals?id=1")
    await ready()
    await press("d")
    fireEvent.change(within(card()).getByRole("textbox"), {
      target: { value: "already refunded" },
    })
    await pause()
    await press("Enter", { ctrlKey: true })
    await says(/Reading whether your answer counted/)
    // Not read yet: there is nothing to press but wait.
    expect(within(card()).queryByRole("textbox")).toBeNull()
    await press("a")
    await yes()
    expect(sent).toHaveLength(1)
    refusal = undefined
    slow.get("1")!()
    slow.clear()
    await says(/The call still waits/)
    const box = within(card()).getByRole<HTMLTextAreaElement>("textbox")
    expect(box.value).toBe("already refunded")
    await pause()
    await press("Enter", { ctrlKey: true })
    await says(/Refused by you/)
    expect(sent).toHaveLength(2)
    expect(text(card())).not.toMatch(/No reply came/)
  }
)

it("does not say that a call is gone because a proxy does not find it", async () => {
  await open("/approvals?id=1")
  await ready()
  refusal = () => {
    unread = html(404)
    return html(403)()
  }
  await press("a")
  await yes()
  await says(/It is not known whether your answer counted/)
  expect(text(card())).not.toMatch(/gone|deleted/)
})

it("says that it does not know when it cannot read it either", async () => {
  refusal = () => {
    broken.add("1")
    counted("1")
    return html(502)()
  }
  await open("/approvals?id=1")
  await ready()
  await press("a")
  await yes()
  await says(/It is not known whether your answer counted/)
  const again = within(card()).getByRole("button", { name: "Look again" })
  await waitFor(() => expect(document.activeElement).toBe(again))
  expect(
    within(card()).queryByRole("button", { name: /Yes|Approve|Refuse|Give/ })
  ).toBeNull()
  await press("a")
  await press("Escape")
  await press("Enter")
  await says(/It is not known whether your answer counted/)
  expect(sent).toHaveLength(1)
  broken.clear()
  await press("Enter")
  await says(/Approved by someone signed in here/)
  expect(sent).toHaveLength(1)
})

it("does not say that no answer counts as no while its own may have counted", async () => {
  all = [ask("1", { expires_at: new Date(Date.now() + 2500).toISOString() })]
  refusal = () => {
    broken.add("1")
    return html(504)()
  }
  await open("/approvals?id=1")
  await ready()
  await press("a")
  await yes()
  await says(/It is not known whether your answer counted/)
  await pause(3000)
  expect(text(card())).toMatch(/It is not known whether your answer counted/)
  expect(text(card())).not.toMatch(/No answer counts as no/)
}, 10_000)

it("says that an answer was not taken where the server refused it", async () => {
  refusal = () => error(409, "args_changed")
  await open("/approvals?id=1")
  await ready()
  await press("a")
  await yes()
  await says(/your answer was not taken/)
})

it("says whose answer counted, and that this one did not", async () => {
  refusal = () => {
    operatorDecides("1", { reason: "refunded by phone" })
    return error(409, "not_pending")
  }
  await open("/approvals?id=1")
  await ready()
  await press("d")
  fireEvent.change(within(card()).getByRole("textbox"), {
    target: { value: "changed her mind" },
  })
  await pause()
  await press("Enter", { ctrlKey: true })
  await says(/Your answer did not count: it came after this one/)
  await says(/Refused by Support desk/)
  await says(/Reason: refunded by phone/)
  expect(text(card())).not.toContain("changed her mind")
})

it("says that this answer did not count when it cannot read which one did", async () => {
  refusal = () => {
    broken.add("1")
    counted("1")
    return error(409, "not_pending")
  }
  await open("/approvals?id=1")
  await ready()
  await press("a")
  await yes()
  await says(/Your answer did not count.*What was decided could not be read/)
  expect(within(card()).queryByRole("button", { name: /^Yes/ })).toBeNull()
  broken.clear()
  await press("Enter")
  await says(/Approved by someone signed in here/)
})

// ── What the card says ──────────────────────────────────────────────

it("shows what led to the call, and says what is not recorded", async () => {
  contexts["1"] = { before_more: 7 }
  contexts["2"] = {
    input: null,
    text: null,
    tool_description: null,
    before: [],
  }
  await open("/approvals?id=1")
  await ready()
  const said = text(card())
  expect(said).toContain("I was charged twice for order 1077.")
  expect(said).toContain("The second payment is a duplicate.")
  expect(said).toContain("Refund an order to its payment method.")
  expect(said).toContain("7 earlier steps")
  expect(
    within(card())
      .getByRole("link", { name: /lookup_order/ })
      .getAttribute("href")
  ).toBe("/sessions/s?turn=k&step=0&call=c0")
  fireEvent.click(rows()[1])
  await says(/order_id 2/)
  await ready()
  expect(text(card()).match(/not recorded/gi)?.length).toBe(3)
})

it("can be decided from its arguments when the rest cannot be read", async () => {
  broken.add("1")
  await open("/approvals?id=1")
  await ready()
  expect(text(card())).toMatch(/What led to this call could not be read/)
  expect(text(card())).toMatch(/Other calls of this run may have to be decided/)
  expect(text(card())).toContain('"order_id": "1"')
  await press("a")
  await yes()
  expect(sent[0].body.args_sha256).toBe(sha("1"))
})

it("shows the characters nobody can see, wherever the arguments are", async () => {
  all = [
    ask("1", {
      args: {
        note: "to \u202Eevil\u202C a\u200Bb",
        "id\u2066": "x\uFEFF\u009By\u001Bz",
        text: "one\ntwo",
      },
    }),
  ]
  await open("/approvals?id=1")
  await ready()
  await press("a")
  const raw = card().textContent + rows()[0].textContent
  expect(raw).not.toMatch(/[\u202A-\u202E\u2066-\u2069\u200B-\u200F\uFEFF]/)
  expect(raw).not.toMatch(/\p{Cc}/u)
  const oneLine =
    "note to ⟨U+202E⟩evil⟨U+202C⟩ a⟨U+200B⟩b · id⟨U+2066⟩ x⟨U+FEFF⟩⟨U+009B⟩y⟨U+001B⟩z · text one\\ntwo"
  const asked = within(card()).getByRole("group", { name: /Approve/ })
  expect(asked.textContent).toContain(oneLine)
  expect(
    within(card()).getByRole("heading", { level: 2 }).textContent
  ).toContain(oneLine)
  expect(rows()[0].textContent).toContain(oneLine)
  expect(card().textContent).toContain(
    '"note": "to ⟨U+202E⟩evil⟨U+202C⟩ a⟨U+200B⟩b"'
  )
  expect(card().textContent).toContain('"id⟨U+2066⟩": ')
})

it("marks what looks like a space or like nothing, in keys too", async () => {
  all = [ask("1", { args: { "payee\u2800": "Acme\u3164Ltd\u00A0\uFE0F" } })]
  await open("/approvals?id=1")
  await ready()
  await press("a")
  const oneLine = "payee⟨U+2800⟩ Acme⟨U+3164⟩Ltd⟨U+00A0⟩⟨U+FE0F⟩"
  const asked = within(card()).getByRole("group", { name: /Approve/ })
  expect(asked.textContent).toContain(oneLine)
  expect(rows()[0].textContent).toContain(oneLine)
  expect(card().textContent).toContain(
    '"payee⟨U+2800⟩": "Acme⟨U+3164⟩Ltd⟨U+00A0⟩⟨U+FE0F⟩"'
  )
})

it("leaves an emoji in what the user and the agent wrote", async () => {
  contexts["1"] = { input: "Thanks ❤️ 👩‍💻", text: "Sure ✔️" }
  await open("/approvals?id=1")
  await ready()
  expect(card().textContent).toContain("Thanks ❤️ 👩‍💻")
  expect(card().textContent).toContain("Sure ✔️")
})

it("says at once that the time is over, and takes the buttons away", async () => {
  all = [ask("1", { expires_at: new Date(Date.now() + 1500).toISOString() })]
  await open("/approvals?id=1")
  await ready()
  await says(/[12] s left/)
  await act(() => new Promise((r) => setTimeout(r, 1700)))
  await says(/Its time is over\. No answer counts as no\./)
  expect(within(card()).queryByRole("button", { name: /^Approve/ })).toBeNull()
  await press("a")
  expect(sent).toEqual([])
  // Heard once, not every second.
  const heard = within(card()).getByRole("status")
  expect(text(heard)).toMatch(/time is over/i)
})

const MIN = 60_000
it.each([
  ["ahead of", -20 * MIN],
  ["behind", 20 * MIN],
])(
  "counts the time left by the server's clock: this one is %s it",
  async (_, by) => {
    ahead = by
    const at = (ms: number) => new Date(Date.now() + by + ms).toISOString()
    all = [
      ask("1", { expires_at: at(14.5 * MIN), requested_at: at(-6.5 * MIN) }),
    ]
    await open("/approvals?id=1")
    await ready()
    await says(/14 min left/)
    expect(text(rows()[0])).toMatch(/14 min left.*asked 6m ago/)
  }
)

it("goes by the server when the time only seems to be over", async () => {
  // Nothing says what time it is there, and there the call still waits.
  ahead = undefined
  all = [ask("1", { expires_at: new Date(Date.now() - 6 * MIN).toISOString() })]
  await open("/approvals?id=1")
  await ready()
  expect(text(card())).not.toMatch(/time is over/i)
})

it("asks the server again until it says that the time is over", async () => {
  all = [ask("1", { expires_at: new Date(Date.now() + 2500).toISOString() })]
  await open("/approvals?id=1")
  await ready()
  await waitFor(() => expect(text(card())).toMatch(/Its time is over/), {
    timeout: 5000,
  })
  Object.assign(all[0], {
    status: "expired",
    decided_at: new Date().toISOString(),
    actor: { kind: "system" },
  })
  await waitFor(() => expect(text(card())).toMatch(/Nobody decided in time/), {
    timeout: 5000,
  })
}, 10_000)

it("names who decided, and never only a key", async () => {
  operatorDecides("1", { status: "approved", resumed_by: "run_next" })
  operatorDecides("2", {
    status: "approved",
    actor: { kind: "key", id: "key_01ABCDEF4HH1" },
    actor_name: undefined,
  })
  operatorDecides("3", { status: "expired", actor: { kind: "system" } })
  await open("/approvals?status=decided&id=1")
  await says(/Approved by Support desk/)
  // The run that went on, and the call by its id.
  expect(
    within(card()).getByRole("link", { name: "run_next" }).getAttribute("href")
  ).toBe("/runs/run_next")
  within(card()).getByText("call_1")
  fireEvent.click(rows()[1])
  await says(/Approved by API key …4HH1/)
  fireEvent.click(rows()[2])
  await says(/Nobody decided in time/)
})

it("says you only of what this page sent and knows was taken", async () => {
  const operator = {
    status: "approved",
    actor: { kind: "operator", id: "operator" },
    actor_name: undefined,
  } as const
  operatorDecides("1", operator)
  await open("/approvals?status=decided&id=1")
  await says(/Approved by someone signed in here/)
  expect(text(rows()[0])).toMatch(/Approved by someone signed in here/)
  expect(text(document.body)).not.toMatch(/by you/)
})

it("says you of its own decision, in the queue too and when it is opened again", async () => {
  await open("/approvals?id=1")
  await ready()
  await press("a")
  await yes()
  await says(/Approved by you/)
  await waitFor(() => expect(text(rows()[0])).toMatch(/Approved by you/))
  fireEvent.click(
    within(screen.getByRole("navigation", { name: "Show" })).getByRole("link", {
      name: "Decided",
    })
  )
  await says(/Approved by you/)
})

it("does not say you when the same answer of another was there first", async () => {
  const at = new Date(Date.now() - 30_000).toISOString()
  refusal = () => {
    operatorDecides("1", {
      status: "approved",
      actor: { kind: "operator", id: "operator" },
      actor_name: undefined,
      decided_at: at,
    })
    return json(all[0])
  }
  await open("/approvals?id=1")
  await ready()
  await press("a")
  await yes()
  await says(/Approved by someone signed in here 3\ds ago/)
})

// ── What is answered in an app ──────────────────────────────────────

it("shows a call of an app's session, and says where it is answered", async () => {
  all = []
  appWaits = [appWait()]
  await open()
  await says(/start_return/)
  await says(/answered in shop-app/i)
  expect(within(card()).queryByRole("button", { name: /Approve|Refuse/ })).toBe(
    null
  )
  await press("a")
  await waitFor(() =>
    expect(text(within(card()).getByRole("status"))).toMatch(
      /answered in shop-app, not here/i
    )
  )
  expect(sent).toEqual([])
  // Answered there: it stays, and says so.
  appWaits = []
  await moved()
  await says(/no longer waits/i)
})

it("shows no arguments of another step's call", async () => {
  all = []
  appWaits = [appWait()]
  await open()
  await says(/1042/)
  appWaits = [appWait({ wait: { ...appWait().wait, step: null } })]
  await moved()
  await says(/start_return/)
  expect(text(card())).not.toContain("1042")
})

it("does not ask for the apps' calls with a tenant's key", async () => {
  projectKey = false
  await open()
  await ready()
  expect(read.filter((u) => u.includes("include=app"))).toEqual([])
  expect(rows()).toHaveLength(3)
})

// ── The queue ───────────────────────────────────────────────────────

it("says that nothing waits", async () => {
  all = []
  await open()
  expect(await screen.findByText("Nothing waits for you")).toBeTruthy()
  await press("a")
  await press("ArrowDown")
  expect(sent).toEqual([])
})

it("goes through the queue with the arrows, and acts on the shown one", async () => {
  const search = await open()
  await ready()
  expect(search().id).toBe("1")
  await press("ArrowDown")
  await says(/order_id 2/)
  expect(document.activeElement).toBe(rows()[1])
  expect(rows()[1].getAttribute("aria-current")).toBe("page")
  await press("ArrowDown")
  await press("ArrowDown")
  await says(/order_id 3/)
  await press("ArrowUp")
  await says(/order_id 2/)
  await ready()
  await press("Enter")
  await waitFor(() =>
    expect(document.activeElement).toBe(
      within(card()).getByRole("heading", { name: /issue_refund/ })
    )
  )
  await press("Escape")
  expect(document.activeElement).toBe(rows()[1])
})

it("reads a long queue by pages, and keeps the focus on the button", async () => {
  all = Array.from({ length: 120 }, (_, i) => ask(String(i + 100)))
  await open()
  await ready()
  expect(rows()).toHaveLength(50)
  const more = screen.getByRole("button", { name: "Load more" })
  more.focus()
  fireEvent.click(more)
  await waitFor(() => expect(rows()).toHaveLength(100))
  fireEvent.click(more)
  await waitFor(() => expect(rows()).toHaveLength(120))
  expect(document.activeElement).toBe(more)
})

it("shows the queue or the card in a narrow window, and leads back", async () => {
  width(390)
  const search = await open()
  await waitFor(() => expect(rows()).toHaveLength(3))
  expect(search().id).toBeUndefined()
  fireEvent.click(rows()[1])
  await ready()
  expect(screen.queryByRole("navigation", { name: "Approvals" })).toBeNull()
  await waitFor(() =>
    expect(card().contains(document.activeElement)).toBe(true)
  )
  await press("Escape")
  await waitFor(() => expect(document.activeElement).toBe(rows()[1]))
})

// ── The notice in the top bar ───────────────────────────────────────

it("says in the top bar how many wait, and tells of a new one once", async () => {
  all = [ask("1")]
  await open()
  const [bar] = screen.getAllByRole("banner")
  const link = await within(bar).findByRole("link", { name: "1 waits for you" })
  expect(link.getAttribute("href")).toBe("/approvals")
  const heard = within(bar).getByRole("status")
  expect(text(heard)).toBe("1 waits for you")
  all.push(ask("2"))
  await moved("approval.requested")
  await waitFor(() => expect(text(heard)).toBe("2 wait for you"))
  // Fewer is no news.
  operatorDecides("2")
  await moved()
  await within(bar).findByRole("link", { name: "1 waits for you" })
  expect(text(heard)).toBe("")
})

it("marks the view that is shown, and only it", async () => {
  await open("/approvals?status=decided")
  const views = within(screen.getByRole("navigation", { name: "Show" }))
  const now = () =>
    views
      .getAllByRole("link")
      .filter((l) => l.getAttribute("aria-current"))
      .map((l) => text(l).replace(/\d+/, ""))
  expect(now()).toEqual(["Decided"])
  fireEvent.click(views.getByRole("link", { name: /Waiting/ }))
  await waitFor(() => expect(now()).toEqual(["Waiting"]))
})
