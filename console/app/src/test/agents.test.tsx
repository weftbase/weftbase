// The agents that worked together: the tab, the way back to the user's
// message, and what the page's head says of the agents below.
import { Outlet } from "@tanstack/react-router"
import {
  cleanup,
  fireEvent,
  screen,
  waitFor,
  within,
} from "@testing-library/react"
import { afterEach, beforeAll, beforeEach, expect, it, vi } from "vitest"

import type { ConversationTurn, FamilyNode, StepLine } from "@/lib/api/types"

import sessionDesk from "./fixtures/session-desk.json"
import runFail from "./fixtures/run-fail.json"
import {
  FAMILY,
  browser,
  call,
  inspected,
  key,
  node,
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

let family: FamilyNode[]
let turns: Record<string, ConversationTurn[]>
let steps: Record<string, StepLine[]>
let read: string[]
let details: Record<string, object>

function answer(url: URL): object | undefined {
  const p = url.pathname.replace("/v1/", "").split("/").map(decodeURIComponent)
  if (p[2] === "family") return { nodes: family }
  if (p[0] === "sessions" && p.length === 2) return details[p[1]]
  if (p[0] === "sessions" && p[2] === "conversation")
    return {
      session_id: p[1],
      namespace: "back-office",
      agent: p[1],
      status: turns[p[1]].at(-1)?.status,
      total_turns: turns[p[1]].length,
      offset: 0,
      next_offset: null,
      session_marks: [],
      skipped_turns: [],
      turns: turns[p[1]],
    }
  if (p[0] === "sessions" && p[2] === "issues") return { total: 0, issues: [] }
  if (p[0] === "sessions" && p[4] === "steps" && p.length === 5)
    return stepsPage(steps[p[3]] ?? [], url.searchParams)
  if (p[0] === "runs" && p[2] === "steps")
    return stepsPage(steps[p[1]] ?? [], url.searchParams)
  if (p[0] === "runs" && p.length === 2)
    return {
      ...runFail,
      children: [],
      session_id: undefined,
      parent_run_id: undefined,
      id: p[1],
      agent: p[1].split("/").length > 3 ? "tariffs" : "customs",
    }
  return undefined
}

beforeAll(browser)
beforeEach(() => {
  family = FAMILY
  details = {}
  turns = {
    buyer: [
      turn({ key: "ka", input: "Hello" }),
      turn({ key: "kb", position: 2, turn: 2, input: "What would it cost?" }),
    ],
    freight: [turn({ key: "kf", input: "Freight for 40 kettles." })],
  }
  steps = {
    kb: [
      step(0, {
        calls: [
          call("c1", {
            name: "ask_freight",
            child: {
              session_id: "freight",
              namespace: "back-office",
              agent: "freight",
            },
          }),
        ],
      }),
      step(1, { text: "The duty is missing." }),
    ],
    kf: [
      step(0, {
        calls: [
          call("c2", {
            name: "ask_customs",
            child: { run_id: "rf/0/c2", agent: "customs" },
          }),
        ],
      }),
      step(1, { text: "Shipping is $310.00." }),
    ],
    "rf/0/c2": [
      step(0, {
        calls: [
          call("c3", {
            name: "ask_tariffs",
            status: "error",
            child: { run_id: "rf/0/c2/0/c3", agent: "tariffs" },
          }),
        ],
      }),
    ],
    "rf/0/c2/0/c3": [step(0, { status: "error", error: "503 no table" })],
  }
  read = serve(answer)
})
afterEach(() => {
  cleanup()
  localStorage.clear()
  vi.unstubAllGlobals()
})

const BUYER = "/sessions/buyer?namespace=back-office"
const TARIFFS =
  "/sessions/freight?namespace=back-office&turn=kf&run=rf%2F0%2Fc2%2F0%2Fc3"
const tab = (name: RegExp) =>
  within(screen.getByRole("navigation", { name: "Views" })).queryByRole(
    "link",
    { name }
  )
const agents = async () =>
  within(await screen.findByRole("tree", { name: "Agents" })).getAllByRole(
    "treeitem"
  )

it("goes from an agent three levels down to the user's message in one step", async () => {
  const { router, search } = await open(TARIFFS)
  const path = await screen.findByRole("navigation", { name: "Where you are" })
  expect(text(path)).toMatch(/buyer.*freight.*customs.*tariffs/)
  await key("u")
  await waitFor(() =>
    expect(router.state.location.pathname).toBe("/sessions/buyer")
  )
  expect(search()).toEqual({ namespace: "back-office", turn: "kb" })
  // The focus is on the turn of that message.
  await waitFor(() =>
    expect(document.activeElement?.getAttribute("aria-label")).toBe("Turn 2")
  )
})

it("does not take a u that is typed, or a key that is held", async () => {
  const { router } = await open(TARIFFS)
  await screen.findByRole("navigation", { name: "Where you are" })
  screen.getByRole("textbox", { name: /Find a step/ }).focus()
  await key("u")
  ;(document.activeElement as HTMLElement).blur()
  fireEvent.keyDown(document.body, { key: "u", repeat: true })
  await waitFor(() =>
    expect(router.state.location.pathname).toBe("/sessions/freight")
  )
})

it("has no Agents tab and no path for one agent", async () => {
  family = [FAMILY[0]]
  await open(BUYER)
  await waitFor(() => expect(read.some((u) => /family/.test(u))).toBe(true))
  expect(tab(/Agents/)).toBeNull()
  expect(screen.queryByRole("navigation", { name: "Where you are" })).toBeNull()
})

it("shows every agent under the one that asked it, with its own figures", async () => {
  await open(BUYER)
  await waitFor(() => expect(tab(/^Agents ?4$/)).toBeTruthy())
  fireEvent.click(tab(/Agents/)!)
  const rows = await agents()
  expect(rows.map((r) => r.getAttribute("aria-level"))).toEqual([
    "1",
    "2",
    "3",
    "4",
  ])
  expect(text(rows[1])).toMatch(
    /freight.*Answered.*1 agent below failed.*Asked: Freight for 40 kettles\..*Answered: Shipping is \$310\.00\./
  )
  expect(text(rows[3])).toMatch(/tariffs.*Failed.*SUBAGENT_FAILED/)
  expect(text(rows[3])).toMatch(/120 tokens/)
  // An answer the records do not hold is said to be missing, but for the
  // user's own agent: its answer is the conversation's.
  expect(text(rows[0])).not.toMatch(/Answered:/)
})

it("moves in the agents by the arrows and shows one beside them", async () => {
  const { search } = await open(`${BUYER}&view=agents`)
  const rows = await agents()
  screen.getByRole("tree", { name: "Agents" }).focus()
  expect(document.activeElement).toBe(rows[0])
  await key("End")
  expect(document.activeElement).toBe(rows[3])
  await key("Enter")
  await inspected(/tariffs.*Tariff for steel kettles/)
  expect(search()).toEqual({
    namespace: "back-office",
    view: "agents",
    agent: "run:rf/0/c2/0/c3",
  })
  // Its place in the page is kept: the row still has the focus.
  expect((await agents())[3]).toBe(document.activeElement)
})

it("says that an agent below failed, and leads to it", async () => {
  const { router, search } = await open(BUYER)
  expect(
    await screen.findByText("Answered, but an agent below it failed: tariffs")
  ).toBeTruthy()
  expect(screen.queryByText("No issues")).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: "Go to tariffs" }))
  await waitFor(() =>
    expect(router.state.location.pathname).toBe("/sessions/freight")
  )
  expect(search()).toEqual({
    namespace: "back-office",
    turn: "kf",
    run: "rf/0/c2/0/c3",
  })
  await inspected("tariffs")
  await screen.findAllByText(/503 no table/)
  await waitFor(() =>
    expect(
      document.activeElement?.querySelector("[aria-label^='Chosen: tariffs']")
    ).toBeTruthy()
  )
})

