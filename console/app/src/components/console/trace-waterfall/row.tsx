import {
  ChevronRightIcon,
  FoldVerticalIcon,
  RotateCwIcon,
  ScissorsIcon,
  TriangleAlertIcon,
  WandSparklesIcon,
  XIcon,
} from "lucide-react"
import type { LucideIcon } from "lucide-react"
import * as React from "react"

import { cost as formatCost, duration } from "@/lib/format"
import { SPAN_KINDS } from "@/lib/span-kind"
import { cn } from "@/lib/utils"

import type { Amount } from "./measure"
import { summarySegments, workOf } from "./model"
import type { SegmentStyle, TraceNode, TraceRow } from "./model"

// One row of the waterfall: the name on the left, the bar on the right.

export const ROW = 30
export const indentOf = (narrow: boolean) => (narrow ? 8 : 14)
/** Half the width of the cut drawn through a wait. */
export const CUT = 8

const GLYPH: Record<NonNullable<TraceNode["glyph"]>["what"], LucideIcon> = {
  truncated: ScissorsIcon,
  max_tokens: FoldVerticalIcon,
  repaired: WandSparklesIcon,
}

function iconOf(n: TraceNode): LucideIcon {
  if (n.base === "marker") return FoldVerticalIcon
  if (n.kind === "waiting" || n.kind === "unknown")
    return SPAN_KINDS[n.kind].icon
  return SPAN_KINDS[n.base].icon
}

const failedTries = (n: TraceNode) =>
  n.attempts?.filter((a) => a.failed).length ?? 0

const didNotRun = (n: TraceNode) =>
  n.denied === "not_run" || (n.kind === "waiting" && n.end <= n.start)

/** shortText: timeText where there is no room for words; the row's icon,
 * its hatch and ✕ carry the state. */
function shortText(n: TraceNode): string {
  if (n.kind === "unknown") return "unknown"
  if (didNotRun(n)) return "did not run"
  const tries = failedTries(n)
  return `${duration(workOf(n))}${tries > 0 ? ` ✕${tries}` : ""}`
}

/** labelOf: the label drawn beside a row's bar. */
export function labelOf(
  n: TraceNode,
  amount: Amount | null | undefined,
  narrow: boolean
): string {
  if (amount !== undefined) return (narrow ? amount?.short : amount?.text) ?? ""
  if (n.base === "marker") return ""
  return narrow ? shortText(n) : timeText(n)
}

/** timeText: the one muted label beside a bar of time. */
function timeText(n: TraceNode): string {
  if (didNotRun(n)) return "did not run"
  const d = duration(workOf(n))
  if (n.kind === "waiting") return `${n.running ? "waiting" : "waited"} ${d}`
  if (n.kind === "unknown")
    return n.end > n.start && !n.noStart
      ? `${d} · outcome unknown`
      : "outcome unknown"
  const tries = failedTries(n)
  if (tries > 0)
    return `${d} · ${tries} failed ${tries === 1 ? "attempt" : "attempts"}`
  if (n.base === "agent" && n.cost && formatCost(n.cost) !== "unknown")
    return `${d} · ${formatCost(n.cost)}`
  return d
}

/** labelWidth: the pixels a label beside a bar takes (mono 12px). */
export const labelWidth = (text: string, slowest: boolean) =>
  text.length * 7.3 + (slowest ? 58 : 0)

export interface RowProps {
  id: string
  row: TraceRow
  top: number
  /** How many rows up the model call that asked for this one is. */
  askedUp?: number
  nameW: number
  chartW: number
  /** Real time to pixels. */
  xAt: (t: number) => number
  /** Where waits are cut out, in pixels. */
  cuts: readonly number[]
  slowest: boolean
  /** What the row's bar stands for when that is not time; null: the row
   * has nothing to measure. */
  amount?: Amount | null
  narrow: boolean
  xOfAmount: (value: number) => number
  isCursor: boolean
  isSelected: boolean
  filtering: boolean
  /** The clock of a live view: its rows change in place. */
  now: number
  onToggle: (id: string) => void
  onPick: (n: TraceNode) => void
  onTip: (t: { node: TraceNode; x: number; y: number }) => void
}

