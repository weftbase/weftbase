import { ChevronRightIcon, HourglassIcon } from "lucide-react"
import * as React from "react"

import { useNow } from "@/components/console/relative-time"
import { StatusDot } from "@/components/console/status"
import { useSteps } from "@/lib/api/steps"
import { SESSION_LABEL, STATUS_LABEL } from "@/lib/api/status"
import { serverNow } from "@/lib/clock"
import { dateTime } from "@/lib/format"
import { cn } from "@/lib/utils"

import { LongText } from "./long-text"
import { MarkerLine, SessionLink } from "./marker"
import { summaryParts, summaryTitle } from "./model"
import type { Item, TurnNote } from "./model"
import { Steps } from "./steps"
import { placeId, stepLabel, useWorkspace } from "./workspace-context"

export type TurnItem = Extract<Item, { type: "turn" }>

/** TurnBlock: one turn of the conversation: the user's message, the
 * steps the agent took with their calls, and its answer, or in words
 * why there is none. */
export function TurnBlock({
  item,
  before,
  after,
}: {
  item: TurnItem
  /** The turns of the conversation around it. */
  before?: TurnItem
  after?: TurnItem
}) {
  const { session, stepsOf, chosen, choose } = useWorkspace()
  const { turn, note, markers } = item
  const position = session ? item.position : undefined
  const turnKey = session ? turn.key : undefined
  const here = chosen.turn === turnKey
  const { ref, near } = useNear()
  // A turn that was rolled back is no part of the conversation that
  // followed: one line, until it is opened.
  const [unfolded, setUnfolded] = React.useState(false)
  const folded = item.offPath && !unfolded && !(here && chosen.turn)
  const of = React.useMemo(() => stepsOf(turn.key), [stepsOf, turn.key])
  const now = useNow()
  const { data: steps } = useSteps(of, {
    revision: item.revision,
    enabled: near && !folded && turn.run_count > 0,
  })
  // What the turn before ended with: another version may have taken over.
  const last = useSteps(
    React.useMemo(
      () => stepsOf(before?.turn.key ?? ""),
      [stepsOf, before?.turn.key]
    ),
    {
      revision: before?.revision ?? "",
      enabled: near && !folded && !!before && before.turn.run_count > 0,
    }
  ).data
  const ahead = last?.next === null ? last.steps.at(-1) : undefined
  // The step that failed says why itself.
  const end = steps?.next === null ? steps.steps.at(-1) : undefined
  // The last step says it itself.
  const said = end?.error !== undefined
  const working = turn.status === "running" && end?.status === "running"

  if (folded)
    return (
      <article
        data-place={placeId({ turn: turnKey })}
        aria-label={`Turn ${item.position}, rolled back`}
        className="opacity-60"
      >
        <button
          type="button"
          aria-expanded={false}
          onClick={() => setUnfolded(true)}
          className="flex h-7 w-full min-w-0 items-center gap-1.5 rounded-input border border-dashed px-2 text-left text-xs text-muted-foreground outline-none hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring"
        >
          <ChevronRightIcon aria-hidden className="size-3.5 flex-none" />
          <span className="flex-none font-mono">{item.position}</span>
          <span className="flex-none">
            Rolled back
            {item.endedBy ? ` by turn ${item.endedBy}` : ""}
          </span>
          <span className="min-w-0 truncate text-subtle-foreground">
            {turn.input}
          </span>
        </button>
      </article>
    )

  const chosenTurn =
    !!turnKey && here && !chosen.run && chosen.step === undefined
  return (
    <article
      ref={ref}
      data-place={placeId({ turn: turnKey })}
      aria-label={session ? `Turn ${item.position}` : "The run"}
      className={cn(
        "flex min-w-0 flex-col gap-1",
        item.offPath && "opacity-60"
      )}
    >
      <div className="grid grid-cols-[minmax(40px,max-content)_minmax(0,1fr)] gap-x-2.5 @max-[600px]:grid-cols-[minmax(28px,max-content)_minmax(0,1fr)]">
        {session ? (
          <button
            type="button"
            aria-label={`Turn ${item.position}`}
            aria-pressed={chosenTurn}
            title={
              dateTime(turn.started) +
              (turn.turn > 0 && turn.turn !== item.position
                ? ` · numbered ${turn.turn} by its session`
                : "")
            }
            onClick={() => choose({ turn: turnKey })}
            className={cn(
              "mt-1.5 h-6 rounded-sm pr-1 text-right font-mono text-xs text-muted-foreground tabular-nums outline-none hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring",
              chosenTurn &&
                "bg-muted font-semibold text-foreground underline underline-offset-2"
            )}
          >
            {item.position}
          </button>
        ) : (
          <span />
        )}
        <div className="min-w-0 rounded-alert bg-muted px-3 py-2">
          {turn.input ? (
            <LongText text={turn.input} />
          ) : (
            <span className="text-sm text-muted-foreground">
              {turn.input_known
                ? "(empty message)"
                : "The message was not recorded."}
            </span>
          )}
        </div>
      </div>

      {turn.run_count > 0 ? (
        <div
          // Keeps its place until its steps are read.
          style={
            near ? undefined : { minHeight: Math.min(turn.steps, 100) * 32 }
          }
          className="flex min-w-0 flex-col gap-1"
        >
          <Steps
            of={of}
            revision={item.revision}
            position={position}
            turnKey={turnKey}
            markers={markers}
            reply={turn.reply}
            typedReply={turn.stopped_by === "output_submitted"}
            before={
              before &&
              ahead && {
                of: stepsOf(before.turn.key),
                line: ahead,
                at: { turn: before.turn.key, step: ahead.step },
                label: stepLabel(before.position, ahead.step),
              }
            }
            after={after && firstStep(after)}
            enabled={near}
          />
        </div>
      ) : (
        markers.map((m) => (
          <div key={m.key} className="pl-[56px] @max-[600px]:pl-[44px]">
            <MarkerLine marker={m} namespace={session?.namespace} />
          </div>
        ))
      )}

      {item.open
        .filter((c) => c.call.session_id)
        .map((c) => (
          <p
            key={c.key}
            className="flex min-w-0 flex-wrap items-center gap-x-1.5 pl-[56px] text-xs text-warning-foreground @max-[600px]:pl-[44px]"
          >
            <HourglassIcon aria-hidden className="size-3.5 flex-none" />A
            session it started waits for a decision:
            <span className="font-mono">{c.call.tool}</span>
            <SessionLink
              session={{
                session_id: c.call.session_id!,
                namespace: session?.namespace,
              }}
            />
          </p>
        ))}
      {note && !working && turn.stopped_by !== "output_submitted" && (
        <Note note={said ? { ...note, detail: undefined } : note} />
      )}
      <p
        title={summaryTitle(turn)}
        className="flex flex-wrap items-center gap-x-2 pl-[56px] text-xs text-subtle-foreground @max-[600px]:pl-[44px]"
      >
        {turn.status !== "succeeded" && (
          <span className="flex items-center gap-1.5">
            <StatusDot state={turn.status} session={!!session} />
            {(session ? SESSION_LABEL : STATUS_LABEL)[turn.status]}
          </span>
        )}
        <span className="font-mono tabular-nums">
          {summaryParts(
            { ...turn, steps: steps?.total ?? turn.steps },
            Math.max(now, serverNow())
          ).join(" · ")}
        </span>
      </p>
    </article>
  )
}

