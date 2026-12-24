// The server's time. What expires, and how long ago something was, is
// counted by it: a computer's own clock can be wrong by minutes.

import * as React from "react"

/** How far the server's clock is ahead of this computer's, in ms. */
let ahead = 0
const listeners = new Set<() => void>()

/** serverNow: what time it is on the server; until it has answered once,
 * on this computer. */
export const serverNow = (): number => Date.now() + ahead

/** hearDate takes the Date of an answer that was asked for at `sent` and
 * came at `came` (Date.now()). It has whole seconds and was written at
 * some time between the two: what is known already stays when it agrees,
 * so that a countdown does not swing. */
export function hearDate(date: string | null, sent: number, came: number) {
  const t = Date.parse(date ?? "")
  if (Number.isNaN(t)) return
  const next = Math.min(Math.max(ahead, t - came), t + 1000 - sent)
  if (next === ahead) return
  ahead = next
  listeners.forEach((f) => f())
}

/** onClock calls `f` when the server's clock turns out to be another. */
export function onClock(f: () => void): () => void {
  listeners.add(f)
  return () => listeners.delete(f)
}

/** useAhead: how far the server's clock is ahead of this computer's. */
export const useAhead = (): number =>
  React.useSyncExternalStore(
    onClock,
    () => ahead,
    () => 0
  )
