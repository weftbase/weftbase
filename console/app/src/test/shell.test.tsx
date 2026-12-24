// What every page shares: a key held down, where the focus goes when a
// dialog closes, the lists by keyboard, and what the overview says waits.
import {
  act,
  cleanup,
  fireEvent,
  screen,
  waitFor,
  within,
} from "@testing-library/react"
import { afterEach, beforeAll, beforeEach, expect, it, vi } from "vitest"

import meta from "./fixtures/meta.json"
import runs from "./fixtures/runs.json"
import total from "./fixtures/stats-total.json"
import { browser, key, open, serve, text } from "./page"

vi.mock("@/components/ui/sonner", () => ({ Toaster: () => null }))

let projectKey: boolean
let appWaits: number
let posted: string[]

function answer(url: URL): object | undefined {
  const path = url.pathname.replace("/v1/", "")
  if (path === "auth/links") posted.push(path)
  if (path === "meta")
    return {
      ...meta,
      principal: { ...meta.principal, all_tenants: projectKey },
    }
  if (path === "stats")
    return { ...total, groups: [], total: { ...total.total, failed: 0 } }
  if (path === "runs")
    return url.searchParams.has("status") || url.searchParams.has("approvals")
      ? { ...runs, runs: [], total: 0 }
      : { ...runs, next_before: "2020-01-01T00:00:00Z", total: 9 }
  if (path === "approvals")
    return {
      approvals: [],
      total: 0,
      pending: 0,
      next_offset: null,
      app_waits: url.searchParams.has("include")
        ? Array.from({ length: appWaits }, (_, i) => ({ run_id: `r${i}` }))
        : undefined,
    }
  return undefined
}

beforeAll(browser)
beforeEach(() => {
  projectKey = true
  appWaits = 0
  posted = []
  vi.stubGlobal("matchMedia", () => ({
    matches: false,
    addEventListener() {},
    removeEventListener() {},
  }))
  HTMLElement.prototype.scrollIntoView = () => {}
  serve(answer)
})
afterEach(() => {
  cleanup()
  localStorage.clear()
  vi.unstubAllGlobals()
})

const press = (el: Element, init: KeyboardEventInit) =>
  act(async () => {
    // As a browser does it: a button is pressed by each Enter.
    if (fireEvent.keyDown(el, init) && init.key === "Enter") fireEvent.click(el)
    await Promise.resolve()
  })

/** The page before it has a main part too: wait for the shell. */
const overview = async () => {
  await open("/", "main")
  await screen.findByRole("link", { name: "Runs" })
}

it("opens the search once while its keys are held down", async () => {
  await overview()
  const held = { key: "k", ctrlKey: true }
  await press(document.body, held)
  await press(document.body, { ...held, repeat: true })
  expect(screen.queryByRole("dialog")).not.toBeNull()
})

it("presses a button once while Enter is held down", async () => {
  await overview()
  const button = screen.getByRole("button", { name: "Toggle sidebar" })
  const pressed = vi.fn()
  button.addEventListener("click", pressed)
  await press(button, { key: "Enter" })
  await press(button, { key: "Enter", repeat: true })
  await press(button, { key: "Enter", repeat: true })
  expect(pressed).toHaveBeenCalledTimes(1)
})

it("sends once while Ctrl+Enter is held down, and repeats a new line", async () => {
  await overview()
  const box = document.createElement("textarea")
  document.body.append(box)
  const down = (init: KeyboardEventInit) => fireEvent.keyDown(box, init)
  expect(down({ key: "Enter", ctrlKey: true, repeat: true })).toBe(false)
  expect(down({ key: "Enter", repeat: true })).toBe(true)
  expect(down({ key: " ", repeat: true })).toBe(true)
  box.remove()
})

it("gives the focus back when a dialog no button opened closes", async () => {
  await overview()
  const link = screen.getByRole("link", { name: "Runs" })
  link.focus()
  await key("?")
  expect(screen.getByRole("dialog").contains(document.activeElement)).toBe(true)
  await key("Escape")
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
  await waitFor(() => expect(document.activeElement).toBe(link))
})

it("gives a list one stop: the arrows move, Tab goes on", async () => {
  await open("/runs", "grid")
  const grid = await screen.findByRole("grid", { name: "Runs" })
  const rows = within(grid).getAllByRole("row").slice(1)
  expect(grid.tabIndex).toBe(0)
  expect(rows.map((r) => r.tabIndex)).toEqual([-1, -1, -1, -1])
  // The key comes to the list, which hands the focus to a row.
  act(() => grid.focus())
  expect(document.activeElement).toBe(rows[0])
  await key("ArrowDown")
  expect(document.activeElement).toBe(rows[1])
  expect(grid.tabIndex).toBe(-1)
  // What is under the rows is not a part of the table.
  const more = screen.getByRole("button", { name: /Load more/ })
  expect(grid.contains(more)).toBe(false)
})

it("goes to the page's content when a link that opened it is gone", async () => {
  await open("/runs", "grid")
  const row = screen.getAllByRole("row")[1]
  row.focus()
  fireEvent.click(row)
  await waitFor(() => expect(row.isConnected).toBe(false))
  await waitFor(() =>
    expect(document.activeElement).toBe(screen.getByRole("main"))
  )
})

it("says on the overview what waits in the apps too", async () => {
  appWaits = 2
  await overview()
  const link = await screen.findByRole("link", { name: "2 wait in their apps" })
  expect(link.getAttribute("href")).toBe("/approvals")
  expect(text(document.body)).not.toContain("Nothing needs attention")
})

it("does not ask for the waits of the apps without the project's key", async () => {
  projectKey = false
  const read = serve(answer)
  await overview()
  await screen.findByText("Nothing needs attention")
  expect(read.filter((p) => p.includes("include=app"))).toEqual([])
})

it("gives the focus to the first new row when the last rows are read", async () => {
  const page = (from: number, next: string | null = null) => ({
    ...runs,
    next_before: next,
    runs: runs.runs.slice(from, from + 2),
  })
  serve((url) =>
    url.pathname === "/v1/runs" && url.searchParams.get("limit") !== "1"
      ? url.searchParams.has("before")
        ? page(2)
        : page(0, "2020-01-01T00:00:00Z")
      : answer(url)
  )
  await open("/runs", "grid")
  const more = await screen.findByRole("button", { name: "Load more" })
  more.focus()
  fireEvent.click(more)
  await waitFor(() => expect(screen.getAllByRole("row")).toHaveLength(5))
  await waitFor(() =>
    expect(document.activeElement).toBe(screen.getAllByRole("row")[3])
  )
})

it("gives the focus back to Filter when a filter is left or taken away", async () => {
  await open("/runs?min_cost=1", "grid")
  fireEvent.click(screen.getByRole("button", { name: /^Remove filter cost/ }))
  expect(document.activeElement).toBe(
    screen.getByRole("button", { name: "Filter" })
  )
})
