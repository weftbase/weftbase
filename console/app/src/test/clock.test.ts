// The server's time, worked out from the Date of its answers.
import { afterEach, beforeEach, expect, it, vi } from "vitest"

import { hearDate, serverNow } from "@/lib/clock"

const T = Date.parse("2026-01-01T00:00:00Z")
beforeEach(() => {
  vi.useFakeTimers({ now: T })
})
afterEach(() => {
  hearDate(new Date(Date.now()).toUTCString(), Date.now(), Date.now())
  vi.useRealTimers()
})
/** An answer of a server whose clock is `by` ahead; it took `ms`. */
const answer = (by: number, ms = 20) => {
  const sent = Date.now()
  vi.advanceTimersByTime(ms)
  hearDate(new Date(Date.now() + by).toUTCString(), sent, Date.now())
}
const off = () => serverNow() - Date.now()

it("is this computer's time where both agree", () => {
  answer(0)
  expect(off()).toBe(0)
})

it("comes closer with each answer, and does not swing within a second", () => {
  answer(-20 * 60_000)
  for (let i = 0; i < 40; i++) {
    vi.advanceTimersByTime(137)
    answer(-20 * 60_000)
  }
  const at = off()
  expect(Math.abs(at + 20 * 60_000)).toBeLessThan(150)
  vi.advanceTimersByTime(500)
  answer(-20 * 60_000)
  expect(off()).toBe(at)
})

it("follows a clock that is set right meanwhile", () => {
  answer(20 * 60_000)
  answer(0)
  expect(Math.abs(off())).toBeLessThanOrEqual(1020)
})

it("ignores an answer without a date", () => {
  answer(60_000)
  const at = off()
  hearDate(null, Date.now(), Date.now())
  hearDate("yesterday", Date.now(), Date.now())
  expect(off()).toBe(at)
})