export const Row = React.memo(function WaterfallRow(props: RowProps) {
  const { id, row, top, nameW, amount, slowest, narrow } = props
  const { isCursor, isSelected, filtering, onToggle, onPick, onTip } = props
  const n = row.node
  const Icon = iconOf(n)
  const Glyph = n.glyph ? GLYPH[n.glyph.what] : undefined
  const text = labelOf(n, amount, narrow)
  const indent = indentOf(narrow)

  return (
    <div
      id={id}
      role="treeitem"
      aria-level={n.depth + 1}
      aria-selected={isSelected}
      aria-expanded={row.expandable ? row.expanded : undefined}
      aria-label={[
        n.label,
        n.secondary,
        n.failed && "failed",
        n.ranFrom !== undefined &&
          n.wait?.to &&
          `waited ${duration(n.wait.to - n.wait.from)}`,
        labelOf(n, amount, false),
        slowest && "slowest",
        n.glyph?.title,
      ]
        .filter(Boolean)
        .join(", ")}
      data-row={n.id}
      data-kind={n.kind}
      className="group/row absolute right-0 left-0 flex cursor-default"
      style={{ top, height: ROW }}
      onClick={() => onPick(n)}
      onMouseMove={(e) => onTip({ node: n, x: e.clientX, y: e.clientY })}
    >
      <div
        className={cn(
          "relative z-10 flex flex-none items-center gap-1.5 border-r bg-card pr-2 group-hover/row:bg-muted",
          isSelected && "bg-muted",
          isCursor && "shadow-[inset_2px_0_0_var(--ring)]"
        )}
        style={{ width: nameW, paddingLeft: 6 + n.depth * indent }}
        title={[n.label, n.secondary, n.model].filter(Boolean).join(" · ")}
      >
        {Array.from({ length: n.depth }, (_, i) => (
          <span
            key={i}
            aria-hidden
            className="absolute inset-y-0 w-px bg-border"
            style={{ left: 6 + i * indent + 8 }}
          />
        ))}
        {row.expandable ? (
          <button
            type="button"
            tabIndex={-1}
            aria-label={row.expanded ? "Collapse" : "Expand"}
            disabled={filtering}
            onClick={(e) => {
              e.stopPropagation()
              onToggle(n.id)
            }}
            className="relative z-10 flex size-4 flex-none items-center justify-center rounded-sm bg-inherit text-subtle-foreground after:absolute after:-inset-1 hover:text-foreground"
          >
            <ChevronRightIcon
              className={cn(
                "size-3.5 transition-transform",
                row.expanded && "rotate-90"
              )}
            />
          </button>
        ) : (
          <span className="w-4 flex-none" />
        )}
        <span
          className={cn(
            "flex size-5 flex-none items-center justify-center rounded-[5px] border bg-background",
            n.failed
              ? "text-danger-foreground"
              : n.lane.index === 0
                ? "text-muted-foreground"
                : n.lane.text
          )}
        >
          <Icon className="size-3" />
        </span>
        <span
          className={cn(
            "min-w-0 flex-initial truncate text-sm",
            n.base === "agent" ? "font-semibold" : "font-medium",
            n.kind === "marker" && "font-normal text-muted-foreground",
            n.failed && "text-danger-foreground"
          )}
        >
          {n.label}
        </span>
        {n.failed && (
          <TriangleAlertIcon
            aria-hidden
            className="size-3 flex-none text-danger-foreground"
          />
        )}
        {n.secondary && !narrow && (
          <span className="min-w-0 flex-[1_10_auto] truncate text-xs text-subtle-foreground">
            {n.secondary}
          </span>
        )}
        {Glyph && (
          <Glyph
            aria-hidden
            className="ml-auto size-3 flex-none text-warning-foreground"
          />
        )}
      </div>
      <div
        data-chart
        className={cn(
          "relative min-w-0 flex-1 group-hover/row:bg-muted/60",
          isSelected && "bg-muted/60"
        )}
      >
        {amount === undefined ? (
          <TimeBar {...props} text={text} />
        ) : (
          amount && <AmountBar {...props} amount={amount} text={text} />
        )}
      </div>
    </div>
  )
})

const FILL: Record<SegmentStyle, (n: Pick<TraceNode, "lane">) => string> = {
  solid: (n) => n.lane.solid,
  dim: (n) => n.lane.dim,
  failed: () => "bg-span-failed",
  hatch: () => "span-hatch",
  unknown: () => "span-unknown",
}

