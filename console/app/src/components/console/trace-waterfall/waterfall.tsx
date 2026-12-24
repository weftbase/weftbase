import {
  ChevronsDownUpIcon,
  ChevronsUpDownIcon,
  ListTreeIcon,
  SearchIcon,
  ZoomOutIcon,
} from "lucide-react"
import * as React from "react"

import { LivePill } from "@/components/console/status"
import { Button } from "@/components/ui/button"
import { Kbd } from "@/components/ui/kbd"
import { count, duration, offset, tokens } from "@/lib/format"
import { usePref } from "@/lib/prefs"
import { cn } from "@/lib/utils"

import { Legend } from "./legend"
import { amountOf, amountTicks } from "./measure"
import type { Amount, Measure } from "./measure"
import {
  allExpandable,
  ancestorIds,
  defaultCollapsed,
  gist,
  repairedText,
  visibleRows,
} from "./model"
import type { LegendKind, TraceInput, TraceNode, TraceRow } from "./model"
import { CUT, ROW, Row, indentOf, labelOf, labelWidth } from "./row"
import { gapText, pan, ticks, zoomAt } from "./scale"
import { useTraceView } from "./use-trace-view"
import type { TraceView } from "./use-trace-view"

// The trace waterfall. One bordered
// container: a toolbar (search, fold), the "Steps" header over the name
// column and the ruler over the chart, the rows, and the legend. See CONVENTIONS.md, "Waterfall", for the
// props and how to embed it.

const PAD_L = 8
const OVERSCAN = 6
// The name column: sized to its names until a person drags the divider.
const NAME_MIN = 160
const NAME_MAX = 640
const NAME_AUTO: Record<"full" | "compact", [number, number]> = {
  full: [200, 440],
  compact: [180, 340],
}
/** Under this the rows drop what their icons and tooltips say. */
const NARROW = 480
// The chart keeps at least this much when the divider is dragged.
const CHART_MIN = 200

export interface TraceWaterfallProps {
  /** The spans and what is known beside them. Use this, or `view`. */
  trace?: TraceInput
  /** A view made by useTraceView, when the page needs its figures too. */
  view?: TraceView
  /** The selected row: a span id (or a row id the model made). */
  selected?: string
  /** A row was chosen (click, Enter) or the selection closed (Esc). */
  onSelect?: (id: string | undefined) => void
  /** What a bar's length stands for. Tokens and cost are drawn as a share
   * of the largest bar shown. */
  measure?: Measure
  /** No toolbar, strip or legend: for a session turn. The
   * container grows with its rows up to `maxHeight`. */
  compact?: boolean
  /** Draw the stat strip inside the container (a raw trace). The run
   * page draws its own above the tabs and leaves this off. */
  strip?: boolean
  /** Compact mode: the tallest the rows area gets, in pixels. */
  maxHeight?: number
  /** Shown instead of rows when there are no spans. */
  empty?: React.ReactNode
  /** The live stream's state, for the pill; shown while the view is live. */
  stream?: "connecting" | "live" | "reconnecting"
  /** Take the keyboard on mount (the run page's timeline). */
  autoFocus?: boolean
  /** Names the remembered name-column width. */
  id?: string
  className?: string
}

export function TraceWaterfall(props: TraceWaterfallProps) {
  if (props.view) return <Waterfall {...props} view={props.view} />
  return <OwnView {...props} />
}

const NO_TRACE: TraceInput = { spans: [] }

function OwnView(props: TraceWaterfallProps) {
  const view = useTraceView(props.trace ?? NO_TRACE)
  return <Waterfall {...props} view={view} />
}

const typing = (t: EventTarget | null) =>
  t instanceof HTMLElement &&
  (t.tagName === "INPUT" ||
    t.tagName === "TEXTAREA" ||
    t.tagName === "SELECT" ||
    t.isContentEditable)

