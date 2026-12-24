import { ClockIcon } from "lucide-react"
import * as React from "react"

import { serverNow, useAhead } from "@/lib/clock"
import { dateTime } from "@/lib/format"
import { cn } from "@/lib/utils"

const MINUTE = 60_000

/** useLeft: the milliseconds until `expires`; undefined when it never
 * does. It moves each minute, each second of the last one, and at the
 * end itself, by the server's clock. */
export function useLeft(expires: string | undefined): number | undefined {
  const [, tick] = React.useReducer((n: number) => n + 1, 0)
  useAhead()
  const left =
    expires === undefined ? undefined : Date.parse(expires) - serverNow()
  React.useEffect(() => {
    if (left === undefined || !(left > 0)) return
    const unit = left <= MINUTE ? 1000 : MINUTE
    const timer = setTimeout(tick, left % unit || unit)
    return () => clearTimeout(timer)
  })
  return left
}

const leftText = (ms: number): string => {
  if (!(ms > 0)) return "Time is over"
  if (ms <= MINUTE) return `${Math.ceil(ms / 1000)} s left`
  const min = Math.floor(ms / MINUTE)
  if (min < 60) return `${min} min left`
  if (min < 48 * 60) return `${Math.floor(min / 60)} h ${min % 60} min left`
  return `${Math.floor(min / (24 * 60))} days left`
}

/** TimeLeft: "14 min left", counting down. It is no live region: a
 * screen reader reads it when it comes by, not every second. */
export function TimeLeft({
  expires,
  className,
}: {
  expires: string | undefined
  className?: string
}) {
  const left = useLeft(expires)
  if (left === undefined || expires === undefined) return null
  return (
    <time
      dateTime={expires}
      title={dateTime(expires)}
      className={cn(
        "inline-flex flex-none items-center gap-1 text-xs font-medium text-warning-foreground tabular-nums",
        className
      )}
    >
      <ClockIcon aria-hidden className="size-3.5" />
      {leftText(left)}
    </time>
  )
}
