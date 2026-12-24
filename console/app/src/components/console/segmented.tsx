import { Link } from "@tanstack/react-router"
import type { LinkProps } from "@tanstack/react-router"

import { count } from "@/lib/format"
import { cn } from "@/lib/utils"

// Segmented: a small switch between a few views of the same thing (a
// time window, what a table groups by). Each option is a link, so the
// choice is a URL.
//
//   <Segmented label="Window" options={[{ label: "24h", link: {…}, active: true }]} />
export function Segmented({
  label,
  options,
  className,
}: {
  /** The accessible name of the group. */
  label: string
  options: {
    label: string
    link: LinkProps
    active: boolean
    title?: string
    /** How many are behind it. */
    count?: number
  }[]
  className?: string
}) {
  return (
    <nav
      aria-label={label}
      className={cn(
        "inline-flex h-7 flex-none items-center gap-0.5 rounded-input border bg-muted p-px",
        className
      )}
    >
      {options.map((o) => (
        <Link
          key={o.label}
          {...o.link}
          replace
          title={o.title}
          // The router says "page" too, over ours: only for this very link.
          activeOptions={{ exact: true, includeSearch: true }}
          aria-current={o.active ? "page" : undefined}
          className="inline-flex h-full items-center gap-1.5 rounded-[4px] border border-transparent px-2 text-xs font-medium whitespace-nowrap text-muted-foreground outline-none hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring aria-[current=page]:border-neutral aria-[current=page]:bg-background aria-[current=page]:font-semibold aria-[current=page]:text-foreground"
        >
          {o.label}
          {o.count !== undefined && (
            <span className="font-mono tabular-nums">{count(o.count)}</span>
          )}
        </Link>
      ))}
    </nav>
  )
}
