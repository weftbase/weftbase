import { useQuery, useQueryClient } from "@tanstack/react-query"
import { ArrowRightIcon, ChevronRightIcon, RotateCcwIcon } from "lucide-react"
import * as React from "react"

import { ErrorState, LoadingRows } from "@/components/console/empty-state"
import { JsonView } from "@/components/console/json-view"
import { parseJson } from "@/components/console/run/messages"
import { Button } from "@/components/ui/button"
import { q } from "@/lib/api/queries"
import {
  STEPS_PAGE,
  growSteps,
  revisionOf,
  runSteps,
  stepQuery,
  useSteps,
} from "@/lib/api/steps"
import type { StepsOf, StepsWindow } from "@/lib/api/steps"
import type { CallLine, StepLine } from "@/lib/api/types"
import { count } from "@/lib/format"
import type { Selection } from "@/lib/search"
import { cn } from "@/lib/utils"

import { CallIcon } from "./call-icon"
import { LongText } from "./long-text"
import { MarkerLine, SessionLink } from "./marker"
import type { Marker } from "./model"
import { argsLine, firstLine, outcomeOf, tookOf } from "./words"
import { placeId, stepLabel, useWorkspace } from "./workspace-context"

// The steps of a turn as the conversation shows them: what the agent
// wrote, and each call in one line. A call that started another agent
// opens that agent's steps in place.

export function Steps({
  of,
  revision,
  position,
  turnKey,
  run,
  markers = [],
  reply = null,
  typedReply = false,
  enabled = true,
}: {
  of: StepsOf
  revision: string
  /** The turn's place in the session, for the numbers of its steps. */
  position?: number
  turnKey?: string
  /** The run a call started whose steps these are. */
  run?: string
  /** What else happened, each shown after the step it happened in. */
  markers?: readonly Marker[]
  /** The answer, whole: a step's own text is cut after 4 KiB. */
  reply?: string | null
  /** The answer is the arguments of the last call. */
  typedReply?: boolean
  enabled?: boolean
}) {
  const { chosen, session, choose } = useWorkspace()
  const mine = chosen.turn === turnKey && chosen.run === run
  const steps = useSteps(of, {
    revision,
    want: mine ? chosen.step : undefined,
    enabled,
  })
  const pick = React.useEffectEvent((step: number, call?: string) =>
    choose({ turn: turnKey, run, step, call })
  )
  const [onPick] = React.useState(
    () => (step: number, call?: string) => pick(step, call)
  )
  const w = steps.data
  if (steps.error && !w)
    return (
      <ErrorState
        error={steps.error}
        what="The steps"
        onRetry={() => void steps.refetch()}
      />
    )
  if (!w) return enabled ? <LoadingRows rows={2} /> : null
  const last = w.next === null ? w.steps.at(-1) : undefined
  const answer = last && last.calls.length === 0 ? last : undefined
  const typed = typedReply ? last?.calls.at(-1) : undefined
  const after = placeMarkers(markers, w)
  return (
    <>
      <More of={of} side="earlier" window={w} />
      {after.get(-1)?.map((m) => (
        <MarkerLine key={m.key} marker={m} namespace={session?.namespace} />
      ))}
      {w.steps.map((s) => (
        <React.Fragment key={s.step}>
          <Step
            line={s}
            label={stepLabel(position, s.step)}
            turnKey={turnKey}
            run={run}
            text={s === answer && reply !== null ? reply : s.text}
            whole={s === answer && reply !== null}
            chosen={
              mine && chosen.step === s.step ? (chosen.call ?? "") : undefined
            }
            opened={
              chosen.turn === turnKey && chosen.run !== run
                ? chosen.run
                : undefined
            }
            onPick={onPick}
          />
          {after.get(s.step)?.map((m) => (
            <div key={m.key} className={INDENT}>
              <MarkerLine marker={m} namespace={session?.namespace} />
            </div>
          ))}
        </React.Fragment>
      ))}
      <More of={of} side="later" window={w} />
      {typed && last && (
        <div className={INDENT}>
          <TypedReply of={of} step={last.step} call={typed} />
        </div>
      )}
      {!answer && !typed && reply !== null && w.next === null && (
        <LongText text={reply} className={INDENT} />
      )}
    </>
  )
}

