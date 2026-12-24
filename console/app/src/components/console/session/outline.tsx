import { useQuery } from "@tanstack/react-query"
import { ChevronRightIcon, SparklesIcon } from "lucide-react"
import * as React from "react"

import { StatusDot } from "@/components/console/status"
import { Button } from "@/components/ui/button"
import { Kbd } from "@/components/ui/kbd"
import { q } from "@/lib/api/queries"
import { revisionOf, runSteps, useSteps } from "@/lib/api/steps"
import type { CallLine, StepLine } from "@/lib/api/types"
import { duration } from "@/lib/format"
import type { Selection } from "@/lib/search"
import { cn } from "@/lib/utils"

import { CallIcon } from "./call-icon"
import { FindStep } from "./find-step"
import { IssueList } from "./issue-list"
import type { Issues } from "./issue-list"
import type { TurnItem } from "./turn"
import type { Problem } from "./walk"
import { CALL_STATE, stepTitle, tookOf } from "./words"
import { stepLabel, useWorkspace } from "./workspace-context"

/** Outline: what went wrong, a way to find a step, and every turn with
 * its steps and calls. One tree, one stop of the Tab key: ↑↓ or j k
 * move, → ← open and close a turn, Enter chooses. */
export function Outline({
  items,
  issues,
  problems,
  onNextProblem,
  onNextWait,
}: {
  items: readonly TurnItem[]
  issues: Issues
  problems: readonly Problem[]
  /** Absent: there is none to go to. */
  onNextProblem?: () => void
  onNextWait?: () => void
}) {
  const { session, chosen } = useWorkspace()
  const tree = React.useRef<HTMLDivElement>(null)
  // The Tab key comes to the tree, which hands the focus to a row: the
  // last one that had it, else the chosen one, else the first.
  const [within, setWithin] = React.useState(false)
  const last = React.useRef<HTMLElement>(null)

  const newest = items.at(-1)
  const current = items.find((i) => i.turn.key === chosen.turn) ?? newest

  const onKeyDown = (e: React.KeyboardEvent) => {
    if (e.metaKey || e.ctrlKey || e.altKey) return
    const all = Array.from(
      tree.current?.querySelectorAll<HTMLElement>("[role=treeitem]") ?? []
    )
    const i = all.indexOf(document.activeElement as HTMLElement)
    if (i < 0) return
    const go = (n: number) => {
      e.preventDefault()
      all.at(Math.min(all.length - 1, Math.max(0, n)))?.focus()
    }
    const row = all[i]
    const open = row.getAttribute("aria-expanded")
    if (e.key === "ArrowDown" || e.key === "j") go(i + 1)
    else if (e.key === "ArrowUp" || e.key === "k") go(i - 1)
    else if (e.key === "Home") go(0)
    else if (e.key === "End") go(all.length - 1)
    else if (e.key === "ArrowRight" && open === "false") foldOf(row)?.click()
    else if (e.key === "ArrowLeft") {
      if (open === "true") {
        foldOf(row)?.click()
        return
      }
      // To the row it is under.
      const level = Number(row.getAttribute("aria-level"))
      const up = all.findLastIndex(
        (r, n) => n < i && Number(r.getAttribute("aria-level")) < level
      )
      if (up >= 0) go(up)
    }
  }

  return (
    <nav aria-label="Outline" className="flex h-full min-h-0 flex-col">
      <IssueList
        issues={issues}
        problems={problems}
        positionOf={(key) => items.find((i) => i.turn.key === key)?.position}
      />
      {current && <FindStep item={current} items={items} />}
      <div
        ref={tree}
        role="tree"
        aria-label={session ? "Turns and steps" : "Steps"}
        tabIndex={within ? -1 : 0}
        onFocus={(e) => {
          setWithin(true)
          if (e.target !== e.currentTarget) {
            last.current = e.target
            return
          }
          const row = last.current?.isConnected
            ? last.current
            : (e.currentTarget.querySelector<HTMLElement>(
                "[aria-selected=true]"
              ) ??
              e.currentTarget.querySelector<HTMLElement>("[role=treeitem]"))
          row?.focus()
        }}
        onBlur={(e) => {
          if (!e.currentTarget.contains(e.relatedTarget)) setWithin(false)
        }}
        onKeyDown={onKeyDown}
        className="min-h-0 flex-1 overflow-auto border-t py-1"
      >
        {items.map((item) => (
          <Branch key={item.key} item={item} startOpen={item === newest} />
        ))}
      </div>
      <div className="flex flex-none gap-2 border-t p-2">
        <Button
          size="sm"
          variant="secondary"
          className="flex-1"
          disabled={!onNextProblem}
          onClick={onNextProblem}
        >
          Next problem <Kbd>n</Kbd>
        </Button>
        <Button
          size="sm"
          variant="secondary"
          className="flex-1"
          disabled={!onNextWait}
          onClick={onNextWait}
        >
          Next wait <Kbd>w</Kbd>
        </Button>
      </div>
    </nav>
  )
}

