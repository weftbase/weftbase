import { Dialog } from "radix-ui"
import * as React from "react"

import { cn } from "@/lib/utils"

/** Drawer: a side of the workspace where there is no room for it beside
 * the middle. It holds the focus while it is open and gives it back. */
export function Drawer({
  side,
  label,
  open,
  onClose,
  onLost,
  children,
}: {
  side: "left" | "right"
  label: string
  open: boolean
  onClose: () => void
  /** It closed, and what had the focus before is gone, or nothing had. */
  onLost?: () => void
  children: React.ReactNode
}) {
  // What had the focus before: a row, a button of the page's head.
  const from = React.useRef<Element | null>(null)
  return (
    <Dialog.Root open={open} onOpenChange={(on) => !on && onClose()}>
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-50 bg-inverse/40" />
        <Dialog.Content
          aria-describedby={undefined}
          onOpenAutoFocus={(e) => {
            from.current = document.activeElement
            // The drawer itself: not its first button, which closes it.
            e.preventDefault()
            ;(e.currentTarget as HTMLElement).focus()
          }}
          onCloseAutoFocus={(e) => {
            const el = from.current
            e.preventDefault()
            if (
              el instanceof HTMLElement &&
              el.isConnected &&
              el !== document.body
            )
              el.focus()
            else onLost?.()
          }}
          className={cn(
            "fixed inset-y-0 z-50 flex w-[min(420px,calc(100%-32px))] flex-col bg-background shadow-card outline-none",
            side === "left" ? "left-0 border-r" : "right-0 border-l"
          )}
        >
          <Dialog.Title className="sr-only">{label}</Dialog.Title>
          {children}
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  )
}
