import { CornerLeftUpIcon } from "lucide-react"

import { Button } from "@/components/ui/button"
import { Kbd } from "@/components/ui/kbd"
import type { FamilyNode } from "@/lib/api/types"

import { placeOf } from "./family"
import { useWorkspace } from "./workspace-context"

/** Path: which agent the page is at, from the one the user spoke to
 * down, and the way back to the user's message. */
export function Path({
  nodes,
  path,
  onMessage,
}: {
  nodes: readonly FamilyNode[]
  /** The agents down to the one the page is at. */
  path: readonly FamilyNode[]
  onMessage: () => void
}) {
  const { visit } = useWorkspace()
  return (
    <nav
      aria-label="Where you are"
      className="flex flex-none flex-wrap items-center gap-x-2 gap-y-1 border-b bg-surface px-3 py-1 text-xs"
    >
      <Button size="sm" variant="secondary" onClick={onMessage}>
        <CornerLeftUpIcon />
        To the user&apos;s message <Kbd size="sm">u</Kbd>
      </Button>
      <ol className="flex min-w-0 flex-wrap items-center">
        {path.map((n, i) => (
          <li key={n.id} className="flex min-w-0 items-center">
            {i > 0 && (
              <span aria-hidden className="px-1 text-subtle-foreground">
                ›
              </span>
            )}
            {i === path.length - 1 ? (
              <span aria-current="true" className="font-medium">
                {n.agent}
              </span>
            ) : (
              <button
                type="button"
                onClick={() => visit(placeOf(nodes, n), "detail")}
                className="min-h-6 rounded-sm px-0.5 text-muted-foreground underline-offset-2 outline-none hover:text-foreground hover:underline focus-visible:outline-2 focus-visible:outline-ring"
              >
                {n.agent}
              </button>
            )}
          </li>
        ))}
      </ol>
    </nav>
  )
}
