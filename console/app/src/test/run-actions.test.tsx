// The actions of the workspace: one steer per send, Cancel wherever a run can
// be cancelled (with its error on screen), only web addresses as "Open
// in app", and a delete that leaves no stale cache behind.
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from "@testing-library/react"
import { afterEach, describe, expect, it, vi } from "vitest"

import { ApiError, NO_CODE } from "@/lib/api/errors"
import type * as HttpModule from "@/lib/api/http"
import { RunActions } from "@/components/console/session/actions"
import { appUrl } from "@/components/console/session/header"
import { WorkspaceMenu } from "@/components/console/session/menu"
import type { RunStatus } from "@/lib/api/types"

const { navigate } = vi.hoisted(() => ({ navigate: vi.fn() }))
vi.mock("@tanstack/react-router", () => ({
  useNavigate: () => navigate,
  useRouter: () => ({ state: { location: { href: "/" } } }),
}))
vi.mock("@/components/console/compare/dialog", () => ({
  CompareDialog: () => null,
}))
const { steer, cancel, deleteRun, run } = vi.hoisted(() => ({
  steer: vi.fn(() => new Promise(() => {})), // never answers: in flight
  cancel: vi.fn(),
  deleteRun: vi.fn(),
  run: vi.fn(),
}))
vi.mock("@/lib/api/http", async (orig) => {
  const m = await orig<typeof HttpModule>()
  return { ...m, api: { ...m.api, steer, cancel, deleteRun, run } }
})

afterEach(() => {
  cleanup()
  vi.clearAllMocks()
})

const mount = (status: RunStatus) =>
  render(
    <QueryClientProvider client={new QueryClient()}>
      <RunActions runId="run_1" status={status} />
    </QueryClientProvider>
  )

describe("Send message", () => {
  it("sends one steer for two Ctrl+Enter presses while the first is in flight", async () => {
    mount("running")
    fireEvent.click(screen.getByRole("button", { name: /Send message/ }))
    const box = await screen.findByLabelText("Message")
    fireEvent.change(box, { target: { value: "check the refund" } })
    await act(async () => {
      fireEvent.keyDown(box, { key: "Enter", ctrlKey: true })
    })
    await act(async () => {
      fireEvent.keyDown(box, { key: "Enter", ctrlKey: true }) // or key repeat
    })
    const button = await screen.findByRole("button", { name: /Sending/ })
    expect((button as HTMLButtonElement).disabled).toBe(true)
    expect(steer).toHaveBeenCalledTimes(1)
  })
})

const cancels = async () => {
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }))
  fireEvent.click(await screen.findByRole("button", { name: "Cancel run" }))
}

describe("Cancel", () => {
  it("asks first, and a no changes nothing", async () => {
    mount("waiting")
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }))
    const dialog = await screen.findByRole("dialog")
    expect(dialog.textContent).toMatch(/does not run\. This cannot be undone/)
    // Enter that is pressed once more keeps the run.
    expect(document.activeElement?.textContent).toBe("Keep it")
    fireEvent.click(screen.getByRole("button", { name: "Keep it" }))
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
    expect(cancel).not.toHaveBeenCalled()
  })
  it("cancels once it was said twice", async () => {
    cancel.mockResolvedValueOnce({})
    mount("running")
    await cancels()
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
    expect(cancel).toHaveBeenCalledTimes(1)
  })
  it.each(["queued", "running", "waiting"] as const)(
    "is offered while the run is %s",
    (status) => {
      mount(status)
      expect(screen.getByRole("button", { name: /^Cancel$/ })).toBeTruthy()
    }
  )
  it.each(["succeeded", "failed", "cancelled", "interrupted"] as const)(
    "is not offered once the run is %s",
    (status) => {
      mount(status)
      expect(screen.queryByRole("button", { name: /^Cancel$/ })).toBeNull()
    }
  )
  it("offers Send message only while the run is running", () => {
    mount("waiting")
    expect(screen.queryByRole("button", { name: /Send message/ })).toBeNull()
  })
  it("says why a cancel failed", async () => {
    cancel.mockRejectedValueOnce(
      new ApiError(409, "already_finished", "The run has already finished.")
    )
    mount("waiting")
    await cancels()
    const alert = await screen.findByRole("alert")
    expect(alert.textContent).toMatch(/already finished/)
  })
})

