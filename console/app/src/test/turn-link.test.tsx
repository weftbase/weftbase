import { Outlet } from "@tanstack/react-router"
import { cleanup, screen } from "@testing-library/react"
import { afterEach, beforeAll, expect, it, vi } from "vitest"
import { browser, open, serve, turn } from "./page"

vi.mock("@/components/ui/sonner", () => ({ Toaster: () => null }))
vi.mock("@/components/console/auth-gate", () => ({
  AuthGate: () => <Outlet />,
}))
beforeAll(browser)
afterEach(cleanup)

/** A session of 25 turns whose last 20 are loaded first. Turn 24 began as
 * run q0, was resumed as q1 and again as q2. */
function session() {
  const turns = Array.from({ length: 25 }, (_, i) =>
    turn({
      key: `t${i}`,
      turn: i + 1,
      position: i + 1,
      first_run_id: i === 24 ? "q0" : `r${i}`,
      last_run_id: i === 24 ? "q2" : `r${i}`,
      run_count: 1,
      steps: 0,
    })
  )
  return serve((url) => {
    const path = url.pathname.replace("/v1/", "")
    if (path === "meta") return { principal: { kind: "local", id: "local" } }
    if (path !== "sessions/s/conversation") return undefined
    const q = url.searchParams
    const at = q.get("at")
    // The server finds a turn by its key or by any run of it.
    const i = at?.startsWith("q") ? 24 : turns.findIndex((t) => t.key === at)
    if (at && i < 0) return undefined
    const limit = Number(q.get("limit") ?? 20)
    const offset = at
      ? i - (i % limit)
      : q.has("tail")
        ? 5
        : Number(q.get("offset") ?? 0)
    return {
      session_id: "s",
      agent: "support",
      status: "succeeded",
      total_turns: 25,
      offset,
      next_offset: null,
      session_marks: [],
      skipped_turns: [],
      turns: turns.slice(offset, offset + limit),
    }
  })
}

const settled = () => new Promise((r) => setTimeout(r, 300))
const sought = (read: string[]) => read.filter((p) => p.includes("at="))

it("a link by a run of a loaded turn asks for no other page", async () => {
  const read = session()
  await open("/sessions/s?turn=q0")
  await settled()
  expect(sought(read)).toEqual([])
  expect(
    screen.getByRole("button", { name: "Turn 25" }).getAttribute("aria-pressed")
  ).toBe("true")
})

it("a link that no loaded turn answers to is asked for once", async () => {
  const read = session()
  await open("/sessions/s?turn=q1")
  await settled()
  expect(sought(read)).toHaveLength(1)
})

it("a link to an old turn loads it", async () => {
  const read = session()
  await open("/sessions/s?turn=t2")
  await screen.findByRole("button", { name: "Turn 3" })
  expect(sought(read)).toHaveLength(1)
})