/** What a row's arrow is pressed by. */
const foldOf = (row: HTMLElement) =>
  row.querySelector<HTMLElement>("[data-fold]")

/** Branch: one turn, and under it its steps with their calls. */
function Branch({ item, startOpen }: { item: TurnItem; startOpen: boolean }) {
  const { session, stepsOf, chosen, choose } = useWorkspace()
  const { turn, position } = item
  const turnKey = session ? turn.key : undefined
  const here = chosen.turn === turnKey
  const [open, setOpen] = React.useState(startOpen || here)
  // A step chosen elsewhere on the page opens its turn here.
  const inside = here && chosen.step !== undefined
  React.useEffect(() => {
    if (inside) setOpen(true)
  }, [inside, chosen.step])
  const of = React.useMemo(() => stepsOf(turn.key), [stepsOf, turn.key])
  const steps = useSteps(of, {
    revision: item.revision,
    want: here && !chosen.run ? chosen.step : undefined,
    enabled: open && turn.run_count > 0,
  })
  const pick = React.useEffectEvent((s: Selection) => choose(s))
  const [onPick] = React.useState(() => (s: Selection) => pick(s))
  const w = steps.data
  const level = session ? 2 : 1
  return (
    <>
      {session && (
        <Row
          level={1}
          chosen={here && chosen.step === undefined}
          expanded={turn.run_count > 0 ? open : undefined}
          onPick={() => choose({ turn: turnKey })}
        >
          <FoldArrow
            open={open}
            hidden={turn.run_count === 0}
            onToggle={() => setOpen((o) => !o)}
          />
          <span className="flex-none font-mono text-xs text-subtle-foreground">
            {position}
          </span>
          <span className="min-w-0 flex-1 truncate font-medium">
            {turn.input || "(no message)"}
          </span>
          {turn.status !== "succeeded" && <StatusDot state={turn.status} />}
        </Row>
      )}
      {open && w && (
        <>
          {w.prev !== null && <Hidden n={w.steps[0].step} what="earlier" />}
          {w.steps.map((s) => (
            <StepRows
              key={s.step}
              line={s}
              label={stepLabel(session ? position : undefined, s.step)}
              level={level}
              turnKey={turnKey}
              chosen={
                here && !chosen.run && chosen.step === s.step
                  ? (chosen.call ?? "")
                  : undefined
              }
              onPick={onPick}
            />
          ))}
          {w.next !== null && (
            <Hidden
              n={w.total - w.steps[w.steps.length - 1].step - 1}
              what="later"
            />
          )}
        </>
      )}
    </>
  )
}

/** StepRows: a step and its calls. Memoised: a tick replaces the lines
 * of the newest page only. */
const StepRows = React.memo(function StepAndCalls({
  line: s,
  label,
  level,
  turnKey,
  chosen,
  onPick,
}: {
  line: StepLine
  label: string
  level: number
  turnKey?: string
  /** Its chosen call; "": the step itself; undefined: neither. */
  chosen?: string
  onPick: (at: Selection) => void
}) {
  const at: Selection = { turn: turnKey, step: s.step }
  return (
    <>
      <Row level={level} chosen={chosen === ""} onPick={() => onPick(at)}>
        <SparklesIcon
          aria-hidden
          className={cn(
            "size-3.5 flex-none text-subtle-foreground",
            s.status === "error" && "text-danger-foreground"
          )}
        />
        <span className="sr-only">Step {label}:</span>
        <span
          className={cn(
            "min-w-0 flex-1 truncate text-muted-foreground",
            s.status === "error" && "text-danger-foreground"
          )}
        >
          {stepTitle(s)}
        </span>
        {s.tries > 1 && (
          <span className="flex-none text-xs text-subtle-foreground">
            {s.tries} attempts
          </span>
        )}
        <Took>{s.latency_ms === null ? "" : duration(s.latency_ms)}</Took>
      </Row>
      {s.calls.map((c) => (
        <CallRow
          key={c.call_id}
          call={c}
          level={level + 1}
          turnKey={turnKey}
          chosen={chosen === c.call_id}
          onPick={() => onPick({ ...at, call: c.call_id })}
        />
      ))}
    </>
  )
})

