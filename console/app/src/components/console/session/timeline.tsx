import { useQuery } from "@tanstack/react-query"
import { ArrowLeftIcon, ArrowRightIcon } from "lucide-react"
import * as React from "react"

import { ErrorState, LoadingRows } from "@/components/console/empty-state"
import {
  TraceWaterfall,
  useTraceView,
} from "@/components/console/trace-waterfall"
import type { Measure } from "@/components/console/trace-waterfall"
import { Button } from "@/components/ui/button"
import { useMe } from "@/lib/actor"
import { q } from "@/lib/api/queries"
import { STEPS_PAGE, spansPageQuery } from "@/lib/api/steps"
import type { StreamState } from "@/lib/api/stream"
import type { RunDetail, StepLines } from "@/lib/api/types"
import { count } from "@/lib/format"
import { usePref } from "@/lib/prefs"
import type { Selection } from "@/lib/search"

import { timelineOf } from "./timeline-input"
import type { TurnItem } from "./turn"
import { placeId, stepLabel, useWorkspace } from "./workspace-context"

const MEASURES: { value: Measure; label: string }[] = [
  { value: "time", label: "Time" },
  { value: "tokens", label: "Tokens" },
  { value: "cost", label: "Cost" },
]
const NO_PAGE: StepLines = {
  total: 0,
  prev_from: null,
  next_from: null,
  steps: [],
}

/** TurnTimeline: when each step of one turn ran, a hundred steps at a
 * time. */
