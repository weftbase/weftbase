import * as React from "react"

import { cn } from "@/lib/utils"

import { TimeLeft } from "./time-left"

/** On a page of its own, or a part of the inspector. */
export type CardVariant = "page" | "inspector"

/** CardShell: one call that waits, or waited, for a decision: who asks
 * for what, what there is to know, and at its foot the answer. */
export function CardShell({
  ref,
  title,
  agent,
  asks,
  tool,
  args,
  expires,
  state,
  variant,
  heard,
  left,
  right,
  foot,
}: {
  ref: React.Ref<HTMLElement>
  title: React.Ref<HTMLHeadingElement>
  agent: string
  /** "asks to run", "asked to run". */
  asks: string
  tool: string
  /** The arguments in one line. */
  args: string
  /** When it expires, while that still counts. */
  expires?: string
  state?: React.ReactNode
  variant: CardVariant
  /** What a screen reader is told as it happens. */
  heard: string
  left: React.ReactNode
  right: React.ReactNode
  foot: React.ReactNode
}) {
  const id = React.useId()
  const page = variant === "page"
  return (
    <section
      ref={ref}
      aria-labelledby={id}
      className={cn(
        "@container flex flex-col bg-background",
        page ? "min-h-full" : "border-b"
      )}
    >
      <p role="status" className="sr-only">
        {heard}
      </p>
      <div
        className={cn(
          "flex flex-1 flex-col gap-5",
          page ? "p-4 @min-[720px]:p-6" : "p-3"
        )}
      >
        <header className="flex flex-col gap-1">
          <p className="flex flex-wrap items-center gap-x-2 gap-y-1 text-sm">
            <span className="font-medium">{agent}</span>
            <span className="text-muted-foreground">{asks}</span>
            {state}
            <TimeLeft expires={expires} />
          </p>
          <h2
            id={id}
            ref={title}
            tabIndex={-1}
            className={cn(
              "w-fit max-w-full rounded-sm font-semibold break-words outline-none focus-visible:outline-2 focus-visible:outline-offset-4 focus-visible:outline-ring",
              page ? "text-lg leading-6" : "text-sm leading-5"
            )}
          >
            <span className="font-mono">{tool}</span>{" "}
            <span className="line-clamp-4 font-medium">{args}</span>
          </h2>
        </header>
        <div className="grid gap-x-10 gap-y-5 @min-[860px]:grid-cols-[minmax(0,1fr)_minmax(0,420px)]">
          <div className="flex min-w-0 flex-col gap-5">{left}</div>
          <div className="flex min-w-0 flex-col gap-5">{right}</div>
        </div>
      </div>
      <div
        className={cn(
          "sticky bottom-0 z-10 border-t bg-surface py-3",
          page ? "px-4 @min-[720px]:px-6" : "px-3"
        )}
      >
        {foot}
      </div>
    </section>
  )
}

/** Part: a titled part of the card. */
export const Part = ({
  title,
  children,
}: {
  title: string
  children: React.ReactNode
}) => (
  <section className="flex min-w-0 flex-col gap-1.5">
    <h3 className="text-xs font-medium text-muted-foreground">{title}</h3>
    {children}
  </section>
)

/** useCardKeys: the keys of the card that is shown. They are nobody's
 * while a field, a menu or another dialog has the keyboard, or a row of
 * the queue whose card is not this one. */
export function useCardKeys(
  card: React.RefObject<HTMLElement | null>,
  enabled: boolean,
  /** Answers whether it took the key. */
  take: (key: "a" | "d" | "Escape") => boolean
) {
  const onKey = React.useEffectEvent((e: KeyboardEvent) => {
    const { key, target } = e
    if (key !== "a" && key !== "d" && key !== "Escape") return
    if (e.defaultPrevented || e.repeat || e.metaKey || e.ctrlKey || e.altKey)
      return
    const over = Array.from(
      document.querySelectorAll("[role=dialog], [role=menu], [role=listbox]")
    ).some((el) => !el.contains(card.current))
    if (over) return
    const el = target instanceof Element ? target : null
    if (el?.closest("[data-row]:not([aria-current=page])")) return
    const field = el?.closest("input, textarea, select, [contenteditable]")
    if (field && !(key === "Escape" && card.current?.contains(field))) return
    if (take(key)) e.preventDefault()
  })
  React.useEffect(() => {
    if (!enabled) return
    // Before the page's own keys: Esc closes the question first.
    const on = (e: KeyboardEvent) => onKey(e)
    window.addEventListener("keydown", on, true)
    return () => window.removeEventListener("keydown", on, true)
  }, [enabled])
}
