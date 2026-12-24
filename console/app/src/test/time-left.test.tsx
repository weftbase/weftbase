// The time that is left to decide: it moves by itself, and rests when
// there is nothing new to say.
import { act, cleanup, render } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

import { TimeLeft } from "@/components/console/approval/time-left"

beforeEach(() => {
  vi.useFakeTimers({ now: Date.parse("2026-01-01T00:00:00Z") })
})
afterEach(() => {
  cleanup()
  vi.useRealTimers()
})
const inMs = (ms: number) => new Date(Date.now() + ms).toISOString()

it("counts minutes, then the seconds of the last one, then says it is over", () => {
  const { container } = render(<TimeLeft expires={inMs(121_000)} />)
  const after = (ms: number) => {
    act(() => vi.advanceTimersByTime(ms))
    return container.textContent
  }
  expect(after(0)).toBe("2 min left")
  expect(after(1100)).toBe("1 min left")
  expect(after(60_000)).toBe("60 s left")
  expect(after(1000)).toBe("59 s left")
  expect(after(58_000)).toBe("1 s left")
  expect(after(1000)).toBe("Time is over")
  expect(vi.getTimerCount()).toBe(0)
})

it("says hours and days, and nothing for a call that never expires", () => {
  const says = (expires?: string) => {
    const { container } = render(<TimeLeft expires={expires} />)
    return container.textContent
  }
  expect(says(inMs(113 * 60_000))).toBe("1 h 53 min left")
  expect(says(inMs(40 * 24 * 3_600_000))).toBe("40 days left")
  expect(says(undefined)).toBe("")
})
