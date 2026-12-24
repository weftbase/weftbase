import { useQuery } from "@tanstack/react-query"
import { Link } from "@tanstack/react-router"
import { GitForkIcon } from "lucide-react"
import * as React from "react"

import { Button } from "@/components/ui/button"
import { q } from "@/lib/api/queries"
import { TURNS_PAGE } from "@/lib/api/sessions"
import type { SessionRef } from "@/lib/api/types"
import { count } from "@/lib/format"
import { sessionLink } from "@/lib/search"

import { MarkerLine } from "./marker"
import { positionOfTurn, sessionTitle } from "./model"
import type { Item } from "./model"
import { TurnBlock, firstStep, lastStep } from "./turn"
import type { TurnItem } from "./turn"
import { findPlace, placeId, useWorkspace } from "./workspace-context"

/** How near its end the page counts as being there. */
const END_PX = 48

/** Conversation: the session as a person reads it, top to bottom. It
 * opens at its end and stays there while new steps arrive, until the
 * reader scrolls away; a place that is chosen is brought into view. */
export function Conversation({
  items,
  marksCapped,
  earlier,
}: {
  items: readonly Item[]
  marksCapped: boolean
  /** Reads the turns before the first one shown. */
  earlier: { read: () => void; pending: boolean; failed: boolean }
}) {
  const { session, chosen } = useWorkspace()
  const chosenId = placeId(chosen)
  const none = chosenId === placeId({})
  const scroller = React.useRef<HTMLDivElement>(null)
  const content = React.useRef<HTMLDivElement>(null)
  const atEnd = React.useRef(none)
  /** The chosen place still to be brought into view. */
  const wanted = React.useRef<string>(undefined)

  const settle = React.useEffectEvent(() => {
    const el = scroller.current
    if (!el) return
    if (wanted.current !== undefined) {
      const hit = findPlace(el, chosen)
      if (!hit) return
      // The step may come with a page that is not read yet: until it is
      // there the turn is shown.
      if (hit.dataset.place === wanted.current) wanted.current = undefined
      // A turn is shown from its message on.
      const block = chosen.step === undefined ? "start" : "center"
      hit.scrollIntoView?.({ block })
      atEnd.current = false
    } else if (atEnd.current) el.scrollTop = el.scrollHeight
  })

  // The content grows as turns and steps are read.
  React.useEffect(() => {
    if (!content.current || typeof ResizeObserver === "undefined") return
    const ro = new ResizeObserver(() => settle())
    ro.observe(content.current)
    return () => ro.disconnect()
  }, [])

  React.useLayoutEffect(() => {
    const el = scroller.current
    if (!el) return
    wanted.current = undefined
    if (none) return
    // What was chosen here is already where the reader looks.
    const hit = findPlace(el, chosen)
    if (hit?.dataset.place === chosenId && isInside(el, hit)) return
    wanted.current = chosenId
    settle()
  }, [chosenId, none])

  return (
    <div
      ref={scroller}
      data-conversation
      onScroll={(e) => {
        const el = e.currentTarget
        atEnd.current =
          el.scrollHeight - el.scrollTop - el.clientHeight < END_PX
      }}
      onWheel={() => {
        // The reader took over.
        wanted.current = undefined
      }}
      className="@container h-full min-h-0 overflow-auto"
    >
      <div
        ref={content}
        className="mx-auto flex w-full max-w-[860px] flex-col gap-5 px-3 pt-4 pb-10"
      >
        {marksCapped && (
          <p className="pl-[56px] text-xs text-muted-foreground">
            This session has more records than one answer reads: the lines
            between the messages are its first ones only.
          </p>
        )}
        {items.map((item, at) => {
          switch (item.type) {
            case "older": {
              const n = Math.min(TURNS_PAGE, item.count)
              return (
                <div
                  key={item.key}
                  className="flex items-center justify-center gap-2 text-xs text-muted-foreground"
                >
                  <Button
                    size="sm"
                    variant="secondary"
                    disabled={earlier.pending}
                    onClick={earlier.read}
                  >
                    {earlier.pending
                      ? "Loading…"
                      : `Show ${count(n)} earlier ${n === 1 ? "turn" : "turns"}`}
                  </Button>
                  <span>
                    {earlier.failed
                      ? "The earlier turns could not be read."
                      : `${count(item.count)} not shown`}
                  </span>
                </div>
              )
            }
            case "origin":
              return (
                <ForkedFrom
                  key={item.key}
                  session={{
                    session_id: item.session,
                    namespace: session?.namespace,
                  }}
                  turn={item.turn}
                />
              )
            case "gap":
              return (
                <p
                  key={item.key}
                  className="pl-[56px] text-xs text-subtle-foreground @max-[600px]:pl-[44px]"
                >
                  {item.text}
                </p>
              )
            case "mark": {
              const before = turnBefore(items, at)
              const after = turnAfter(items, at)
              return (
                <div
                  key={item.key}
                  className="pl-[56px] @max-[600px]:pl-[44px]"
                >
                  <MarkerLine
                    marker={item.marker}
                    namespace={session?.namespace}
                    sides={{
                      before: before && lastStep(before),
                      after: after && firstStep(after),
                    }}
                  />
                </div>
              )
            }
            case "turn":
              return (
                <TurnBlock
                  key={item.key}
                  item={item}
                  before={turnBefore(items, at)}
                  after={turnAfter(items, at)}
                />
              )
          }
        })}
      </div>
    </div>
  )
}

/** The turns the conversation went through: what was rolled back is no
 * neighbour of what followed. */
const onPath = (i: Item): i is TurnItem => i.type === "turn" && !i.offPath
const turnBefore = (items: readonly Item[], n: number) =>
  items.slice(0, n).findLast(onPath)
const turnAfter = (items: readonly Item[], n: number) =>
  items.slice(n + 1).find(onPath)

const isInside = (box: HTMLElement, el: HTMLElement) => {
  const a = box.getBoundingClientRect()
  const b = el.getBoundingClientRect()
  return b.top >= a.top && b.bottom <= a.bottom
}

/** ForkedFrom: where a forked session came from, said once above its
 * first turn, with the turn it was forked after once that is known. */
function ForkedFrom({ session, turn }: { session: SessionRef; turn?: number }) {
  const origin = useQuery({ ...q.session(session), retry: false })
  const turns = useQuery({
    ...q.conversationWindow(session),
    enabled: turn !== undefined,
    retry: false,
  })
  const at =
    turn !== undefined && turns.data
      ? positionOfTurn(turns.data, turn)
      : undefined
  return (
    <p className="flex min-w-0 flex-wrap items-center gap-x-1.5 pl-[56px] text-xs text-muted-foreground @max-[600px]:pl-[44px]">
      <GitForkIcon aria-hidden className="size-3.5 flex-none" />
      <span>Forked from</span>
      <Link
        {...sessionLink(session, { turn: at?.key })}
        className="max-w-full min-w-0 truncate rounded-sm py-1 text-foreground underline underline-offset-2 outline-none focus-visible:outline-2 focus-visible:outline-ring"
      >
        {origin.data ? sessionTitle(origin.data) : session.session_id}
      </Link>
      {at && <span>at turn {at.position}.</span>}
      <span>The turns before are there.</span>
    </p>
  )
}
