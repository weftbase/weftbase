import * as React from "react"

import { DecideForm } from "@/components/console/approval/decide"
import { JsonView } from "@/components/console/json-view"
import { useNow } from "@/components/console/relative-time"
import { Muted } from "@/components/console/run/fold"
import { useMe } from "@/lib/actor"
import type { HeldCall } from "@/lib/api/types"

import { openWait } from "../model"

/** Decision: a call that waits: its exact arguments, how many people
 * must say yes, until when, and the answer, or who can give it. */
export function Decision({ waits }: { waits: HeldCall[] }) {
  const now = Math.max(useNow(), Date.now())
  const section = React.useRef<HTMLElement>(null)
  const wait = openWait({ waits }, now, useMe())
  if (!wait)
    return (
      <div className="border-b px-3 py-2.5">
        <Muted>It waits for a decision that is not recorded.</Muted>
      </div>
    )
  return (
    <section
      ref={section}
      aria-label="Waiting for a decision"
      className="flex flex-col gap-2 border-b border-warning/40 bg-warning-muted px-3 py-2.5"
    >
      <p className="text-sm font-medium">{wait.text}</p>
      {wait.calls.map((c) => (
        <div key={c.key} className="flex min-w-0 flex-col gap-2">
          <Muted>{[c.approvers, c.expires].filter(Boolean).join(" · ")}</Muted>
          {c.noArgs && <Muted>{c.noArgs}</Muted>}
          {c.decide ? (
            <DecideForm
              approval={c.decide}
              showArgs={!c.noArgs}
              // Its buttons go away: the focus stays in the inspector.
              onDecided={() =>
                section.current
                  ?.closest<HTMLElement>("[tabindex='-1']")
                  ?.focus()
              }
            />
          ) : (
            <>
              {!c.noArgs && (
                <JsonView value={c.call.args} depth={3} className="bg-card" />
              )}
              <p className="text-sm">
                It cannot be decided here. {c.elsewhere}
              </p>
            </>
          )}
        </div>
      ))}
    </section>
  )
}