/** How much of a step's text and of a call's arguments a line brings. */
const TEXT_SENT = 4096
const ARGS_SENT = 2048

const INDENT = "pl-[54px] @max-[600px]:pl-[42px]"

/** placeMarkers: each marker under the last step that began before it.
 * One from before the first step (-1) is shown when that step is the
 * turn's first; else it belongs with the steps that are not shown. */
function placeMarkers(
  markers: readonly Marker[],
  w: StepsWindow
): Map<number, Marker[]> {
  const out = new Map<number, Marker[]>()
  for (const m of markers) {
    const at = Date.parse(m.at)
    const step =
      w.steps.findLast((s) => s.started && Date.parse(s.started) <= at)?.step ??
      -1
    if (step === -1 && w.prev !== null) continue
    if (w.next !== null && step === w.steps.at(-1)?.step) continue
    const here = out.get(step)
    if (here) here.push(m)
    else out.set(step, [m])
  }
  return out
}

function More({
  of,
  side,
  window: w,
}: {
  of: StepsOf
  side: "earlier" | "later"
  window: StepsWindow
}) {
  const qc = useQueryClient()
  const [state, setState] = React.useState<"" | "reading" | "failed">("")
  const from = side === "earlier" ? w.prev : w.next
  if (from === null) return null
  const left =
    side === "earlier"
      ? (w.steps.at(0)?.step ?? 0)
      : w.total - (w.steps.at(-1)?.step ?? 0) - 1
  return (
    <p
      className={cn(
        "flex items-center gap-2 text-xs text-muted-foreground",
        INDENT
      )}
    >
      <Button
        size="sm"
        variant="secondary"
        disabled={state === "reading"}
        onClick={() => {
          setState("reading")
          growSteps(qc, of, side).then(
            () => setState(""),
            () => setState("failed")
          )
        }}
      >
        {state === "reading"
          ? "Loading…"
          : `Show ${count(Math.min(STEPS_PAGE, left))} ${side} steps`}
      </Button>
      {state === "failed"
        ? "They could not be read."
        : `${count(left)} of ${count(w.total)} not shown`}
    </p>
  )
}

/** Step: one model step. Memoised: a tick replaces the lines of the
 * newest page only. */
const Step = React.memo(function StepBlock({
  line,
  label,
  turnKey,
  run,
  text,
  whole,
  chosen,
  opened,
  onPick,
}: {
  line: StepLine
  label: string
  turnKey?: string
  run?: string
  text: string | null
  /** `text` is all of it. */
  whole: boolean
  /** Its chosen call; "": the step itself; undefined: neither. */
  chosen?: string
  /** The run the address names, when it is under one of the calls. */
  opened?: string
  onPick: (step: number, call?: string) => void
}) {
  const { step, calls } = line
  const notes = notesOf(line)
  const cut = !whole && line.text_bytes > TEXT_SENT
  return (
    <div
      data-place={placeId({ turn: turnKey, run, step })}
      className="grid grid-cols-[minmax(40px,max-content)_minmax(0,1fr)] gap-x-2 [contain-intrinsic-size:auto_56px] [content-visibility:auto] @max-[600px]:grid-cols-[minmax(28px,max-content)_minmax(0,1fr)]"
    >
      <button
        type="button"
        aria-label={`Step ${label}`}
        aria-pressed={chosen === ""}
        onClick={() => onPick(step)}
        className={cn(
          "mt-0.5 h-6 rounded-sm pr-1 text-right font-mono text-xs text-subtle-foreground tabular-nums -outline-offset-1 outline-none hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring",
          chosen === "" &&
            "bg-muted font-semibold text-foreground underline underline-offset-2"
        )}
      >
        {label}
      </button>
      <div className="flex min-w-0 flex-col gap-0.5 py-0.5">
        {notes.map((n) => (
          <p
            key={n.text}
            className={cn(
              "flex min-h-6 items-center gap-1.5 px-1.5 text-xs text-muted-foreground",
              n.bad && "text-danger-foreground"
            )}
          >
            {n.again && (
              <RotateCcwIcon aria-hidden className="size-3.5 flex-none" />
            )}
            <span className="min-w-0 break-words">{n.text}</span>
          </p>
        ))}
        {text && <LongText text={text} className="px-1.5 py-0.5" />}
        {cut && (
          <button
            type="button"
            onClick={() => onPick(step)}
            className="w-fit rounded-sm px-1.5 text-xs text-muted-foreground underline underline-offset-2 outline-none hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring"
          >
            This is the beginning. Open the step to read all of it.
          </button>
        )}
        {calls.map((c) => (
          <Call
            key={c.call_id}
            call={c}
            place={{ turn: turnKey, run, step, call: c.call_id }}
            chosen={chosen === c.call_id}
            opened={opened}
            onPick={onPick}
          />
        ))}
      </div>
    </div>
  )
})

