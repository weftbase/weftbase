import * as React from "react"

import { onClock, serverNow } from "@/lib/clock"
import { ago, dateTime } from "@/lib/format"

// One clock for every RelativeTime on the page: a tick every 10 s.
const listeners = new Set<() => void>()
let now = serverNow()
let timer: ReturnType<typeof setInterval> | undefined

const tick = () => {
  now = serverNow()
  listeners.forEach((f) => f())
}
onClock(tick)

function subscribe(l: () => void) {
  listeners.add(l)
  timer ??= setInterval(tick, 10_000)
  return () => {
    listeners.delete(l)
    if (listeners.size === 0) {
      clearInterval(timer)
      timer = undefined
    }
  }
}

/** useNow is the shared clock (ms, the server's time), for durations of things still going. */
export function useNow(): number {
  return React.useSyncExternalStore(
    subscribe,
    () => now,
    () => now
  )
}

/** RelativeTime: "5m ago", kept current; the exact time is the title.
 * `sentence`: it ends a sentence ("Approved by you just now"), where
 * a table cell's "now" reads "just now". */
export function RelativeTime({
  time,
  className,
  sentence = false,
}: {
  time: string | null | undefined
  className?: string
  sentence?: boolean
}) {
  const t = useNow()
  if (!time) return <span className={className}>—</span>
  const text = ago(time, Math.max(t, serverNow()))
  return (
    <time dateTime={time} title={dateTime(time)} className={className}>
      {sentence && text === "now" ? "just now" : text}
    </time>
  )
}
