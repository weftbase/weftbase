import * as React from "react"

import { bytes } from "@/lib/format"
import { cn } from "@/lib/utils"

const CLAMP_CHARS = 1600
const CLAMP_LINES = 24

/** LongText: a message as written. A very long one starts clamped. */
export function LongText({
  text,
  className,
}: {
  text: string
  className?: string
}) {
  const long =
    text.length > CLAMP_CHARS || text.split("\n").length > CLAMP_LINES
  const [all, setAll] = React.useState(false)
  return (
    <div className={cn("min-w-0", className)}>
      <p
        className={cn(
          "text-sm leading-5 break-words whitespace-pre-wrap",
          long && !all && "max-h-60 overflow-hidden"
        )}
      >
        {text}
      </p>
      {long && (
        <button
          type="button"
          aria-expanded={all}
          onClick={() => setAll(!all)}
          className="mt-1 rounded-sm text-xs text-muted-foreground underline-offset-2 outline-none hover:text-foreground hover:underline focus-visible:outline-2 focus-visible:outline-ring"
        >
          {all ? "Show less" : `Show all (${bytes(text.length)})`}
        </button>
      )}
    </div>
  )
}