/** firstStep: the place of a turn's first step, when it has one. */
export const firstStep = ({ turn, position }: TurnItem) =>
  turn.run_count > 0 && turn.steps > 0
    ? { at: { turn: turn.key, step: 0 }, label: stepLabel(position, 0) }
    : undefined

/** lastStep: the place of its last one. */
export const lastStep = ({ turn, position }: TurnItem) =>
  turn.run_count > 0 && turn.steps > 0
    ? {
        at: { turn: turn.key, step: turn.steps - 1 },
        label: stepLabel(position, turn.steps - 1),
      }
    : undefined

function Note({ note }: { note: TurnNote }) {
  return (
    <div className="flex flex-col gap-1 px-1.5 pl-[56px] text-sm @max-[600px]:pl-[44px]">
      <p
        className={cn(
          "text-muted-foreground",
          note.tone === "danger" && "text-danger-foreground"
        )}
      >
        {note.text}
      </p>
      {note.detail && (
        <p className="font-mono text-xs break-words text-muted-foreground">
          {note.detail}
        </p>
      )}
    </div>
  )
}

/** useNear: has the element been near what is on screen? Once true it
 * stays: what was read stays read. */
function useNear() {
  const [near, setNear] = React.useState(
    typeof IntersectionObserver === "undefined"
  )
  const ref = React.useCallback((el: HTMLElement | null) => {
    if (!el || typeof IntersectionObserver === "undefined") return
    const io = new IntersectionObserver(
      (es) => {
        if (!es.some((e) => e.isIntersecting)) return
        setNear(true)
        io.disconnect()
      },
      { rootMargin: "600px" }
    )
    io.observe(el)
    return () => io.disconnect()
  }, [])
  return { ref, near }
}