/** notesOf: what is worth a line of a step beside its text and calls. */
function notesOf(
  s: StepLine
): { text: string; bad?: boolean; again?: boolean }[] {
  const out: { text: string; bad?: boolean; again?: boolean }[] = []
  if (s.restarts.length > 0)
    out.push({
      text:
        s.restarts.length === 1
          ? "Restarted: another run had begun this step before."
          : `Restarted: ${s.restarts.length} runs had begun this step before.`,
      again: true,
    })
  if (s.status === "error")
    out.push({
      text: `${s.calls.length > 0 ? "The step did not end" : "The model did not answer"}: ${firstLine(s.error) ?? "no reason is recorded"}`,
      bad: true,
    })
  else if (s.tries > 1) {
    const { requested, answered } = s.model
    out.push({
      text:
        `Answered at attempt ${s.tries}` +
        (answered && answered !== requested
          ? `, by another model: ${answered}`
          : ""),
      again: true,
    })
  }
  if (s.status === "unknown" && s.calls.length === 0)
    out.push({ text: "The records stop inside this step." })
  if (s.status === "running" && s.calls.length === 0)
    out.push({ text: "The agent is working on it…" })
  return out
}

/** Call: one call in one line. The line chooses it; the arrow before a
 * call that started another agent opens that agent's steps. */
