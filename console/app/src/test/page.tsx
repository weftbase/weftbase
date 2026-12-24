// The Console's page in a browser's place: the real routes and the real
// reads, on a server that answers from memory.
import { QueryClient } from "@tanstack/react-query"
import {
  RouterProvider,
  createMemoryHistory,
  createRouter,
} from "@tanstack/react-router"
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { expect, vi } from "vitest"

import type {
  CallLine,
  ConversationTurn,
  FamilyNode,
  StepLine,
} from "@/lib/api/types"
import { routeTree } from "@/routeTree.gen"

import failedDoc from "./fixtures/conversation-failed.json"

export const at = (s: number) =>
  new Date(Date.UTC(2026, 0, 1, 0, 0, s)).toISOString()

export const call = (id: string, over: Partial<CallLine> = {}): CallLine => ({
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
export const step = (n: number, over: Partial<StepLine> = {}): StepLine => ({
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
export const turn = (over: Partial<ConversationTurn>): ConversationTurn => ({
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

/** One page of `all` steps, as the server cuts it. */
export const stepsPage = (all: StepLine[], q: URLSearchParams) => {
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

/** browser: what jsdom lacks. */
export function browser() {
  // The page's own <html> is the browser's: here it would be in a <div>.
  routeTree.update({ shellComponent: undefined } as never)
  vi.stubGlobal("scrollTo", () => {})
  HTMLElement.prototype.scrollIntoView = () => {}
  // A wide page: both sides are beside the conversation.
  Object.defineProperty(HTMLElement.prototype, "clientWidth", {
    configurable: true,
    value: 1400,
  })
}

/** serve answers every read from memory, with a 404 for undefined. It
 * gives the paths that were read. */
export function serve(answer: (url: URL) => object | undefined): string[] {
  const read: string[] = []
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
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
  return read
}

export async function open(path: string, shows = "tree") {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  const router = createRouter({
    routeTree,
    history: createMemoryHistory({ initialEntries: [path] }),
    context: { queryClient },
  })
  render(<RouterProvider router={router as never} />)
  await screen.findByRole(shows)
  return {
    router,
    search: () => router.state.location.search as object,
    /** Everything on the page is read again. */
    again: () => act(() => queryClient.refetchQueries({ type: "active" })),
  }
}
export const key = (k: string) =>
  act(async () => {
    fireEvent.keyDown(document.activeElement ?? document.body, { key: k })
    await Promise.resolve()
  })
export const inspector = () =>
  screen.getByRole("region", { name: /^(Chosen:|This )/ })
/** Wait until the inspector says so. */
export const inspected = (what: string | RegExp) =>
  waitFor(() => expect(text(inspector())).toMatch(what))
export const text = (el: HTMLElement) => el.textContent.replace(/\s+/g, " ")

/** node: one agent of a family. */
export const node = (over: Partial<FamilyNode>): FamilyNode => ({
  id: "session:s",
  parent: null,
  kind: "session",
  agent: "support",
  status: "succeeded",
  asked: null,
  answered: null,
  from: null,
  started: at(0),
  finished: at(9),
  usage: { input_tokens: 100, output_tokens: 20 },
  cost_usd: 0.01,
  cost_known: true,
  issues: 0,
  ...over,
})

const NS = "back-office"
/** A user's session, a subagent session, and two runs under it, the
 * deepest of which failed. */
export const FAMILY: FamilyNode[] = [
  node({
    id: "session:buyer",
    session_id: "buyer",
    namespace: NS,
    agent: "buyer",
    asked: "What would it cost?",
  }),
  node({
    id: "session:freight",
    parent: "session:buyer",
    session_id: "freight",
    namespace: NS,
    agent: "freight",
    asked: "Freight for 40 kettles.",
    answered: "Shipping is $310.00.",
    from: {
      session_id: "buyer",
      namespace: NS,
      turn_key: "kb",
      run_id: "rb",
      step: 0,
      call_id: "c1",
    },
  }),
  node({
    id: "run:rf/0/c2",
    kind: "run",
    // A run under a session names that session.
    session_id: "freight",
    namespace: NS,
    run_id: "rf/0/c2",
    parent: "session:freight",
    agent: "customs",
    asked: "Customs duty for 40 kettles.",
    answered: "I could not find the tariff.",
    from: {
      session_id: "freight",
      namespace: NS,
      turn_key: "kf",
      run_id: "rf",
      step: 0,
      call_id: "c2",
    },
  }),
  node({
    id: "run:rf/0/c2/0/c3",
    kind: "run",
    // A run under a session names that session.
    session_id: "freight",
    namespace: NS,
    run_id: "rf/0/c2/0/c3",
    parent: "run:rf/0/c2",
    agent: "tariffs",
    status: "failed",
    asked: "Tariff for steel kettles.",
    answered: 'SUBAGENT_FAILED: agent "tariffs" failed: 503',
    issues: 1,
    from: {
      session_id: "freight",
      namespace: NS,
      run_id: "rf/0/c2",
      step: 0,
      call_id: "c3",
    },
  }),
]
