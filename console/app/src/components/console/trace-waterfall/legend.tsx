import { XIcon } from "lucide-react"
import * as React from "react"

import { SPAN_KINDS, SPAN_KIND_ORDER } from "@/lib/span-kind"
import type { Lane } from "@/lib/lanes"
import { cn } from "@/lib/utils"

import type { LegendKind, TraceModel } from "./model"

const SWATCH: Record<LegendKind, string> = {
  model: "h-2.5 bg-lane-1",
  tool: "h-2 bg-lane-1-dim",
  waiting: "h-2.5 span-hatch",
  handoff: "h-1.5 bg-lane-2",
  failed: "h-2.5 bg-span-failed",
  unknown: "h-2.5 span-unknown",
}

/** The legend, which is also the filter by kind, and the agents behind
 * the colours. */
export function Legend({
  model,
  kinds,
  onKinds,
}: {
  model: TraceModel
  kinds: ReadonlySet<LegendKind>
  onKinds: (k: ReadonlySet<LegendKind>) => void
}) {
  const { agents, unknown } = React.useMemo(() => {
    // Agents of one name share an entry; those past the sixth colour
    // have none to explain.
    const byName = new Map<string, Set<Lane>>()
    let some = false
    for (const n of model.nodes) {
      if (n.kind === "unknown") some = true
      if (n.base !== "agent" || n.lane.index === 0) continue
      const lanes = byName.get(n.label)
      if (lanes) lanes.add(n.lane)
      else byName.set(n.label, new Set([n.lane]))
    }
    return { agents: [...byName], unknown: some }
  }, [model.nodes])
  const shown = (SPAN_KIND_ORDER as readonly LegendKind[]).filter(
    (k) => k !== "unknown" || unknown
  )
  return (
    <div className="flex min-h-9 flex-none flex-wrap items-center gap-x-3 gap-y-0.5 border-t px-1.5 py-1 text-xs text-muted-foreground">
      <div
        role="group"
        aria-label="Show only"
        className="flex flex-wrap items-center gap-0.5"
      >
        {shown.map((k) => {
          const on = kinds.has(k)
          return (
            <button
              key={k}
              type="button"
              aria-pressed={on}
              title={
                on ? "Show every kind" : `Show only: ${SPAN_KINDS[k].label}`
              }
              onClick={() => onKinds(on ? new Set() : new Set([k]))}
              className={cn(
                "flex h-6 items-center gap-1.5 rounded-sm px-1.5 whitespace-nowrap outline-none hover:bg-muted hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring",
                on && "bg-muted text-foreground",
                kinds.size > 0 && !on && "opacity-50"
              )}
            >
              <span
                className={cn(
                  "flex w-4 items-center justify-center rounded-full",
                  SWATCH[k]
                )}
              >
                {k === "failed" && (
                  <XIcon
                    strokeWidth={3}
                    className="size-2 text-span-failed-foreground"
                  />
                )}
              </span>
              <span>{SPAN_KINDS[k].label}</span>
            </button>
          )
        })}
      </div>
      {agents.length > 1 && (
        <div className="flex min-w-0 flex-wrap items-center gap-x-3 px-1.5">
          <span aria-hidden className="text-subtle-foreground">
            Colour is the agent:
          </span>
          <ul aria-label="Colour is the agent" className="contents">
            {agents.map(([name, lanes]) => (
              <li key={name} className="flex min-w-0 items-center gap-1">
                {[...lanes].map((l) => (
                  <span
                    key={l.index}
                    className={cn("size-2 flex-none rounded-[2px]", l.solid)}
                  />
                ))}
                <span className="truncate">{name}</span>
              </li>
            ))}
          </ul>
        </div>
      )}
    </div>
  )
}