function Call({
  call: c,
  place,
  chosen,
  opened,
  onPick,
}: {
  call: CallLine
  place: Selection & { step: number }
  chosen: boolean
  opened?: string
  onPick: (step: number, call?: string) => void
}) {
  const { session } = useWorkspace()
  const child = c.child?.run_id
  const helper = c.child?.session_id
  // The run in the address is this call's, or one started under it.
  const leads =
    !!child && !!opened && (opened === child || opened.startsWith(`${child}/`))
  const [toggled, setToggled] = React.useState<boolean>()
  const open = toggled ?? leads
  React.useEffect(() => {
    if (leads) setToggled(undefined)
  }, [leads])
  const took = tookOf(c)
  return (
    <div className="min-w-0">
      <div className="flex min-w-0 items-start">
        {child && (
          <button
            type="button"
            aria-expanded={open}
            aria-label={`${open ? "Hide" : "Show"} the steps of ${c.child?.agent ?? c.name}`}
            onClick={() => setToggled(!open)}
            className="mt-0.5 flex size-6 flex-none items-center justify-center rounded-sm text-subtle-foreground outline-none hover:bg-muted hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring"
          >
            <ChevronRightIcon
              aria-hidden
              className={cn(
                "size-3.5 transition-transform",
                open && "rotate-90"
              )}
            />
          </button>
        )}
        <button
          type="button"
          data-place={placeId(place)}
          aria-pressed={chosen}
          onClick={() => onPick(place.step, c.call_id)}
          className={cn(
            "flex min-h-7 min-w-0 flex-1 items-center gap-x-1.5 rounded-input px-1.5 py-1 text-left text-xs outline-none hover:bg-muted focus-visible:outline-2 focus-visible:outline-ring @max-[600px]:flex-wrap",
            c.status === "waiting" &&
              "border border-warning/40 bg-warning-muted hover:bg-warning-muted",
            c.status === "unknown" && "border border-dashed border-neutral",
            chosen && "shadow-[inset_2px_0_0_var(--ring)]",
            chosen && c.status !== "waiting" && "bg-muted"
          )}
        >
          {/* The outcome keeps a part of the line, or has one of its own. */}
          <span className="flex max-w-[62%] min-w-0 flex-none items-center gap-x-1.5 @max-[600px]:max-w-full @max-[600px]:basis-full">
            <CallIcon call={c} />
            <span className="flex-none font-mono font-medium">{c.name}</span>
            <span className="min-w-0 truncate text-muted-foreground">
              {argsLine(c)}
            </span>
          </span>
          <ArrowRightIcon
            aria-hidden
            className="size-3 flex-none text-subtle-foreground"
          />
          <span
            className={cn(
              "min-w-0 flex-1 truncate",
              (c.status === "error" || c.status === "denied") &&
                "text-danger-foreground",
              c.status === "waiting" && "font-medium text-warning-foreground",
              c.status === "ok" &&
                c.result_line === null &&
                "text-muted-foreground",
              c.status === "unknown" && "whitespace-normal"
            )}
          >
            {outcomeOf(c)}
          </span>
          {took && (
            <span className="flex-none pl-1 font-mono text-subtle-foreground tabular-nums">
              {took}
            </span>
          )}
        </button>
      </div>
      {helper && (
        <p className="flex h-6 items-center gap-1.5 pl-7 text-xs text-muted-foreground">
          Its own session:
          <SessionLink
            session={{
              session_id: helper,
              namespace: c.child?.namespace ?? session?.namespace,
            }}
          />
        </p>
      )}
      {child && open && (
        <div className="ml-3 flex flex-col gap-1 border-l pl-2">
          <NestedSteps run={child} call={c} turnKey={place.turn} />
        </div>
      )}
    </div>
  )
}

/** NestedSteps: the steps of a run a call started. */
function NestedSteps({
  run,
  call,
  turnKey,
}: {
  run: string
  call: CallLine
  turnKey?: string
}) {
  const row = useQuery(q.run(run))
  const of = React.useMemo(() => runSteps(run), [run])
  if (row.error) return <ErrorState error={row.error} what="Its run" />
  if (!row.data) return <LoadingRows rows={2} />
  const why = firstLine(row.data.err)
  return (
    <div
      data-place={placeId({ turn: turnKey, run })}
      className="flex min-w-0 flex-col gap-1"
    >
      <Steps
        of={of}
        revision={revisionOf(row.data)}
        turnKey={turnKey}
        run={run}
      />
      {why && row.data.steps === 0 && (
        <p className="px-1.5 text-xs text-danger-foreground">
          {call.child?.agent ?? call.name} stopped before its first step ended:{" "}
          {why}
        </p>
      )}
    </div>
  )
}

/** TypedReply: an answer given as data, not as text. */
function TypedReply({
  of,
  step,
  call,
}: {
  of: StepsOf
  step: number
  call: CallLine
}) {
  const cut = call.args_bytes > ARGS_SENT
  const doc = useQuery({ ...stepQuery(of, step), enabled: cut })
  const value = cut
    ? doc.data?.tool_calls.find((c) => c.call_id === call.call_id)?.args
    : parseJson(call.args ?? "")
  if (value === undefined) return null
  return (
    <section aria-label="The answer" className="flex flex-col gap-1 pt-1">
      <span className="text-xs text-muted-foreground">Answered with data</span>
      <JsonView value={value} depth={3} />
    </section>
  )
}