function TimeBar({
  row,
  askedUp,
  xAt,
  cuts,
  chartW,
  slowest,
  text,
}: RowProps & { text: string }) {
  const n = row.node
  const x0 = xAt(n.start)
  if (n.kind === "marker")
    return (
      <span
        className="absolute top-1/2 size-1.5 -translate-x-1/2 -translate-y-1/2 rotate-45 bg-neutral"
        style={{ left: x0 }}
      />
    )
  const x1 = n.noStart ? x0 : Math.max(xAt(n.end), x0 + (n.failed ? 12 : 3))
  const asker = askedUp !== undefined ? n.parent : undefined
  const from = asker ? Math.min(xAt(asker.end), x0) - 6 : 0

  return (
    <>
      {asker && (
        <span
          aria-hidden
          className={cn(
            "absolute rounded-bl-[4px] border-b border-l opacity-80",
            asker.lane.border
          )}
          style={{
            left: from,
            width: x0 - from - 1,
            top: -(askedUp! - 0.5) * ROW + 7,
            height: askedUp! * ROW - 7,
          }}
        />
      )}
      {n.noStart ? null : n.base === "agent" ? (
        <Summary n={n} x0={x0} x1={x1} xAt={xAt} />
      ) : (
        <Pieces n={n} x1={x1} xAt={xAt} />
      )}
      <BarLabel
        x0={x0}
        x1={x1}
        text={text}
        slowest={slowest}
        cuts={cuts}
        chartW={chartW}
      />
    </>
  )
}

/** Summary: an agent's calls on one line. Calls closer than a pixel are
 * drawn as one, so the line has no more pieces than it has pixels. */
function Summary({
  n,
  x0,
  x1,
  xAt,
}: {
  n: TraceNode
  x0: number
  x1: number
  xAt: (t: number) => number
}) {
  const drawn: { a: number; b: number; fill: string; failed: boolean }[] = []
  for (const s of summarySegments(n)) {
    const a = xAt(s.start) - x0
    const b = Math.max(xAt(s.end) - x0, a + 2)
    const last = drawn.at(-1)
    const fill = FILL[s.style](s)
    const failed = s.style === "failed"
    if (last && last.fill === fill && a - last.b < 1)
      last.b = Math.max(last.b, b)
    else if (!last || b - last.b >= 1 || failed)
      drawn.push({ a, b, fill, failed })
  }
  return (
    <span
      data-bar="agent"
      className="absolute top-1/2 h-3.5 -translate-y-1/2"
      style={{ left: x0, width: x1 - x0 }}
    >
      <span
        className={cn(
          "absolute inset-x-0 top-1/2 h-px -translate-y-1/2 opacity-40",
          n.lane.solid
        )}
      />
      {drawn.map(({ a, b, fill, failed }, i) => (
        <span
          key={i}
          className={cn(
            "absolute top-1/2 h-2 -translate-y-1/2 rounded-full",
            fill,
            failed && "z-10"
          )}
          style={{ left: a, width: b - a }}
        />
      ))}
    </span>
  )
}

type Piece =
  "model" | "tool" | "other" | "failed" | "unknown" | "waiting" | "pause"

/** piecesOf: what a call's bar is made of: the wait before it, each try
 * of a model call with the pause between, or the call alone. */
function piecesOf(n: TraceNode): { piece: Piece; from: number; to: number }[] {
  if (n.kind === "waiting")
    return [{ piece: "waiting", from: n.start, to: n.end }]
  const piece: Piece =
    n.kind === "unknown" || n.kind === "failed"
      ? n.kind
      : n.base === "model" || n.base === "other"
        ? n.base
        : "tool"
  if (n.ranFrom !== undefined) {
    const wait = {
      piece: "waiting" as const,
      from: n.start,
      to: n.wait?.to ?? n.ranFrom,
    }
    return n.denied === "not_run"
      ? [wait]
      : [wait, { piece, from: n.ranFrom, to: n.end }]
  }
  if (!n.attempts) return [{ piece, from: n.start, to: n.end }]
  return n.attempts.flatMap((a, i, all) => [
    ...(i > 0 && a.start > all[i - 1].end
      ? [{ piece: "pause" as const, from: all[i - 1].end, to: a.start }]
      : []),
    { piece: a.failed ? "failed" : piece, from: a.start, to: a.end },
  ])
}

