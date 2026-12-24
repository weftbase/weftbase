import * as React from "react"

/** useRoving: a list or a tree that is one stop of the Tab key. The key
 * comes to the box, which hands the focus to a row: the last one that
 * had it, else the chosen one, else the first. ↑↓ or j k move, Home and
 * End go to the ends. `more` has the first say in every other key. */
export function useRoving<T extends HTMLElement>(
  rows: string,
  more?: (
    e: React.KeyboardEvent,
    row: HTMLElement,
    all: readonly HTMLElement[]
  ) => void
) {
  const ref = React.useRef<T>(null)
  const last = React.useRef<HTMLElement>(null)
  const [within, setWithin] = React.useState(false)
  const onKeyDown = (e: React.KeyboardEvent) => {
    if (e.metaKey || e.ctrlKey || e.altKey) return
    const all = Array.from(
      ref.current?.querySelectorAll<HTMLElement>(rows) ?? []
    )
    const i = all.indexOf(document.activeElement as HTMLElement)
    if (i < 0) return
    const to =
      e.key === "ArrowDown" || e.key === "j"
        ? i + 1
        : e.key === "ArrowUp" || e.key === "k"
          ? i - 1
          : e.key === "Home"
            ? 0
            : e.key === "End"
              ? all.length - 1
              : undefined
    if (to === undefined) {
      more?.(e, all[i], all)
      return
    }
    e.preventDefault()
    all[Math.min(all.length - 1, Math.max(0, to))].focus()
  }
  return {
    ref,
    tabIndex: within ? -1 : 0,
    onKeyDown,
    onFocus: (e: React.FocusEvent<T>) => {
      setWithin(true)
      const box = e.currentTarget
      if (e.target !== box) {
        last.current = e.target.closest<HTMLElement>(rows) ?? last.current
        return
      }
      const row = last.current?.isConnected
        ? last.current
        : (box.querySelector<HTMLElement>(`${rows}[aria-selected=true]`) ??
          box.querySelector<HTMLElement>(rows))
      row?.focus()
    },
    onBlur: (e: React.FocusEvent<T>) => {
      if (!e.currentTarget.contains(e.relatedTarget)) setWithin(false)
    },
  }
}
