// The waterfall's state that other parts of a page need too: the model
// and the axis. A run page calls useTraceView once, gives the result to
// <TraceWaterfall view=…> and reads `stats` for its stat strip.

import * as React from "react"

import { buildStructure, statsOf, withNow } from "./model"
import type { TraceInput, TraceModel, TraceStats } from "./model"
import { makeScale } from "./scale"
import type { TimeScale } from "./scale"

export interface TraceView {
  model: TraceModel
  scale: TimeScale
  stats: TraceStats
  /** The run is still going and the view follows it. */
  live: boolean
  /** Something ends at "now" (the run goes on, or a wait on a person is
   * open): the view's clock ticks, and with it every open row, the axis
   * and `stats.elapsed`. */
  ticking: boolean
  /** Time spent waiting on a person so far, open waits up to now. */
  waitingMs: number
}

const TICK_MS = 200

/** useNowWhile ticks while `on`, and keeps the last value after. */
function useNowWhile(on: boolean, start?: number): number {
  const [now, setNow] = React.useState(() => start ?? Date.now())
  React.useEffect(() => {
    if (!on) return
    setNow(Date.now())
    const t = setInterval(() => setNow(Date.now()), TICK_MS)
    return () => clearInterval(t)
  }, [on])
  return now
}

export function useTraceView(input: TraceInput): TraceView {
  const live = !!input.running
  // The tree from the data alone; the clock is laid over it each tick
  // (withNow, linear in the rows).
  const structure = React.useMemo(
    () => buildStructure(input),
    // The input's fields are the dependencies: callers build the object
    // inline.
    [
      input.spans,
      input.rootRunId,
      input.chain,
      input.waits,
      input.live,
      input.unknown,
      input.liveRuns,
      input.compactions,
      input.costs,
      input.stepCosts,
      input.root?.label,
      input.root?.secondary,
      input.root?.started,
      input.running,
    ]
  )
  // The clock ticks while anything ends at now: the run goes on, or it
  // waits on a person (a parked run reports nothing, but its wait grows).
  const ticking = live || structure.open.length > 0
  const clock = useNowWhile(ticking, input.now)
  const now = ticking ? clock : input.now
  const model = React.useMemo(
    () => withNow(structure, now ?? Date.now()),
    [structure, now]
  )
  const waitingMs = React.useMemo(() => {
    const end = now ?? Date.now()
    return model.waits.reduce(
      (n, w) => n + Math.max(0, (w.to ?? end) - w.from),
      0
    )
  }, [model.waits, now])
  const scale = React.useMemo(
    () => makeScale(model.t0, model.t1, model.waits),
    [model.t0, model.t1, model.waits]
  )
  const stats = React.useMemo(() => statsOf(model), [model])

  return { model, scale, stats, live, ticking, waitingMs }
}