function Waterfall({
  view,
  selected,
  onSelect,
  measure = "time",
  compact = false,
  strip = false,
  maxHeight = 360,
  empty,
  stream,
  autoFocus = false,
  id = "trace",
  className,
}: TraceWaterfallProps & { view: TraceView }) {
  const { model, scale, live } = view
  const uid = React.useId()
  // "": nobody has dragged the divider; the names decide.
  const [storedName, setStoredName] = usePref(`wb.waterfall.${id}.name`, "")
  const [query, setQuery] = React.useState("")
  const [kinds, setKinds] = React.useState<ReadonlySet<LegendKind>>(new Set())
  const [collapsed, setCollapsed] = React.useState<ReadonlySet<string>>(
    new Set()
  )
  const [cursor, setCursor] = React.useState<string | undefined>(selected)
  const [zoomed, setZoom] = React.useState<[number, number] | null>(null)
  const zoom = measure === "time" ? zoomed : null
  const [band, setBand] = React.useState<[number, number] | null>(null)
  const [scrollTop, setScrollTop] = React.useState(0)
  const [size, setSize] = React.useState({ w: 0, h: 0, bar: 0 })
  const [tip, setTip] = React.useState<{
    node: TraceNode
    x: number
    y: number
  } | null>(null)

  const scroller = React.useRef<HTMLDivElement>(null)
  const search = React.useRef<HTMLInputElement>(null)
  const root = React.useRef<HTMLDivElement>(null)

  // Fold rows deeper than two levels once, when the tree first has rows.
  const seeded = React.useRef<string | undefined>(undefined)
  const rootId = model.roots.at(0)?.id
  React.useEffect(() => {
    if (rootId === undefined || seeded.current !== undefined) return
    seeded.current = rootId
    const folded = defaultCollapsed(model)
    if (selected) for (const a of ancestorIds(model, selected)) folded.delete(a)
    setCollapsed(folded)
  }, [rootId, model, selected])

  const rows = React.useMemo(
    () => visibleRows(model, { collapsed, query, kinds }),
    [model, collapsed, query, kinds]
  )
  const indexOf = React.useMemo(
    () => new Map(rows.map((r, i) => [r.node, i])),
    [rows]
  )
  // null while bars are time.
  const amounts = React.useMemo(() => {
    if (measure === "time") return null
    const of = new Map<TraceNode, Amount>()
    let max = 0
    for (const r of rows) {
      const a = amountOf(r.node, measure, r.expanded)
      if (!a) continue
      of.set(r.node, a)
      max = Math.max(max, a.value ?? 0)
    }
    return { of, max: max || 1 }
  }, [rows, measure])
  const filtering = query.trim() !== "" || kinds.size > 0
  const selectedNode = selected ? model.byId.get(selected) : undefined
  const selectedId = selectedNode?.id

  // Geometry.
  React.useLayoutEffect(() => {
    const el = scroller.current
    if (!el) return
    const read = () =>
      setSize({
        w: el.clientWidth,
        h: el.clientHeight,
        bar: el.offsetWidth - el.clientWidth,
      })
    read()
    const ro = new ResizeObserver(read)
    ro.observe(el)
    return () => ro.disconnect()
  }, [])
  // The name column: as wide as the person made it, else as wide as its
  // names need, within bounds. In a narrow container the names give way
  // first.
  const [autoMin, autoMax] = NAME_AUTO[compact ? "compact" : "full"]
  const narrow = size.w > 0 && size.w < NARROW
  const fonts = useFontsReady()
  const autoName = React.useMemo(
    () =>
      Math.min(autoMax, Math.max(autoMin, nameWidthOf(model.nodes, narrow))),
    // Measured again when the page's fonts have loaded.
    [model.nodes, autoMin, autoMax, fonts, narrow]
  )
  const chosenName = Number(storedName) || undefined
  // The widest the divider goes here: the chart keeps its minimum.
  const nameLimit = Math.max(
    NAME_MIN,
    Math.min(NAME_MAX, (size.w || Infinity) - CHART_MIN)
  )
  const nameW =
    chosenName !== undefined
      ? Math.min(nameLimit, Math.max(NAME_MIN, chosenName))
      : Math.min(autoName, Math.max(NAME_MIN, size.w * 0.5 || autoName))
  const chartW = Math.max(0, size.w - nameW)
  // The plot leaves room for the label after the last bar: the widest
  // plot at which every bar's label still ends inside the chart.
  const plotW = React.useMemo(() => {
    const room = chartW - PAD_L - 8
    let w = room
    const fit = (share: number, label: number) => {
      if (share > 0) w = Math.min(w, (room - 6 - label) / share)
    }
    if (amounts)
      for (const a of amounts.of.values())
        fit(
          (a.value ?? 0) / amounts.max,
          labelWidth(narrow ? a.short : a.text, false)
        )
    else
      for (const n of model.nodes)
        if (n.kind !== "marker")
          fit(
            scale.toDisplay(n.end) / scale.length,
            labelWidth(labelOf(n, undefined, narrow), model.slowestId === n.id)
          )
    return Math.max(1, Math.max(w, room * 0.35))
  }, [chartW, model, scale, amounts, narrow])
  const xOfAmount = React.useCallback(
    (value: number) => PAD_L + (value / (amounts?.max ?? 1)) * plotW,
    [amounts, plotW]
  )
  const v0 = zoom ? zoom[0] : 0
  const v1 = zoom
    ? Math.min(zoom[1], Math.max(scale.length, zoom[0] + 1))
    : scale.length
  const span = Math.max(1, v1 - v0)
  const xOf = React.useCallback(
    (d: number) => PAD_L + ((d - v0) / span) * plotW,
    [v0, span, plotW]
  )
  const xAt = React.useCallback(
    (t: number) => xOf(scale.toDisplay(t)),
    [xOf, scale]
  )
  const dOfClientX = (clientX: number) => {
    const el = scroller.current
    if (!el) return 0
    const x = clientX - el.getBoundingClientRect().left - nameW - PAD_L
    return Math.max(0, Math.min(scale.length, v0 + (x / plotW) * span))
  }

  // Selection from outside (a link, the landing rule): unfold and show it.
  const lastShown = React.useRef<string | undefined>(undefined)
  React.useEffect(() => {
    if (!selectedId || lastShown.current === selectedId) return
    lastShown.current = selectedId
    setCursor(selectedId)
    const up = ancestorIds(model, selectedId)
    if (up.some((a) => collapsed.has(a)))
      setCollapsed((c) => {
        const next = new Set(c)
        for (const a of up) next.delete(a)
        return next
      })
  }, [selectedId, model, collapsed])
  const reveal = React.useCallback(
    (nodeId: string) => {
      const el = scroller.current
      const i = rows.findIndex((r) => r.node.id === nodeId)
      if (!el || i < 0) return
      const top = i * ROW
      if (top < el.scrollTop + ROW) el.scrollTop = Math.max(0, top - ROW * 2)
      else if (top + ROW > el.scrollTop + el.clientHeight)
        el.scrollTop = top + ROW * 2 - el.clientHeight
    },
    [rows]
  )
  const revealed = React.useRef<string | undefined>(undefined)
  React.useEffect(() => {
    if (!selectedId || revealed.current === selectedId) return
    if (!rows.some((r) => r.node.id === selectedId)) return
    revealed.current = selectedId
    reveal(selectedId)
  }, [selectedId, rows, reveal])

  React.useEffect(() => {
    if (autoFocus) scroller.current?.focus({ preventScroll: true })
  }, [autoFocus])

  // "/" and ⌘F focus the search (full mode only: one search per page).
  React.useEffect(() => {
    if (compact) return
    const onKey = (e: KeyboardEvent) => {
      const find = (e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "f"
      const slash =
        e.key === "/" && !e.metaKey && !e.ctrlKey && !typing(e.target)
      if (!find && !slash) return
      if (!root.current?.offsetParent) return // not on screen (another tab)
      e.preventDefault()
      search.current?.focus()
      search.current?.select()
    }
    window.addEventListener("keydown", onKey)
    return () => window.removeEventListener("keydown", onKey)
  }, [compact])

  // Zoom: ctrl+wheel and pinch (which browsers report as ctrl+wheel);
  // a sideways wheel pans a zoomed chart.
  const zoomRef = React.useRef({
    v0,
    v1,
    length: scale.length,
    dOf: dOfClientX,
    on: measure === "time",
  })
  zoomRef.current = {
    v0,
    v1,
    length: scale.length,
    dOf: dOfClientX,
    on: measure === "time",
  }
  React.useEffect(() => {
    const el = root.current
    if (!el) return
    const onWheel = (e: WheelEvent) => {
      const z = zoomRef.current
      if (!z.on) return
      if (e.ctrlKey || e.metaKey) {
        e.preventDefault()
        const next = zoomAt(
          z.v0,
          z.v1,
          z.dOf(e.clientX),
          Math.exp(e.deltaY * 0.0025),
          z.length
        )
        setZoom(next[1] - next[0] >= z.length - 0.5 ? null : next)
      } else if (
        z.v1 - z.v0 < z.length - 0.5 &&
        (e.shiftKey || Math.abs(e.deltaX) > Math.abs(e.deltaY))
      ) {
        e.preventDefault()
        const delta = ((e.shiftKey ? e.deltaY : e.deltaX) / 600) * (z.v1 - z.v0)
        setZoom(pan(z.v0, z.v1, delta, z.length))
      }
    }
    el.addEventListener("wheel", onWheel, { passive: false })
    return () => el.removeEventListener("wheel", onWheel)
  }, [])

  // The ruler: drag selects a range to zoom, double-click resets.
  const drag = React.useRef<{ from: number; moved: boolean } | null>(null)
  const onRulerDown = (e: React.PointerEvent<HTMLDivElement>) => {
    if (e.button !== 0 || measure !== "time") return
    e.currentTarget.setPointerCapture(e.pointerId)
    drag.current = { from: dOfClientX(e.clientX), moved: false }
  }
  const onRulerMove = (e: React.PointerEvent<HTMLDivElement>) => {
    const g = drag.current
    if (!g) return
    const to = dOfClientX(e.clientX)
    if (Math.abs(xOf(to) - xOf(g.from)) > 4) g.moved = true
    if (g.moved) setBand([Math.min(g.from, to), Math.max(g.from, to)])
  }
  const onRulerUp = (e: React.PointerEvent<HTMLDivElement>) => {
    const g = drag.current
    drag.current = null
    setBand(null)
    if (!g?.moved) return
    const to = dOfClientX(e.clientX)
    const a = Math.min(g.from, to)
    const b = Math.max(g.from, to)
    if (b - a > 1) setZoom([a, b])
  }
  /** Zoom on the row the keys are on. */
  const zoomBy = (factor: number) => {
    const n = cursor === undefined ? undefined : model.byId.get(cursor)
    const at = n ? scale.toDisplay((n.start + n.end) / 2) : (v0 + v1) / 2
    const next = zoomAt(
      v0,
      v1,
      Math.max(v0, Math.min(v1, at)),
      factor,
      scale.length
    )
    setZoom(next[1] - next[0] >= scale.length - 0.5 ? null : next)
  }

  // Stable, so that a scroll renders only the rows that come in.
  const toggle = React.useCallback(
    (nodeId: string) =>
      setCollapsed((c) => {
        const next = new Set(c)
        if (!next.delete(nodeId)) next.add(nodeId)
        return next
      }),
    []
  )
  const select = React.useRef(onSelect)
  select.current = onSelect
  const pick = React.useCallback((n: TraceNode) => {
    setTip(null)
    setCursor(n.id)
    select.current?.(n.id)
  }, [])

  const onKeyDown = (e: React.KeyboardEvent) => {
    if (typing(e.target) || e.metaKey || e.ctrlKey || e.altKey) return
    const i = rows.findIndex((r) => r.node.id === cursor)
    const go = (j: number) => {
      const row = rows.at(Math.max(0, Math.min(rows.length - 1, j)))
      if (!row) return
      setCursor(row.node.id)
      reveal(row.node.id)
    }
    const row = i >= 0 ? rows[i] : undefined
    if (measure === "time") {
      if (e.key === "+" || e.key === "=") zoomBy(0.5)
      else if (e.key === "-") zoomBy(2)
      else if (e.key === "0") setZoom(null)
      else if (zoom && e.shiftKey && /^Arrow(Left|Right)$/.test(e.key))
        setZoom(
          pan(v0, v1, (e.key === "ArrowLeft" ? -span : span) / 4, scale.length)
        )
      else return moveBy(e, i, row, go)
      e.preventDefault()
      return
    }
    moveBy(e, i, row, go)
  }

  const moveBy = (
    e: React.KeyboardEvent,
    i: number,
    row: TraceRow | undefined,
    go: (j: number) => void
  ) => {
    switch (e.key) {
      case "ArrowDown":
        go(i + 1)
        break
      case "ArrowUp":
        go(i < 0 ? 0 : i - 1)
        break
      case "Home":
        go(0)
        break
      case "End":
        go(rows.length - 1)
        break
      case "ArrowRight":
        if (!row) return
        if (row.expandable && !row.expanded) toggle(row.node.id)
        else if (row.expandable) go(i + 1)
        break
      case "ArrowLeft":
        if (!row) return
        if (row.expandable && row.expanded && !filtering) toggle(row.node.id)
        else if (row.node.parent) {
          setCursor(row.node.parent.id)
          reveal(row.node.parent.id)
        }
        break
      case "Enter":
        if (!row) return
        onSelect?.(row.node.id)
        break
      case "Escape":
        if (selectedId) onSelect?.(undefined)
        else return
        break
      default:
        return
    }
    e.preventDefault()
  }

  // Windowing: only the rows near the viewport are in the DOM.
  const viewH = compact ? Math.min(rows.length * ROW, maxHeight) : size.h || 400
  const first = Math.max(0, Math.floor(scrollTop / ROW) - OVERSCAN)
  const last = Math.min(
    rows.length,
    Math.ceil((scrollTop + viewH) / ROW) + OVERSCAN
  )
  const stuck = stickyRows(rows, indexOf, scrollTop)

  // A trace without a row yet (a queued run) has no time to rule.
  const none = model.nodes.length === 0
  const tickList = React.useMemo(
    () =>
      none
        ? []
        : amounts
          ? amountTicks(amounts.max, plotW, measure as "tokens" | "cost").map(
              (t) => ({ x: xOfAmount(t.d), label: t.label })
            )
          : ticks(scale, v0, v1, plotW).map((t) => ({
              x: xOf(t.d),
              label: t.label,
            })),
    [none, amounts, measure, scale, v0, v1, plotW, xOf, xOfAmount]
  )
  // Where a long wait is cut out: its middle, and its length on the ruler.
  const cuts = React.useMemo(() => {
    if (amounts) return []
    let free = 0
    return scale.gaps.flatMap((gap) => {
      const x = xOf((gap.d0 + gap.d1) / 2)
      if (x < 0 || x > chartW) return []
      const text = gapText(gap)
      const w = text.length * 6.8 + 12
      const left = Math.max(0, Math.min(chartW - w - 2, x - w / 2))
      // Two waits close together: the second is said on its row only.
      const fits = left >= free
      if (fits) free = left + w + 4
      return [{ x, text, left, w, fits }]
    })
  }, [amounts, scale, xOf, chartW])
  const cutXs = React.useMemo(() => cuts.map((c) => c.x), [cuts])
  // A tick's label is drawn right of its line: left out where it would
  // run under a wait's length or past the chart's edge.
  const labelled = (t: { x: number; label: string }) => {
    const to = t.x + 6 + t.label.length * 6.8
    if (to > chartW) return false
    return !cuts.some((c) => c.fits && c.left < to && c.left + c.w > t.x)
  }

  const rowOf = (r: TraceRow, top: number, stay = false) => {
    const n = r.node
    const at = indexOf.get(n)!
    const up = n.parent?.base === "model" ? indexOf.get(n.parent) : undefined
    return (
      <Row
        key={n.id}
        id={`${uid}${stay ? "stay" : ""}${n.id}`}
        row={r}
        top={top}
        askedUp={stay || up === undefined ? undefined : at - up}
        nameW={nameW}
        chartW={chartW}
        xAt={xAt}
        cuts={cutXs}
        slowest={!amounts && model.slowestId === n.id}
        amount={amounts ? (amounts.of.get(n) ?? null) : undefined}
        xOfAmount={xOfAmount}
        isCursor={n.id === cursor}
        isSelected={n.id === selectedId}
        filtering={filtering}
        narrow={narrow}
        now={view.ticking ? model.t1 : 0}
        onToggle={toggle}
        onPick={pick}
        onTip={setTip}
      />
    )
  }
  const cursorAt = rows.findIndex((r) => r.node.id === cursor)

  return (
    <div
      ref={root}
      className={cn(
        "flex min-h-0 min-w-0 flex-col overflow-hidden rounded-alert border bg-card",
        !compact && "h-full",
        className
      )}
    >
      {!compact && (
        <div className="flex h-9 flex-none items-center gap-2 border-b pr-2 pl-3">
          <span className="text-sm font-medium">Trace</span>
          {live && <LivePill state={stream ?? "live"} />}
          <div className="ml-auto flex min-w-0 items-center gap-1">
            {zoom && (
              <Button
                size="sm"
                variant="ghost"
                onClick={() => setZoom(null)}
                title="Reset zoom (0, or double-click the ruler)"
              >
                <ZoomOutIcon />
                Reset zoom
              </Button>
            )}
            <Button
              size="icon-sm"
              variant="ghost"
              aria-label="Expand all"
              title="Expand all"
              disabled={filtering}
              onClick={() => setCollapsed(new Set())}
            >
              <ChevronsUpDownIcon />
            </Button>
            <Button
              size="icon-sm"
              variant="ghost"
              aria-label="Collapse all"
              title="Collapse all"
              disabled={filtering}
              onClick={() => {
                const all = allExpandable(model)
                for (const r of model.roots) all.delete(r.id)
                setCollapsed(all)
              }}
            >
              <ChevronsDownUpIcon />
            </Button>
            <label className="relative flex h-7 w-56 min-w-0 items-center">
              <SearchIcon className="pointer-events-none absolute left-2 size-3.5 text-subtle-foreground" />
              <input
                ref={search}
                type="search"
                value={query}
                onChange={(e) => {
                  setQuery(e.target.value)
                  if (scroller.current) scroller.current.scrollTop = 0
                }}
                onKeyDown={(e) => {
                  if (e.key === "Escape") {
                    e.stopPropagation()
                    if (query) setQuery("")
                    else scroller.current?.focus()
                  } else if (e.key === "Enter" || e.key === "ArrowDown") {
                    e.preventDefault()
                    const hit = rows.find((r) => !r.expandable) ?? rows.at(0)
                    if (hit) setCursor(hit.node.id)
                    scroller.current?.focus()
                  }
                }}
                placeholder="Search steps"
                aria-label="Search steps"
                className="h-7 w-full min-w-0 rounded-input border border-input bg-input-background pr-9 pl-7 text-sm outline-none placeholder:text-subtle-foreground focus-visible:border-ring [&::-webkit-search-cancel-button]:hidden"
              />
              <Kbd size="sm" className="absolute right-1.5">
                ⌘F
              </Kbd>
            </label>
          </div>
        </div>
      )}

      {strip && !compact && <Strip view={view} />}
      {model.repaired && (
        <p
          role="note"
          className="flex-none border-b px-3 py-1 text-xs text-warning-foreground"
        >
          {repairedText(model.repaired)}
        </p>
      )}

      <div
        className={cn("relative flex min-h-0 flex-col", !compact && "flex-1")}
      >
        {/* "Steps" over the names, the ruler over the chart. */}
        <div
          className="flex h-7 flex-none border-b text-xs text-muted-foreground"
          style={{ paddingRight: size.bar }}
        >
          <div
            className="relative flex flex-none items-center gap-1.5 border-r pl-3"
            style={{ width: nameW }}
          >
            <ListTreeIcon className="size-3.5 text-subtle-foreground" />
            <span className="font-medium">Steps</span>
            {!none && (
              <span className="font-mono text-subtle-foreground">
                {filtering
                  ? `${count(rows.length)} of ${count(model.nodes.length)}`
                  : count(model.nodes.length)}
              </span>
            )}
          </div>
          <div
            className={cn(
              "relative min-w-0 flex-1 touch-none overflow-hidden select-none",
              !amounts && "cursor-crosshair"
            )}
            onPointerDown={onRulerDown}
            onPointerMove={onRulerMove}
            onPointerUp={onRulerUp}
            onPointerCancel={() => {
              drag.current = null
              setBand(null)
            }}
            onDoubleClick={() => setZoom(null)}
            title={amounts ? undefined : "Drag to zoom · double-click to reset"}
          >
            {tickList.map((t) => (
              <span
                key={t.x}
                className="absolute top-0 flex h-full items-center border-l pl-1 font-mono text-[11px] whitespace-nowrap text-subtle-foreground"
                style={{ left: t.x }}
              >
                {labelled(t) ? t.label : ""}
              </span>
            ))}
            {cuts.map(
              (c) =>
                c.fits && (
                  <span
                    key={c.x}
                    className="absolute inset-y-1 rounded-sm border border-input bg-background px-1 text-center font-mono text-[11px] leading-[18px] whitespace-nowrap text-foreground"
                    style={{ left: c.left, width: c.w }}
                  >
                    {c.text}
                  </span>
                )
            )}
            {band && (
              <span
                className="absolute inset-y-0 bg-foreground/10"
                style={{
                  left: xOf(band[0]),
                  width: Math.max(0, xOf(band[1]) - xOf(band[0])),
                }}
              />
            )}
          </div>
        </div>

        <div
          className={cn("relative min-h-0", !compact && "flex-1")}
          style={compact ? { height: Math.max(viewH, ROW * 2) } : undefined}
        >
          {/* Behind the rows: gridlines. */}
          <div
            aria-hidden
            className="pointer-events-none absolute inset-y-0 overflow-hidden"
            style={{ left: nameW, right: size.bar }}
          >
            {tickList.map((t) => (
              <span
                key={t.x}
                className="absolute inset-y-0 border-l border-border/60"
                style={{ left: t.x }}
              />
            ))}
          </div>

          <div
            ref={scroller}
            role="tree"
            aria-label="Trace steps"
            aria-activedescendant={
              cursorAt >= first && cursorAt < last
                ? `${uid}${rows[cursorAt].node.id}`
                : undefined
            }
            tabIndex={0}
            onKeyDown={onKeyDown}
            onFocus={() => {
              if (cursorAt < 0) setCursor(rows.at(0)?.node.id)
            }}
            onScroll={(e) => setScrollTop(e.currentTarget.scrollTop)}
            onMouseLeave={() => setTip(null)}
            onDoubleClick={(e) => {
              if ((e.target as HTMLElement).closest("[data-chart]"))
                setZoom(null)
            }}
            className="absolute inset-0 overflow-x-hidden overflow-y-auto outline-none"
          >
            {model.nodes.length === 0 ? (
              <div className="flex h-full items-center justify-center px-4 text-center text-xs text-muted-foreground">
                {empty ?? "No spans were recorded."}
              </div>
            ) : rows.length === 0 ? (
              <div className="flex h-full flex-col items-center justify-center gap-2 px-4 text-center">
                <p className="text-sm font-medium">No matching steps</p>
                <p className="text-xs text-muted-foreground">
                  Nothing in this trace matches
                  {query.trim() ? ` “${query.trim()}”` : " the filter"}.
                </p>
                <Button
                  size="sm"
                  variant="secondary"
                  onClick={() => {
                    setQuery("")
                    setKinds(new Set())
                  }}
                >
                  Clear
                </Button>
              </div>
            ) : (
              <div className="relative" style={{ height: rows.length * ROW }}>
                {rows
                  .slice(first, last)
                  .map((r, k) => rowOf(r, (first + k) * ROW))}
              </div>
            )}
          </div>

          {/* Agent rows stay while their children scroll under them. */}
          {stuck.length > 0 && (
            <div
              className="absolute top-0 left-0 z-20 border-b bg-card"
              style={{ right: size.bar, height: stuck.length * ROW }}
            >
              {stuck.map((r, k) => rowOf(r, k * ROW, true))}
            </div>
          )}

          {/* Over the rows: the cuts, as far down as there are rows. */}
          {cuts.map((c) => (
            <Cut
              key={c.x}
              x={nameW + c.x}
              height={rows.length * ROW - scrollTop}
            />
          ))}
        </div>
        <NameResizer
          width={nameW}
          min={NAME_MIN}
          max={nameLimit}
          onWidth={(w) =>
            setStoredName(w === null ? null : String(Math.round(w)))
          }
        />
      </div>

      {!compact && (
        <Legend
          model={model}
          kinds={kinds}
          onKinds={(k) => {
            setKinds(k)
            if (scroller.current) scroller.current.scrollTop = 0
          }}
        />
      )}

      {tip && <Tip tip={tip} model={view.model} />}
    </div>
  )
}

/** Cut: two torn edges down the rows, where a wait was cut short. */
function Cut({ x, height }: { x: number; height: number }) {
  const id = React.useId()
  return (
    <svg
      aria-hidden
      data-cut
      width={CUT * 2}
      className="pointer-events-none absolute top-0 z-20 max-h-full bg-card stroke-neutral"
      style={{ left: x - CUT, height: Math.max(0, height) }}
    >
      <pattern
        id={id}
        width={CUT * 2}
        height={16}
        patternUnits="userSpaceOnUse"
      >
        <path d="M1 0L4 8L1 16M12 0L15 8L12 16" fill="none" />
      </pattern>
      <rect width="100%" height="100%" stroke="none" fill={`url(#${id})`} />
    </svg>
  )
}

/** useFontsReady turns true when the page's fonts have loaded: text
 * measured before that was measured in the fallback font. */
function useFontsReady(): boolean {
  const [ready, setReady] = React.useState(false)
  React.useEffect(() => {
    let on = true
    const fonts = typeof document === "undefined" ? undefined : document.fonts
    if (!fonts) return
    void fonts.ready.then(() => on && setReady(true))
    return () => {
      on = false
    }
  }, [])
  return ready
}

/** stickyRows: the agent rows that stay at the top: the agent ancestors
 * of the first row under the stack whose own row has scrolled away. */
function stickyRows(
  rows: TraceRow[],
  index: ReadonlyMap<TraceNode, number>,
  scrollTop: number
): TraceRow[] {
  if (scrollTop <= 0 || rows.length === 0) return []
  let stack: TraceRow[] = []
  for (let pass = 0; pass < 4; pass++) {
    const at = Math.floor((scrollTop + stack.length * ROW) / ROW)
    const under = rows.at(Math.min(rows.length - 1, at))
    if (!under) break
    const chain: TraceRow[] = []
    for (let n = under.node.parent; n; n = n.parent) {
      const i = index.get(n)
      if (i === undefined || n.base !== "agent") continue
      chain.unshift(rows[i])
    }
    const next = chain.filter(
      (r, k) => index.get(r.node)! * ROW < scrollTop + k * ROW
    )
    if (next.length === stack.length) {
      stack = next
      break
    }
    stack = next
  }
  return stack.slice(0, 3)
}

/** The divider between the names and the chart, over the header and
 * the rows: drag, ←/→ (16px), Home/End (the limits); a double-click or
 * Delete gives the width back to the names. */
function NameResizer({
  width,
  min,
  max,
  onWidth,
}: {
  width: number
  min: number
  max: number
  /** null: forget the chosen width. */
  onWidth: (w: number | null) => void
}) {
  const from = React.useRef<{ x: number; w: number } | null>(null)
  const [dragging, setDragging] = React.useState(false)
  const clamp = (w: number) => Math.max(min, Math.min(max, w))
  const stop = () => {
    from.current = null
    setDragging(false)
  }
  return (
    <div
      role="separator"
      aria-orientation="vertical"
      aria-label="Resize the name column"
      aria-valuenow={Math.round(width)}
      aria-valuemin={min}
      aria-valuemax={Math.round(max)}
      tabIndex={0}
      title="Drag to resize · double-click to fit the names"
      className={cn(
        "absolute inset-y-0 z-30 w-2 -translate-x-1/2 cursor-col-resize touch-none outline-none after:absolute after:inset-y-0 after:left-1/2 after:w-0.5 after:-translate-x-1/2 hover:after:bg-ring focus-visible:after:bg-ring",
        dragging && "after:bg-ring"
      )}
      style={{ left: width }}
      onPointerDown={(e) => {
        if (e.button !== 0) return
        e.preventDefault()
        e.currentTarget.setPointerCapture(e.pointerId)
        e.currentTarget.focus()
        from.current = { x: e.clientX, w: width }
        setDragging(true)
      }}
      onPointerMove={(e) => {
        const f = from.current
        if (f) onWidth(clamp(f.w + e.clientX - f.x))
      }}
      onPointerUp={stop}
      onPointerCancel={stop}
      onDoubleClick={() => onWidth(null)}
      onKeyDown={(e) => {
        if (e.key === "ArrowLeft") onWidth(clamp(width - 16))
        else if (e.key === "ArrowRight") onWidth(clamp(width + 16))
        else if (e.key === "Home") onWidth(min)
        else if (e.key === "End") onWidth(max)
        else if (e.key === "Delete" || e.key === "Backspace") onWidth(null)
        else return
        e.preventDefault()
        e.stopPropagation()
      }}
    />
  )
}

// Text is measured on a canvas in the page's own font; where there is
// no canvas (tests) a per-character estimate stands in. A long run says
// the same few names thousands of times: each is measured once.
function textMeter(): (text: string, px: number, weight: number) => number {
  let canvas: CanvasRenderingContext2D | null = null
  if (typeof CanvasRenderingContext2D !== "undefined")
    canvas = document.createElement("canvas").getContext("2d")
  const family = getComputedStyle(document.body).fontFamily
  const seen = new Map<string, number>()
  return (text, px, weight) => {
    if (!canvas) return text.length * px * 0.56
    const key = `${weight} ${text}`
    let w = seen.get(key)
    if (w === undefined) {
      canvas.font = `${weight} ${px}px ${family}`
      w = canvas.measureText(text).width
      seen.set(key, w)
    }
    return w
  }
}

/** nameWidthOf: the name column a tree needs: indent, chevron, icon, the
 * name and its muted word, the marks after them. */
function nameWidthOf(nodes: readonly TraceNode[], narrow: boolean): number {
  const textWidth = textMeter()
  let w = 0
  for (const n of nodes)
    w = Math.max(
      w,
      6 +
        n.depth * indentOf(narrow) +
        16 +
        6 +
        20 +
        6 +
        textWidth(n.label, 13, n.base === "agent" ? 600 : 500) +
        (n.failed ? 18 : 0) +
        (n.secondary && !narrow ? 6 + textWidth(n.secondary, 12, 400) : 0) +
        (n.glyph ? 18 : 0) +
        12
    )
  return Math.ceil(w)
}

function Tip({
  tip,
  model,
}: {
  tip: { node: TraceNode; x: number; y: number }
  model: TraceView["model"]
}) {
  const n = tip.node
  const w = typeof window === "undefined" ? 1200 : window.innerWidth
  const h = typeof window === "undefined" ? 800 : window.innerHeight
  const left = Math.min(tip.x + 14, w - 300)
  const below = tip.y + 18 + 70 < h
  return (
    <div
      role="tooltip"
      className="pointer-events-none fixed z-50 flex max-w-72 flex-col gap-0.5 rounded-sm bg-foreground px-2 py-1 text-xs text-background"
      style={{
        left,
        top: below ? tip.y + 18 : undefined,
        bottom: below ? undefined : h - tip.y + 10,
      }}
    >
      <span className="truncate font-medium">{gist(n)}</span>
      {n.kind !== "marker" && (
        <span className="font-mono opacity-80">
          {offset(n.start - model.t0)} ·{" "}
          {n.running && n.kind !== "waiting"
            ? "running"
            : labelOf(n, undefined, false)}
          {n.tokensIn !== undefined &&
            n.base === "model" &&
            ` · ${tokens(n.tokensIn)} in, ${tokens(n.tokensOut ?? 0)} out`}
        </span>
      )}
      {n.note && <span className="opacity-80">{n.note}</span>}
      {n.glyph && <span className="opacity-80">{n.glyph.title}</span>}
    </div>
  )
}

function Strip({ view }: { view: TraceView }) {
  const s = view.stats
  const services = new Set(
    view.model.nodes.map((n) => n.span?.service).filter(Boolean)
  )
  const cells: [string, string, boolean?][] = [
    ["Duration", duration(s.elapsed)],
    ["Spans", count(view.model.nodes.length)],
    ["Services", count(services.size)],
    ["Model calls", count(s.modelCalls)],
    ["Tool calls", count(s.toolCalls)],
    ["Errors", count(s.failed), s.failed > 0],
  ]
  return (
    <dl className="grid flex-none grid-cols-6 border-b max-sm:grid-cols-3">
      {cells.map(([label, value, danger], i) => (
        <div
          key={label}
          className={cn(
            "flex min-w-0 flex-col gap-0.5 px-3 py-2",
            i % 3 > 0 && "border-l",
            i === 3 && "sm:border-l",
            i > 2 && "max-sm:border-t"
          )}
        >
          <dt className="truncate text-xs text-muted-foreground">{label}</dt>
          <dd
            className={cn("truncate stat", danger && "text-danger-foreground")}
          >
            {value}
          </dd>
        </div>
      ))}
    </dl>
  )
}
