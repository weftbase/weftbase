import { useQuery } from "@tanstack/react-query"
import {
  ChevronRightIcon,
  GitCommitHorizontalIcon,
  MinusIcon,
  PlusIcon,
} from "lucide-react"
import * as React from "react"

import { Muted } from "@/components/console/run/fold"
import { promptOf, stepQuery } from "@/lib/api/steps"
import type { StepsOf } from "@/lib/api/steps"
import type { StepLine } from "@/lib/api/types"
import { lineDiff } from "@/lib/line-diff"
import type { Selection } from "@/lib/search"
import { cn } from "@/lib/utils"

/** A step, and what the page calls it. */
export interface StepPlace {
  at: Selection
  label: string
}

/** One whose line is read. */
export interface PlacedStep extends StepPlace {
  of: StepsOf
  line: StepLine
}

/** changed: what to say when another version of the agent took the step
 * after; undefined when it was the same one, or no record tells. */
function changed(a: StepLine, b: StepLine): string | undefined {
  const [was, is] = [a.agent_version, b.agent_version]
  if (was && is)
    return was.id === is.id
      ? undefined
      : `Version ${is.number} took over from version ${was.number}`
  return a.manifest_hash &&
    b.manifest_hash &&
    a.manifest_hash !== b.manifest_hash
    ? "The agent's configuration changed here"
    : undefined
}

/** VersionLine: said between two steps when another version of the agent
 * took over; it opens to what changed in the prompt. */
export function VersionLine({
  before,
  after,
  className,
}: {
  before?: PlacedStep
  after: PlacedStep
  className?: string
}) {
  const [open, setOpen] = React.useState(false)
  const text = before && changed(before.line, after.line)
  if (!text) return null
  return (
    <div className={cn("min-w-0", className)}>
      <button
        type="button"
        aria-expanded={open}
        onClick={() => setOpen(!open)}
        className="flex min-h-6 max-w-full items-center gap-1.5 rounded-sm py-0.5 pr-1 text-left text-xs text-muted-foreground outline-none hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring"
      >
        <GitCommitHorizontalIcon
          aria-hidden
          className="size-3.5 flex-none text-subtle-foreground"
        />
        <span className="min-w-0">{text}</span>
        <ChevronRightIcon
          aria-hidden
          className={cn(
            "size-3 flex-none text-subtle-foreground transition-transform",
            open && "rotate-90"
          )}
        />
      </button>
      {open && <PromptDiff before={before} after={after} />}
    </div>
  )
}

function PromptDiff({ before, after }: Record<"before" | "after", PlacedStep>) {
  const a = useQuery(stepQuery(before.of, before.line.step))
  const b = useQuery(stepQuery(after.of, after.line.step))
  const [was, is] = [promptOf(a.data), promptOf(b.data)]
  const lines = React.useMemo(
    () =>
      was === undefined || is === undefined ? undefined : lineDiff(was, is),
    [was, is]
  )
  if (a.isLoading || b.isLoading) return <Muted>Loading…</Muted>
  if (!lines)
    return (
      <Muted>
        {was === undefined && is === undefined
          ? "Neither prompt is recorded."
          : `The prompt ${was === undefined ? "before" : "after"} it is not recorded.`}
      </Muted>
    )
  if (!lines.some((l) => l.change))
    return <Muted>The prompt is the same: something else changed.</Muted>
  return (
    <ul
      aria-label="What changed in the prompt"
      className="mt-1 mb-1.5 ml-5 max-h-80 overflow-auto rounded-input border bg-surface py-1 font-mono text-xs leading-[18px]"
    >
      {lines.map((l, i) => {
        const Icon = l.change === "added" ? PlusIcon : MinusIcon
        return (
          <li
            key={i}
            className={cn(
              "flex gap-1.5 px-2",
              l.change === "added" && "bg-success-muted",
              l.change === "removed" && "bg-danger-muted"
            )}
          >
            <span className="flex w-3 flex-none items-center">
              {l.change && <Icon aria-hidden className="size-3" />}
            </span>
            {l.change && (
              <span className="sr-only">
                {l.change === "added" ? "Added: " : "Removed: "}
              </span>
            )}
            <span className="min-w-0 break-words whitespace-pre-wrap">
              {l.text}
            </span>
          </li>
        )
      })}
    </ul>
  )
}
