// No request waits for ever (lib/api/http.ts): a write whose answer
// never comes fails after TIMEOUT_MS with a sentence a button can show,
// instead of leaving the button disabled.
import { afterEach, beforeEach, expect, it, vi } from "vitest"

import { ApiError } from "@/lib/api/errors"
import { TIMEOUT_MS, api } from "@/lib/api/http"

beforeEach(() => vi.useFakeTimers())
afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

it("fails a request that gets no answer", async () => {
  // A fetch that only ends when it is aborted: a starved connection.
  vi.stubGlobal(
    "fetch",
    (_url: string, init: RequestInit) =>
      new Promise((_, reject) =>
        init.signal?.addEventListener("abort", () =>
          reject(new DOMException("aborted", "AbortError"))
        )
      )
  )
  const sent = api
    .decideApproval("appr_1", { decision: "approve", args_sha256: "abc" })
    .catch((e: unknown) => e)
  await vi.advanceTimersByTimeAsync(TIMEOUT_MS)
  const err = await sent
  expect(err).toBeInstanceOf(ApiError)
  expect((err as ApiError).code).toBe("timeout")
  expect((err as ApiError).message).toMatch(/did not answer within 20 s/)
  expect((err as ApiError).message).toMatch(/may still have gone through/)
})

/** An answer whose headers come and whose body stops after a piece. */
const stalls = (status: number) => (_url: string, init: RequestInit) =>
  Promise.resolve(
    new Response(
      new ReadableStream({
        start(c) {
          c.enqueue(new TextEncoder().encode('{"id":'))
          init.signal?.addEventListener("abort", () =>
            c.error(new DOMException("aborted", "AbortError"))
          )
        },
      }),
      { status }
    )
  )

it.each([200, 403])("fails a %s whose body stalls", async (status) => {
  vi.stubGlobal("fetch", stalls(status))
  let err: unknown
  void api.cancel("run_1").catch((e: unknown) => (err = e))
  await vi.advanceTimersByTimeAsync(TIMEOUT_MS - 1)
  expect(err).toBeUndefined()
  await vi.advanceTimersByTimeAsync(1)
  expect((err as ApiError).code).toBe("timeout")
  expect((err as ApiError).message).toMatch(/may still have gone through/)
})

it("ends a body that its reader does not want any more", async () => {
  vi.stubGlobal("fetch", stalls(200))
  const ctl = new AbortController()
  let err: unknown
  void api.meta(ctl.signal).catch((e: unknown) => (err = e))
  await vi.advanceTimersByTimeAsync(10)
  ctl.abort()
  await vi.advanceTimersByTimeAsync(10)
  expect((err as Error).name).toBe("AbortError")
})
