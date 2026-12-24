import { useQuery, useQueryClient } from "@tanstack/react-query"
import * as React from "react"

import {
  EmptyState,
  ErrorState,
  LoadingRows,
} from "@/components/console/empty-state"
import { Button } from "@/components/ui/button"
import { useMe } from "@/lib/actor"
import type { ActorLike } from "@/lib/actor"
import { ENTRIES_PAGE, entriesQuery, growEntries } from "@/lib/api/entries"
import type { SessionMark } from "@/lib/api/types"
import { count, dateTime } from "@/lib/format"
import type { Selection } from "@/lib/search"
import { cn } from "@/lib/utils"

import { recordText } from "./model"
import { useRoving } from "@/components/console/roving"
import type { TurnItem } from "./turn"
import {
  placeId,
  stepLabel,
  useSession,
  useWorkspace,
} from "./workspace-context"

const COLUMNS =
  "grid grid-cols-[64px_52px_124px_minmax(0,1fr)] gap-x-3 px-4 @max-[480px]:grid-cols-[64px_52px_minmax(0,1fr)]"

/** Records: every record the session itself holds, as it was written. */
export function Records({ items }: { items: readonly TurnItem[] }) {
  const session = useSession()
  const { chosen, choose } = useWorkspace()
  const me = useMe()
  const qc = useQueryClient()
  const { data, error, refetch } = useQuery(entriesQuery(session))
  const [state, setState] = React.useState<"" | "reading" | "failed">("")
  const roving = useRoving<HTMLDivElement>("[data-row]")
  // The first row that was asked for: the button may go with the last page,
  // so the focus goes to what it brought.
  const asked = React.useRef<number | undefined>(undefined)
  const held = data?.entries.length ?? 0
  React.useLayoutEffect(() => {
    if (asked.current === undefined || held <= asked.current) return
    roving.ref.current
      ?.querySelectorAll<HTMLElement>("[data-row]")
      [asked.current]?.focus()
    asked.current = undefined
  }, [held, roving.ref])
  const places = React.useMemo(() => placesOf(items), [items])
  if (error && !data)
    return (
      <ErrorState
        error={error}
        what="The records"
        onRetry={() => void refetch()}
      />
    )
  if (!data) return <LoadingRows rows={8} />
  const { entries, total, holes } = data
  if (total === 0)
    return (
      <EmptyState title="No records of its own">
        This session wrote none: they tell of decisions, messages sent while it
        worked, forks and compactions. What each step recorded is in the step,
        under Raw records.
      </EmptyState>
    )
  const left = total - entries.length
  const grow = async () => {
    setState("reading")
    asked.current = entries.length
    try {
      await growEntries(qc, session)
      setState("")
    } catch {
      asked.current = undefined
      setState("failed")
    }
  }
  return (
    <div className="@container h-full overflow-auto">
      {holes.map((h) => (
        <p key={h.hole} className="px-4 pt-3 text-xs text-muted-foreground">
          Some records are missing: {h.reason.replace(/\.$/, "")}.
        </p>
      ))}
      <div
        {...roving}
        role="grid"
        aria-label="Records"
        aria-rowcount={total + 1}
        className="text-xs"
      >
        <div
          role="row"
          className={cn(
            COLUMNS,
            "sticky top-0 z-10 h-7 items-center border-b bg-background"
          )}
        >
          {["Time", "Step", "Record", "What it says"].map((h) => (
            <span
              key={h}
              role="columnheader"
              className="table-head @max-[480px]:last:sr-only"
            >
              {h}
            </span>
          ))}
        </div>
        {entries.map((m, i) => (
          <RecordRow
            key={i}
            n={i}
            mark={m}
            place={places(m)}
            before={entries[i - 1]}
            chosen={chosen.record === i}
            me={me}
            onPick={choose}
          />
        ))}
      </div>
      <div className="flex h-11 items-center gap-2 px-4 text-xs text-muted-foreground">
        {left > 0 && (
          <Button
            size="sm"
            variant="secondary"
            disabled={state === "reading"}
            onClick={() => void grow()}
          >
            {state === "reading"
              ? "Loading…"
              : `Show ${count(Math.min(ENTRIES_PAGE, left))} more`}
          </Button>
        )}
        <span>
          {count(entries.length)} of {count(total)}
        </span>
        {state === "failed" && <span>They could not be read.</span>}
      </div>
    </div>
  )
}

const timeOf = (m: SessionMark) => m.fact_at ?? m.at
const dayOf = (m: SessionMark) => dateTime(timeOf(m)).slice(0, 6)

/** placesOf: what the page calls the step, or the turn, a record is of.
 * A turn that is not loaded has only the number its session gives it. */
function placesOf(items: readonly TurnItem[]) {
  const turns = new Map(items.map((i) => [i.turn.key, i]))
  return (m: SessionMark): string => {
    const item = turns.get(m.turn_key ?? "")
    if (!item) return m.turn ? `no. ${m.turn}` : ""
    const { call_id: call, wait_id: wait } = m.fields
    const step = item.turn.waits.find(
      (w) =>
        (wait !== undefined && w.wait_id === wait) ||
        (call !== undefined && w.call_id === call)
    )?.step
    return typeof step === "number"
      ? stepLabel(item.position, step)
      : String(item.position)
  }
}

const RecordRow = React.memo(function OneRecord({
  n,
  mark: m,
  place,
  before,
  chosen,
  me,
  onPick,
}: {
  n: number
  mark: SessionMark
  place: string
  /** The record before: the day is said where it changes. */
  before?: SessionMark
  chosen: boolean
  me?: ActorLike
  onPick: (at: Selection) => void
}) {
  const pick = () => onPick({ record: n })
  const day = dayOf(m)
  return (
    <div
      role="row"
      data-row
      data-place={placeId({ record: n })}
      aria-rowindex={n + 2}
      aria-selected={chosen}
      tabIndex={-1}
      onClick={pick}
      onKeyDown={(e) => {
        if (e.key !== "Enter" && e.key !== " ") return
        e.preventDefault()
        pick()
      }}
      className={cn(
        COLUMNS,
        "min-h-8 cursor-default items-center border-b border-table-border py-1 outline-none [contain-intrinsic-size:auto_32px] [content-visibility:auto] hover:bg-muted/60 focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring",
        chosen && "bg-muted shadow-[inset_2px_0_0_var(--ring)]"
      )}
    >
      <span
        role="gridcell"
        title={dateTime(timeOf(m))}
        className="font-mono text-muted-foreground tabular-nums"
      >
        {day !== (before && dayOf(before)) && (
          <span className="block">{day}</span>
        )}
        {dateTime(timeOf(m)).slice(-8)}
      </span>
      <span
        role="gridcell"
        title={
          place.startsWith("no.")
            ? "As its session numbers it: this turn is not loaded"
            : undefined
        }
        className="font-mono text-muted-foreground tabular-nums"
      >
        {place}
      </span>
      <span role="gridcell" className="min-w-0 truncate font-mono">
        {m.kind}
      </span>
      <span
        role="gridcell"
        className="line-clamp-2 min-w-0 break-words @max-[480px]:col-span-3"
      >
        {recordText(m, me).text}
      </span>
    </div>
  )
})
