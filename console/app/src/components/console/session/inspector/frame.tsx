import { XIcon } from "lucide-react"
import * as React from "react"

import { Button } from "@/components/ui/button"

import { placeId, useWorkspace } from "../workspace-context"

/** Frame: the head of the inspector, and its one scroll. */
export function Frame({
  icon,
  title,
  mono = false,
  hint,
  state,
  children,
}: {
  icon?: React.ReactNode
  title: string
  /** The title is a name from the app's code. */
  mono?: boolean
  hint?: string
  state?: React.ReactNode
  children: React.ReactNode
}) {
  const { chosen, choose } = useWorkspace()
  const nothing = placeId(chosen) === placeId({})
  return (
    <section
      aria-label={[nothing ? "" : "Chosen:", title, hint]
        .filter(Boolean)
        .join(" ")}
      className="flex h-full min-h-0 flex-col bg-background"
    >
      <div className="flex min-h-9 flex-none items-center gap-2 border-b pr-1.5 pl-3">
        {icon}
        <h2
          className={
            mono
              ? "min-w-0 truncate font-mono text-xs font-semibold"
              : "min-w-0 truncate text-sm font-semibold"
          }
        >
          {title}
        </h2>
        {hint && (
          <span className="flex-none font-mono text-xs text-subtle-foreground">
            {hint}
          </span>
        )}
        <div className="ml-auto flex flex-none items-center gap-1">
          {state}
          {!nothing && (
            <Button
              size="icon-sm"
              variant="ghost"
              aria-label="Close"
              title="Close (Esc)"
              onClick={() => choose(undefined)}
            >
              <XIcon />
            </Button>
          )}
        </div>
      </div>
      <div className="min-h-0 flex-1 overflow-y-auto">{children}</div>
    </section>
  )
}