/** CallRow: a call, and under it the steps of the run it started. */
function CallRow({
  call: c,
  level,
  turnKey,
  chosen,
  onPick,
}: {
  call: CallLine
  level: number
  turnKey?: string
  chosen: boolean
  onPick: () => void
}) {
  const at = useWorkspace().chosen
  const child = c.child?.run_id
  const leads =
    !!child &&
    at.turn === turnKey &&
    (at.run === child || !!at.run?.startsWith(`${child}/`))
  const [toggled, setToggled] = React.useState<boolean>()
  const open = toggled ?? leads
  React.useEffect(() => {
    if (leads) setToggled(undefined)
  }, [leads])
  return (
    <>
      <Row
        level={level}
        chosen={chosen}
        expanded={child ? open : undefined}
        onPick={onPick}
      >
        {child ? (
          <FoldArrow open={open} onToggle={() => setToggled(!open)} />
        ) : (
          <CallIcon call={c} />
        )}
        <span className="min-w-0 flex-1 truncate font-mono text-xs">
          {c.name}
        </span>
        {c.status !== "ok" && (
          <span
            className={cn(
              "flex-none text-xs text-muted-foreground",
              (c.status === "error" || c.status === "denied") &&
                "text-danger-foreground",
              c.status === "waiting" && "text-warning-foreground"
            )}
          >
            {CALL_STATE[c.status]}
          </span>
        )}
        <Took>{tookOf(c)}</Took>
      </Row>
      {child && open && (
        <StartedRun id={child} level={level + 1} turnKey={turnKey} />
      )}
    </>
  )
}

/** StartedRun: the steps of a run a call started. */
function StartedRun({
  id,
  level,
  turnKey,
}: {
  id: string
  level: number
  turnKey?: string
}) {
  const { chosen, choose } = useWorkspace()
  const here = chosen.turn === turnKey && chosen.run === id
  const row = useQuery(q.run(id)).data
  const of = React.useMemo(() => runSteps(id), [id])
  const steps = useSteps(of, {
    revision: row ? revisionOf(row) : "",
    want: here ? chosen.step : undefined,
    enabled: !!row,
  }).data
  const pick = React.useEffectEvent((s: Selection) => choose({ ...s, run: id }))
  const [onPick] = React.useState(() => (s: Selection) => pick(s))
  return steps?.steps.map((s) => (
    <StepRows
      key={s.step}
      line={s}
      label={`${s.step + 1} of ${row?.agent}`}
      level={level}
      turnKey={turnKey}
      chosen={here && chosen.step === s.step ? (chosen.call ?? "") : undefined}
      onPick={onPick}
    />
  ))
}

/** The arrow that opens a row. The keys press it too (foldOf). */
const FoldArrow = ({
  open,
  hidden,
  onToggle,
}: {
  open: boolean
  hidden?: boolean
  onToggle: () => void
}) => (
  <span
    data-fold
    aria-hidden
    onClick={(e) => {
      e.stopPropagation()
      onToggle()
    }}
    className={cn(
      "flex size-5 flex-none items-center justify-center rounded-sm text-subtle-foreground hover:text-foreground",
      hidden && "invisible"
    )}
  >
    <ChevronRightIcon
      className={cn("size-3.5 transition-transform", open && "rotate-90")}
    />
  </span>
)

const Took = ({ children }: { children: string }) => (
  <span className="flex-none pl-1 font-mono text-xs text-subtle-foreground tabular-nums">
    {children}
  </span>
)

/** Steps the window does not hold: the conversation loads them, and a
 * step number in the box above goes straight to one. */
const Hidden = ({ n, what }: { n: number; what: string }) => (
  <p className="px-8 py-1 text-xs text-subtle-foreground">
    {n.toLocaleString("en-GB")} {what} {n === 1 ? "step" : "steps"} not loaded
  </p>
)

function Row({
  level,
  chosen,
  expanded,
  onPick,
  children,
}: {
  level: number
  chosen: boolean
  expanded?: boolean
  onPick: () => void
  children: React.ReactNode
}) {
  const ref = React.useRef<HTMLDivElement>(null)
  // The chosen row is in view, also when its step was read afterwards.
  React.useEffect(() => {
    if (chosen) ref.current?.scrollIntoView?.({ block: "nearest" })
  }, [chosen])
  return (
    <div
      ref={ref}
      role="treeitem"
      aria-level={level}
      aria-selected={chosen}
      aria-expanded={expanded}
      tabIndex={-1}
      onClick={onPick}
      onKeyDown={(e) => {
        if (e.key !== "Enter" && e.key !== " ") return
        e.preventDefault()
        onPick()
      }}
      style={{ paddingLeft: level === 1 ? 8 : 12 + (level - 1) * 16 }}
      className={cn(
        "flex h-[26px] min-w-0 cursor-default items-center gap-1.5 pr-2 text-sm outline-none [contain-intrinsic-size:auto_26px] [content-visibility:auto] hover:bg-muted/60 focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring",
        chosen && "bg-muted shadow-[inset_2px_0_0_var(--ring)]"
      )}
    >
      {children}
    </div>
  )
}
