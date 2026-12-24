import { ChevronRightIcon } from "lucide-react"
import * as React from "react"

import { Button } from "@/components/ui/button"
import type { Issue } from "@/lib/api/types"
import { count } from "@/lib/format"
import { cn } from "@/lib/utils"

import type { Problem } from "./walk"
import { placeId, stepLabel, useWorkspace } from "./workspace-context"

/** What went wrong, as far as it is read. */
export interface Issues {
  /** undefined: not read yet. */
  total?: number
  list: readonly Issue[]
  /** Read the next page; absent when all are read. */
  more?: () => void
  failed: boolean
}

/** What is known of the agents below. */
export type FamilyRead = "reading" | "failed" | "read"

/** A short list is open from the start: it is what most people open a
 * failed session for. */
const OPEN_UP_TO = 5

/** IssueList: what went wrong, each a way to the step it went wrong in. */
export function IssueList({
  issues,
  problems,
  below,
  positionOf,
}: {
  issues: Issues
  /** The issues that are read, and what no issue says. */
  problems: readonly Problem[]
  below: FamilyRead
  /** A turn's place in the session. */
  positionOf: (turnKey?: string) => number | undefined
}) {
  const { list, more, failed } = issues
  const total = (issues.total ?? 0) + problems.length - list.length
  const { chosen, choose } = useWorkspace()
  const [toggled, setToggled] = React.useState<boolean>()
  const open = toggled ?? total <= OPEN_UP_TO
  if (total === 0)
    return (
      <p className="flex min-h-9 flex-none items-center px-3 text-xs text-muted-foreground">
        {failed
          ? "The issues could not be read."
          : issues.total === undefined || below === "reading"
            ? ""
            : below === "failed"
              ? "No issues of its own; the agents below it could not be read."
              : "No issues"}
      </p>
    )
  return (
    <section
      aria-label="Issues"
      className="flex max-h-[40%] flex-none flex-col"
    >
      <button
        type="button"
        aria-expanded={open}
        onClick={() => setToggled(!open)}
        className="flex h-9 flex-none items-center gap-1.5 px-2.5 text-left text-sm font-medium outline-none hover:bg-muted/60 focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring"
      >
        <ChevronRightIcon
          aria-hidden
          className={cn(
            "size-3.5 flex-none text-subtle-foreground transition-transform",
            open && "rotate-90"
          )}
        />
        {count(total)} {total === 1 ? "issue" : "issues"}
      </button>
      {open && (
        <ul className="min-h-0 overflow-auto pb-1">
          {problems.map(({ at, title, text }, n) => {
            const mine = placeId(chosen) === placeId(at)
            return (
              <li key={n}>
                <button
                  type="button"
                  aria-pressed={mine}
                  onClick={() => choose(at)}
                  className={cn(
                    "flex w-full min-w-0 flex-col px-3 py-1 text-left text-xs outline-none hover:bg-muted/60 focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring",
                    mine && "bg-muted shadow-[inset_2px_0_0_var(--ring)]"
                  )}
                >
                  <span className="flex min-w-0 gap-2">
                    <span className="min-w-0 flex-1 truncate font-medium">
                      {title}
                    </span>
                    {at.step !== undefined && (
                      <span className="flex-none font-mono text-subtle-foreground">
                        {stepLabel(positionOf(at.turn), at.step)}
                      </span>
                    )}
                  </span>
                  {text && (
                    <span
                      className="truncate text-muted-foreground"
                      title={text}
                    >
                      {text}
                    </span>
                  )}
                </button>
              </li>
            )
          })}
          {more && (
            <li className="px-3 py-1">
              <Button size="sm" variant="secondary" onClick={more}>
                Show more
              </Button>
            </li>
          )}
        </ul>
      )}
    </section>
  )
}