function Pieces({
  n,
  x1,
  xAt,
}: {
  n: TraceNode
  x1: number
  xAt: (t: number) => number
}) {
  const pieces = piecesOf(n)
  return pieces.map(({ piece, from, to }, i) => {
    const left = xAt(from)
    const width = Math.max(
      i === pieces.length - 1 ? x1 - left : xAt(to) - left,
      piece === "pause" ? 0 : 3
    )
    return (
      <span
        key={i}
        data-bar={piece}
        className={cn(
          "absolute top-1/2 flex -translate-y-1/2 items-center justify-center overflow-hidden rounded-full",
          piece === "model" && cn("h-3.5", n.lane.solid),
          piece === "tool" && cn("h-2.5", n.lane.dim),
          piece === "other" && "h-1 bg-lane-0",
          piece === "failed" && "h-3.5 bg-span-failed",
          piece === "unknown" && "h-3.5 span-unknown",
          piece === "waiting" && "h-3.5 span-hatch",
          piece === "waiting" &&
            n.running &&
            "[--span-waiting:var(--warning-foreground)]",
          piece === "pause" &&
            "h-0 rounded-none border-t border-dotted border-lane-0",
          n.running && "transition-[width] duration-200 ease-linear",
          n.running && piece !== "waiting" && "motion-safe:live-pulse"
        )}
        style={{ left, width }}
      >
        {piece === "failed" && width >= 12 && (
          <XIcon
            strokeWidth={3}
            className="size-2.5 text-span-failed-foreground"
          />
        )}
        {n.retry && piece === "tool" && width >= 14 && (
          <RotateCwIcon
            strokeWidth={2.5}
            className="size-2.5 text-foreground"
          />
        )}
      </span>
    )
  })
}

function AmountBar({
  row,
  amount,
  xOfAmount,
  chartW,
  text,
}: RowProps & { amount: Amount; text: string }) {
  const n = row.node
  const { value, read = 0 } = amount
  const x0 = xOfAmount(0)
  const x1 = value ? Math.max(xOfAmount(value), x0 + 3) : x0
  return (
    <>
      {x1 > x0 && (
        <span
          data-bar={n.base}
          className={cn(
            "absolute top-1/2 flex h-3.5 -translate-y-1/2 overflow-hidden rounded-full",
            n.base === "agent" ? n.lane.dim : n.lane.solid
          )}
          style={{ left: x0, width: x1 - x0 }}
        >
          {read > 0 && (
            <span
              className={cn("h-full border-r border-background", n.lane.dim)}
              style={{ width: `${(read / value!) * 100}%` }}
            />
          )}
        </span>
      )}
      <BarLabel x0={x0} x1={x1} text={text} chartW={chartW} />
    </>
  )
}

/** BarLabel sits after the bar; before it, or past the cut, where it would
 * leave the chart or run under a cut; over the bar's end when none of
 * them has room. */
function BarLabel({
  x0,
  x1,
  text,
  slowest = false,
  cuts = [],
  chartW,
}: {
  x0: number
  x1: number
  text: string
  slowest?: boolean
  cuts?: readonly number[]
  chartW: number
}) {
  const w = labelWidth(text, slowest)
  const clear = (a: number, b: number) =>
    a >= 0 && b <= chartW && !cuts.some((c) => a < c + CUT && b > c - CUT)
  const past = cuts
    .map((c) => c + CUT + 4)
    .find((x) => x > x1 && clear(x, x + w))
  const style = clear(x1 + 6, x1 + 6 + w)
    ? { left: x1 + 6 }
    : clear(x0 - 10 - w, x0 - 10)
      ? { right: chartW - x0 + 10 }
      : past !== undefined
        ? { left: past }
        : undefined
  return (
    <span
      className={cn(
        "absolute top-1/2 flex -translate-y-1/2 items-center gap-1.5 font-mono text-xs whitespace-nowrap text-muted-foreground tabular-nums",
        !style && "rounded-sm bg-card/90 px-1"
      )}
      style={style ?? { right: Math.max(4, chartW - x1 - 6 - w) }}
    >
      {text}
      {slowest && (
        <span className="rounded-sm bg-span-slowest-muted px-1 font-sans text-[11px] leading-4 font-medium text-span-slowest">
          Slowest
        </span>
      )}
    </span>
  )
}