describe("a proxy's no", () => {
  it("is not said to be the server's", async () => {
    cancel.mockRejectedValueOnce(new ApiError(403, NO_CODE, "HTTP 403"))
    mount("running")
    await cancels()
    const alert = await screen.findByRole("alert")
    expect(alert.textContent).toMatch(/^It is not known whether it was done/)
    expect(alert.textContent).not.toMatch(/Not cancelled/)
  })
})

describe("Open in app", () => {
  it("is a link only for http and https addresses", () => {
    expect(appUrl("https://shop.example/orders/1")).toBe(
      "https://shop.example/orders/1"
    )
    expect(appUrl("http://localhost:3000/x")).toBe("http://localhost:3000/x")
    expect(appUrl("javascript:alert(1)")).toBeUndefined()
    expect(appUrl("data:text/html,<b>x</b>")).toBeUndefined()
    expect(appUrl("/relative")).toBeUndefined()
    expect(appUrl(42)).toBeUndefined()
    expect(appUrl(undefined)).toBeUndefined()
  })
})

describe("Delete", () => {
  it("drops the chain's runs, the session, the id lookups and refreshes the rest", async () => {
    deleteRun.mockResolvedValueOnce(undefined)
    const qc = new QueryClient()
    for (const key of [
      ["run", "run_1"],
      ["run", "run_0"],
      ["run", "run_other"],
      ["jump", "runs", "run_1"],
    ])
      qc.setQueryData(key, { id: "x" })
    const spy = vi.spyOn(qc, "invalidateQueries")
    render(
      <QueryClientProvider client={qc}>
        <WorkspaceMenu
          session={{ session_id: "ses_1", namespace: "shop" }}
          run={{
            ids: ["run_0", "run_1"],
            title: "The run of turn 1",
            hasChildren: false,
          }}
        />
      </QueryClientProvider>
    )
    fireEvent.pointerDown(
      screen.getByRole("button", { name: "More actions" }),
      {
        button: 0,
        ctrlKey: false,
      }
    )
    fireEvent.click(await screen.findByRole("menuitem", { name: /Delete run/ }))
    fireEvent.click(await screen.findByRole("button", { name: "Delete run" }))
    await waitFor(() => expect(navigate).toHaveBeenCalled())
    expect(qc.getQueryData(["run", "run_1"])).toBeUndefined()
    expect(qc.getQueryData(["run", "run_0"])).toBeUndefined()
    expect(qc.getQueryData(["jump", "runs", "run_1"])).toBeUndefined()
    expect(qc.getQueryData(["run", "run_other"])).toBeDefined()
    const keys = spy.mock.calls.map((c) => JSON.stringify(c[0]?.queryKey))
    for (const k of [
      ["runs"],
      ["stats"],
      ["sessions"],
      ["session", "shop", "ses_1"],
      ["approvals"],
    ])
      expect(keys).toContain(JSON.stringify(k))
  })

  const ask = async () => {
    render(
      <QueryClientProvider client={new QueryClient()}>
        <WorkspaceMenu
          run={{ ids: ["run_1"], title: "The run", hasChildren: false }}
        />
      </QueryClientProvider>
    )
    fireEvent.pointerDown(
      screen.getByRole("button", { name: "More actions" }),
      { button: 0, ctrlKey: false }
    )
    fireEvent.click(await screen.findByRole("menuitem", { name: /Delete run/ }))
    fireEvent.click(await screen.findByRole("button", { name: "Delete run" }))
  }
  it("looks whether it is gone when no clear answer came", async () => {
    deleteRun.mockRejectedValueOnce(new ApiError(429, NO_CODE, "HTTP 429"))
    run.mockRejectedValueOnce(new ApiError(404, "not_found", "no such run"))
    await ask()
    await waitFor(() => expect(navigate).toHaveBeenCalled())
    expect(run).toHaveBeenCalledWith("run_1")
  })
  it("says that it is not known when it is still there", async () => {
    deleteRun.mockRejectedValueOnce(new ApiError(429, NO_CODE, "HTTP 429"))
    run.mockResolvedValueOnce({ id: "run_1" })
    await ask()
    const alert = await screen.findByRole("alert")
    expect(alert.textContent).toMatch(/^It is not known/)
    expect(navigate).not.toHaveBeenCalled()
  })
  it("does not look when the server refused it", async () => {
    deleteRun.mockRejectedValueOnce(new ApiError(409, "run_active", "x"))
    await ask()
    expect((await screen.findByRole("alert")).textContent).toMatch(/Cancel it/)
    expect(run).not.toHaveBeenCalled()
  })
})