export function TurnTimeline({
  item,
  items,
  runs,
  stream,
}: {
  item: TurnItem
  items: readonly TurnItem[]
  /** The runs of a page that is no session. */
  runs?: readonly RunDetail[]
  stream: StreamState
}) {
  const { session, stepsOf, chosen, choose } = useWorkspace()
  const me = useMe()
  const { turn, position } = item
  const turnKey = session ? turn.key : undefined
  const mine = chosen.turn === turnKey
  const [stored, setMeasure] = usePref("wb.timeline.measure", "time")
  const measure = MEASURES.find((m) => m.value === stored)?.value ?? "time"
  // A run a call started is on the page of that call.
  const nested = useQuery({
    ...q.run(chosen.run ?? ""),
    enabled: mine && chosen.run !== undefined,
  })
  const step = !mine
    ? undefined
    : chosen.run
      ? nested.data?.parent_step
      : chosen.step
  const at =
    step === undefined ? undefined : Math.floor(step / STEPS_PAGE) * STEPS_PAGE
  const of = React.useMemo(() => stepsOf(turn.key), [stepsOf, turn.key])
  const page = useQuery({
    ...spansPageQuery(of, at, item.revision),
    enabled: turn.run_count > 0,
  })
  const doc = useQuery({
    ...q.turn(session ?? { session_id: "" }, turn.key),
    enabled: !!session && turn.run_count > 0,
  })
  const data = page.data
  const line = React.useMemo(
    () =>
      timelineOf({
        turn,
        page: data ?? NO_PAGE,
        nested: doc.data?.nested ?? runs?.flatMap((r) => r.children) ?? [],
        compactions:
          doc.data?.compactions ??
          runs?.flatMap((r) =>
            r.compactions.map((c) => ({ ...c, run_id: r.id }))
          ) ??
          [],
        me,
      }),
    [turn, data, doc.data, runs, me]
  )
  const view = useTraceView(line.trace)
  const { model } = view
  // Both ways: the row of a place, and the place of a row.
  const rowOf = React.useMemo(() => {
    const out = new Map<string, string>()
    for (const n of model.nodes) {
      const place = line.placeOf(n)
      if (!place) continue
      const id = placeId({ ...place, turn: turnKey })
      if (!out.has(id)) out.set(id, n.id)
    }
    return out
  }, [model.nodes, line, turnKey])
  const selected = mine ? rowOf.get(placeId(chosen)) : undefined

  const i = items.indexOf(item)
  const goTurn = (to: TurnItem | undefined) =>
    to && choose({ turn: to.turn.key })
  const first = data?.steps.at(0)?.step
  const lastStep = data?.steps.at(-1)?.step
  return (
    <div className="flex h-full min-h-0 flex-col gap-2 p-3">
      <div className="flex flex-none flex-wrap items-center gap-x-2 gap-y-1.5">
        {session && (
          <>
            <Button
              size="icon-sm"
              variant="secondary"
              aria-label="Previous turn"
              disabled={i <= 0}
              onClick={() => goTurn(items[i - 1])}
            >
              <ArrowLeftIcon />
            </Button>
            <Button
              size="icon-sm"
              variant="secondary"
              aria-label="Next turn"
              disabled={i < 0 || i >= items.length - 1}
              onClick={() => goTurn(items[i + 1])}
            >
              <ArrowRightIcon />
            </Button>
          </>
        )}
        <h2 className="min-w-0 flex-1 basis-40 truncate text-sm">
          {session && (
            <span className="font-medium">
              Turn {position} of {items.at(-1)?.position}{" "}
            </span>
          )}
          <span className="text-muted-foreground">{turn.input}</span>
        </h2>
        <span id="bars-show" className="text-xs text-muted-foreground">
          Bars show
        </span>
        <div
          role="group"
          aria-labelledby="bars-show"
          className="inline-flex h-7 flex-none items-center gap-0.5 rounded-input border bg-muted p-0.5"
        >
          {MEASURES.map((m) => (
            <button
              key={m.value}
              type="button"
              aria-pressed={measure === m.value}
              onClick={() => setMeasure(m.value)}
              className="h-full rounded-[4px] px-2 text-xs font-medium text-muted-foreground outline-none hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring aria-pressed:bg-background aria-pressed:text-foreground aria-pressed:shadow-tab-active"
            >
              {m.label}
            </button>
          ))}
        </div>
      </div>
      {data && first !== undefined && lastStep !== undefined && (
        <Pages
          data={data}
          first={first}
          last={lastStep}
          onGo={(n) => choose({ turn: turnKey, step: n })}
        />
      )}
      {page.error && !data ? (
        <ErrorState
          error={page.error}
          what="This timeline"
          onRetry={() => void page.refetch()}
        />
      ) : !data && turn.run_count > 0 ? (
        <LoadingRows rows={6} />
      ) : (
        <TraceWaterfall
          id="turn"
          view={view}
          measure={measure}
          selected={selected}
          stream={stream}
          className="min-h-0 flex-1"
          empty={
            <p className="p-3 text-xs text-muted-foreground">
              No step of this turn has been reported yet.
            </p>
          }
          onSelect={(id) => {
            const node = id === undefined ? undefined : model.byId.get(id)
            const place: Selection | undefined = node && line.placeOf(node)
            choose(
              place
                ? { ...place, turn: turnKey }
                : turnKey
                  ? { turn: turnKey }
                  : undefined
            )
          }}
        />
      )}
      {line.untimed.length > 0 && (
        <p className="flex-none text-xs text-muted-foreground">
          No time is recorded, so there is no bar, for{" "}
          {line.untimed.map(({ name, at: place }, n) => (
            <React.Fragment key={placeId(place)}>
              {n > 0 && ", "}
              <button
                type="button"
                className="rounded-sm font-mono text-foreground underline underline-offset-2 outline-none focus-visible:outline-2 focus-visible:outline-ring"
                onClick={() => choose({ ...place, turn: turnKey })}
              >
                {name}
              </button>{" "}
              {stepLabel(session ? position : undefined, place.step ?? 0)}
            </React.Fragment>
          ))}
          .
        </p>
      )}
      {data?.spans_more && (
        <p className="flex-none text-xs text-muted-foreground">
          These steps hold more than one answer reads: some rows are missing
          here.
        </p>
      )}
    </div>
  )
}

/** Pages: which steps are drawn, and the ways to the ones around them. */
function Pages({
  data,
  first,
  last,
  onGo,
}: {
  data: StepLines
  first: number
  last: number
  onGo: (step: number) => void
}) {
  if (data.prev_from === null && data.next_from === null) return null
  return (
    <div className="flex flex-none items-center gap-2 text-xs text-muted-foreground">
      <Button
        size="sm"
        variant="secondary"
        disabled={data.prev_from === null}
        onClick={() => onGo(first - 1)}
      >
        Earlier steps
      </Button>
      <span className="font-mono tabular-nums">
        {count(first + 1)} to {count(last + 1)} of {count(data.total)}
      </span>
      <Button
        size="sm"
        variant="secondary"
        disabled={data.next_from === null}
        onClick={() => onGo(last + 1)}
      >
        Later steps
      </Button>
    </div>
  )
}