it("says that an agent below waits", async () => {
  family = FAMILY.map((n) =>
    n.agent === "customs"
      ? { ...n, status: "waiting" as const }
      : { ...n, status: "succeeded" as const }
  )
  turns.buyer[1] = turn({
    key: "kb",
    position: 2,
    status: "running",
    finished: null,
    duration_ms: null,
  })
  await open(BUYER)
  expect(
    await screen.findByText(
      /Working on step 2\.2\. An agent below it waits for a decision: customs/
    )
  ).toBeTruthy()
  expect(screen.getByRole("button", { name: "Go to customs" })).toBeTruthy()
})

it("opens a subagent session in place, and a step of it on its own page", async () => {
  const { router, search } = await open(BUYER)
  const fold = await screen.findByRole("button", {
    name: "Show the steps of freight",
  })
  expect(read.some((u) => /turns\/kf/.test(u))).toBe(false)
  fireEvent.click(fold)
  const place = await screen.findByRole("group", { name: "Steps of freight" })
  expect(await within(place).findByText("Shipping is $310.00.")).toBeTruthy()
  fireEvent.click(within(place).getByRole("button", { name: "Step 2" }))
  await waitFor(() =>
    expect(router.state.location.pathname).toBe("/sessions/freight")
  )
  expect(search()).toEqual({ namespace: "back-office", turn: "kf", step: 1 })
})

it("shows a family of 200 agents, and says that there are more", async () => {
  family = [
    FAMILY[0],
    ...Array.from({ length: 199 }, (_, i) =>
      node({
        id: `run:r${i}`,
        kind: "run",
        run_id: `r${i}`,
        parent: FAMILY[0].id,
        agent: `quote-${i}`,
        from: { ...FAMILY[1].from!, call_id: `c${i}` },
      })
    ),
  ]
  read = serve((url) => {
    const doc = answer(url)
    return doc && "nodes" in doc ? { ...doc, more: true } : doc
  })
  await open(`${BUYER}&view=agents`)
  expect(await agents()).toHaveLength(200)
  expect(screen.getByText(/More than 200 agents/)).toBeTruthy()
  expect(read.filter((u) => /family/.test(u))).toHaveLength(1)
})

it("says that the head's figures are without the subagent sessions", async () => {
  const usage = (n: number) => ({ input_tokens: n, output_tokens: 0 })
  const session = {
    ...sessionDesk,
    session_id: "buyer",
    namespace: "back-office",
    usage: usage(900),
    cost_usd: 0.001,
    cost_known: true,
    delegated_sessions_usage: usage(100),
    delegated_sessions_cost_usd: 0.0002,
    delegated_sessions_cost_known: true,
  }
  details = { buyer: session }
  await open("/sessions/buyer?namespace=back-office")
  const figures = screen.getByRole("list", { name: "Figures" })
  await waitFor(() =>
    expect(text(figures)).toContain(
      "$0.0010 without its child sessions' $0.0002"
    )
  )
})
