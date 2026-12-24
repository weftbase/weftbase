import { Link } from "@tanstack/react-router"
import type { LinkProps } from "@tanstack/react-router"
import * as React from "react"

import { RelativeTime } from "@/components/console/relative-time"
import { Muted } from "@/components/console/run/fold"
import { actorText, useMe } from "@/lib/actor"
import type { AppWait, Approval } from "@/lib/api/types"
import { approvalState, argsSummary } from "@/lib/approval-view"
import { cn } from "@/lib/utils"

import { TimeLeft } from "./time-left"

/** One call of the queue: decided here, or in its app. */
export type QueueRow =
  | { key: string; here: true; approval: Approval }
  | { key: string; here: false; wait: AppWait; over?: boolean }

export const hereRow = (approval: Approval): QueueRow => ({
  key: approval.id,
  here: true,
  approval,
})
/** An app's call has no id of this server: its session and its own. */
export const appRow = (wait: AppWait): QueueRow => ({
  key: [
    wait.namespace ?? "",
    wait.session_id,
    wait.wait.wait_id ?? wait.wait.call_id,
  ].join("/"),
  here: false,
  wait,
})

/** Queue: the calls, each a link to its card. The shown one has the one
 * tab stop; the arrows move it (the page's keys). */
export function Queue({
  ref,
  rows,
  shown,
  linkOf,
  onOpen,
  children,
}: {
  ref: React.Ref<HTMLElement>
  rows: readonly QueueRow[]
  /** The key of the call whose card is shown. */
  shown: string | undefined
  linkOf: (key: string) => LinkProps
  /** A row was opened; `keyboard`: with Enter. */
  onOpen: (key: string, keyboard: boolean) => void
  /** Under the rows: "Load more". */
  children?: React.ReactNode
}) {
  const stop = rows.some((r) => r.key === shown) ? shown : rows.at(0)?.key
  const first = rows.findIndex((r) => !r.here)
  return (
    <nav ref={ref} aria-label="Approvals" className="flex flex-col">
      {rows.map((r, i) => (
        <React.Fragment key={r.key}>
          {i === first && (
            <h2 className="border-b bg-surface px-4 pt-3 pb-1.5 text-xs font-medium text-muted-foreground">
              Answered in their app
            </h2>
          )}
          <Link
            {...linkOf(r.key)}
            data-row
            tabIndex={r.key === stop ? 0 : -1}
            // The router says "page" too, over ours: only for this very row.
            activeOptions={{ exact: true, includeSearch: true }}
            aria-current={r.key === shown ? "page" : undefined}
            onClick={(e) => onOpen(r.key, e.detail === 0)}
            className={cn(
              "flex min-w-0 flex-col gap-0.5 border-b px-4 py-2.5 text-sm outline-none hover:bg-muted/60 focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring",
              r.key === shown && "bg-muted shadow-[inset_3px_0_0_var(--ring)]"
            )}
          >
            {r.here ? <Here approval={r.approval} /> : <InApp row={r} />}
          </Link>
        </React.Fragment>
      ))}
      {children}
    </nav>
  )
}

function Two({
  tool,
  args,
  right,
  below,
}: {
  tool: string
  args: string
  right: React.ReactNode
  below: React.ReactNode
}) {
  return (
    <>
      <span className="flex min-w-0 items-center gap-2">
        <span className="min-w-0 flex-1 truncate">
          <span className="font-mono text-xs font-semibold">{tool}</span> {args}
        </span>{" "}
        {right}
      </span>{" "}
      <span className="truncate text-xs text-muted-foreground">{below}</span>
    </>
  )
}

function Here({ approval: a }: { approval: Approval }) {
  const me = useMe()
  const waits = a.status === "pending"
  const who =
    a.status === "expired"
      ? undefined
      : actorText(a.actor && { ...a.actor, name: a.actor_name }, me)
  return (
    <Two
      tool={a.tool}
      args={argsSummary(a.args)}
      right={waits && <TimeLeft expires={a.expires_at} />}
      below={
        waits ? (
          <>
            {a.agent} asked <RelativeTime time={a.requested_at} sentence />
          </>
        ) : (
          <>
            <span className="font-medium text-foreground">
              {approvalState(a).label}
            </span>
            {who && ` by ${who}`}, <RelativeTime time={a.decided_at} sentence />
          </>
        )
      }
    />
  )
}

function InApp({ row }: { row: Extract<QueueRow, { here: false }> }) {
  const { agent, service, wait } = row.wait
  return (
    <Two
      tool={wait.tool ?? "a tool"}
      args=""
      right={
        row.over ? (
          <span className="flex-none text-xs font-medium">No longer waits</span>
        ) : (
          <TimeLeft expires={wait.expires_at} />
        )
      }
      below={`${agent}, in ${service ?? "its app"}`}
    />
  )
}

/** NoAppWaits: the calls of the apps' sessions could not be listed. */
export const NoAppWaits = ({ tenant }: { tenant: boolean }) => (
  <div className="px-4 py-3">
    <Muted>
      {tenant
        ? "Calls that wait in an app's own session are shown to the project's own sign-in only."
        : "Calls that wait in an app's own session could not be read."}
    </Muted>
  </div>
)
