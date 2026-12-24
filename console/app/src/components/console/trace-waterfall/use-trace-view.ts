// The waterfall's state that other parts of a page need too: the model
// and the axis. A page calls useTraceView once and gives the result to
// <TraceWaterfall view=…>.

import * as React from "react"

import { serverNow } from "@/lib/clock"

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
}

const TICK_MS = 200

/** useNowWhile ticks while `on`, and keeps the last value after. */
function useNowWhile(on: boolean, start?: number): number {
  const [now, setNow] = React.useState(() => start ?? serverNow())
  React.useEffect(() => {
    if (!on) return
    setNow(serverNow())
    const t = setInterval(() => setNow(serverNow()), TICK_MS)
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
    () => withNow(structure, now ?? serverNow()),
    [structure, now]
  )
  const scale = React.useMemo(
    () => makeScale(model.t0, model.t1, model.waits),
    [model.t0, model.t1, model.waits]
  )
  const stats = React.useMemo(() => statsOf(model), [model])

  return { model, scale, stats, live, ticking }
}
