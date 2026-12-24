import { Link } from "@tanstack/react-router"
import type { LinkProps } from "@tanstack/react-router"
import * as React from "react"

import { useRoving } from "@/components/console/roving"
import { cn } from "@/lib/utils"

export interface Column<T> {
  key: string
  header: React.ReactNode
  /** A CSS grid track: "96px", "minmax(0,1fr)", "minmax(120px,2fr)". */
  width: string
  align?: "left" | "right"
  /** Numbers, ids, durations, cost: mono with tabular figures. */
  mono?: boolean
  /** Secondary text colour for the whole column. */
  muted?: boolean
  /** Drop the column when the table is narrower than this many pixels
   * (its own width, not the window's: a detail may be open beside it).
   * Give it to the columns a narrow list can do without. */
  hideBelow?: number
  cell: (row: T) => React.ReactNode
}

// The dense table every list uses. Rows are 32px, the header 28px, cells
// have 8px of padding. A row with a rowLink is a real link (middle-click
// and copy-link work) and the rows are one stop of the Tab key: ↑/↓ or j/k
// move between them, Home/End jump, Enter opens. A row that opens nothing
// is no stop, and the table names the columns it had no room for.
// It has no card around it: on a list page the table is the page (wrap it
// in <Page flush>); inside a section it sits in one bordered container.
//
//   <DataTable label="Runs" columns={columns} rows={runs} rowKey={(r) => r.id}
//     rowLink={(r) => ({ to: "/runs/$runId", params: { runId: r.id } })} />
export function DataTable<T>({
  label,
  columns: allColumns,
  rows,
  rowKey,
  rowLink,
  selectedKey,
  bordered = false,
  stickyHeader = true,
  footer,
  className,
}: {
  /** The accessible name: "Runs". */
  label: string
  columns: Column<T>[]
  rows: readonly T[]
  rowKey: (row: T) => string
  rowLink?: (row: T) => LinkProps
  /** The row shown as selected (its detail is open beside the table). */
  selectedKey?: string
  /** Draw the container border (a table inside a padded page). */
  bordered?: boolean
  stickyHeader?: boolean
  /** Under the last row: "Load more", a count. */
  footer?: React.ReactNode
  className?: string
}) {
  // The room the table has: its scroll container's width.
  const table = React.useRef<HTMLDivElement>(null)
  const [room, setRoom] = React.useState<number>()
  React.useLayoutEffect(() => {
    const el = table.current?.parentElement
    if (!el || typeof ResizeObserver === "undefined") return
    setRoom(el.clientWidth)
    const ro = new ResizeObserver(() => setRoom(el.clientWidth))
    ro.observe(el)
    return () => ro.disconnect()
  }, [])
  const fits = (c: Column<T>) =>
    room === undefined || !c.hideBelow || room >= c.hideBelow
  const columns = allColumns.filter(fits)
  // What a row opens says the rest; without one nothing does.
  const left = rowLink
    ? []
    : allColumns.filter((c) => !fits(c)).map((c) => c.header)
  const template = columns.map((c) => c.width).join(" ")

  const { ref: grid, ...roving } = useRoving<HTMLDivElement>("[data-row]")
  // "Load more" is gone, or cannot be pressed, once the rows are there:
  // the focus it had goes to the first of them.
  const loads = React.useRef(false)
  const had = React.useRef(rows.length)
  React.useEffect(() => {
    const from = had.current
    had.current = rows.length
    if (!loads.current || rows.length <= from) return
    if (document.activeElement !== document.body) return
    loads.current = false
    grid.current?.querySelectorAll<HTMLElement>("[data-row]")[from].focus()
  }, [rows.length])

  const cellClass = (c: Column<T>) =>
    cn(
      "flex min-w-0 items-center px-2",
      c.align === "right" && "justify-end text-right",
      c.mono && "font-mono text-xs tabular-nums",
      c.muted && "text-muted-foreground"
    )

  const rowClass =
    "grid h-8 items-stretch border-b border-table-border outline-none hover:bg-muted/60 focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring aria-selected:bg-table-row-selected data-[selected]:bg-table-row-selected"

  return (
    <div
      ref={table}
      className={cn(
        "min-w-fit text-sm",
        bordered && "overflow-hidden rounded-alert border bg-card",
        className
      )}
    >
      <div
        ref={grid}
        role={rowLink ? "grid" : "table"}
        aria-label={label}
        {...(rowLink && roving)}
        className="outline-none"
      >
        <div
          role="row"
          className={cn(
            "grid h-7 items-stretch border-b border-table-border bg-background",
            bordered && "bg-card",
            stickyHeader && "sticky top-0 z-10"
          )}
          style={{ gridTemplateColumns: template }}
        >
          {columns.map((c) => (
            <div
              key={c.key}
              role="columnheader"
              title={typeof c.header === "string" ? c.header : undefined}
              className={cn(
                "flex min-w-0 items-center truncate px-2 table-head",
                c.align === "right" && "justify-end"
              )}
            >
              {c.header}
            </div>
          ))}
        </div>
        <div
          role="rowgroup"
          className={cn(
            bordered &&
              !footer &&
              left.length === 0 &&
              "[&>*:last-child]:border-b-0"
          )}
        >
          {rows.map((row) => {
            const key = rowKey(row)
            const cells = columns.map((c) => {
              const cell = c.cell(row)
              return (
                <div
                  key={c.key}
                  role={rowLink ? "gridcell" : "cell"}
                  title={typeof cell === "string" ? cell : undefined}
                  className={cellClass(c)}
                >
                  <span className="min-w-0 truncate py-1 [&_a]:py-1">
                    {cell}
                  </span>
                </div>
              )
            })
            const selected = key === selectedKey
            return rowLink ? (
              <Link
                key={key}
                {...rowLink(row)}
                role="row"
                data-row
                tabIndex={-1}
                aria-selected={selected || undefined}
                className={rowClass}
                style={{ gridTemplateColumns: template }}
              >
                {cells}
              </Link>
            ) : (
              <div
                key={key}
                role="row"
                data-selected={selected || undefined}
                className={rowClass}
                style={{ gridTemplateColumns: template }}
              >
                {cells}
              </div>
            )
          })}
        </div>
      </div>
      {(footer || left.length > 0) && (
        <div
          onFocus={() => (loads.current = true)}
          onBlur={() => (loads.current = false)}
          className="flex min-h-8 flex-wrap items-center justify-center gap-x-2 px-2 py-1 text-center text-xs text-muted-foreground"
        >
          {footer}
          {left.length > 0 && (
            <span>
              Only in a wider window:{" "}
              {left.map((h, i) => (
                <React.Fragment key={i}>
                  {i > 0 && ", "}
                  {h}
                </React.Fragment>
              ))}
            </span>
          )}
        </div>
      )}
    </div>
  )
}
