import { Link } from "@tanstack/react-router"
import {
  ArrowRightIcon,
  ChevronRightIcon,
  CircleIcon,
  CornerDownRightIcon,
  GitForkIcon,
  HourglassIcon,
  KeyRoundIcon,
  MessageSquarePlusIcon,
  ShieldCheckIcon,
  ShrinkIcon,
  TagIcon,
} from "lucide-react"
import type { LucideIcon } from "lucide-react"
import * as React from "react"

import { DecideForm } from "@/components/console/approval/decide"
import { JsonView } from "@/components/console/json-view"
import type { SessionRef } from "@/lib/api/types"
import { sessionLink } from "@/lib/search"
import { cn } from "@/lib/utils"

import type { Marker, MarkerKind, OpenWait } from "./model"

const ICON: Record<MarkerKind, LucideIcon> = {
  wait: HourglassIcon,
  approval: ShieldCheckIcon,
  grant: KeyRoundIcon,
  message: MessageSquarePlusIcon,
  compaction: ShrinkIcon,
  fork: GitForkIcon,
  handoff: CornerDownRightIcon,
  label: TagIcon,
  other: CircleIcon,
}

/** MarkerLine: one thing that happened in the conversation besides the
 * messages, as one line. Click (or Enter) opens who / how / when under
 * it. */
export function MarkerLine({
  marker,
  namespace,
}: {
  marker: Marker
  /** The session's: another session a marker points to shares it. */
  namespace: string | undefined
}) {
  const [open, setOpen] = React.useState(false)
  const Icon = ICON[marker.kind]
  return (
    <div className="min-w-0">
      <button
        type="button"
        aria-expanded={open}
        onClick={() => setOpen(!open)}
        className="group/marker flex min-h-6 w-full min-w-0 items-center gap-1.5 rounded-sm py-0.5 pr-1 text-left text-xs text-muted-foreground outline-none hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring"
      >
        <Icon
          aria-hidden
          className={cn(
            "size-3.5 flex-none text-subtle-foreground",
            marker.tone === "warning" && "text-warning-foreground",
            marker.tone === "danger" && "text-danger-foreground"
          )}
        />
        <span className="min-w-0 truncate" title={marker.text}>
          {marker.text}
        </span>
        <ChevronRightIcon
          aria-hidden
          className={cn(
            "size-3 flex-none text-subtle-foreground opacity-0 transition-transform group-hover/marker:opacity-100 group-focus-visible/marker:opacity-100",
            open && "rotate-90 opacity-100"
          )}
        />
      </button>
      {open && <MarkerFacts marker={marker} namespace={namespace} />}
    </div>
  )
}

function MarkerFacts({
  marker,
  namespace,
}: {
  marker: Marker
  namespace: string | undefined
}) {
  return (
    <div className="mt-1 mb-1.5 ml-5 flex flex-col gap-2 rounded-input border bg-card p-2">
      <dl className="grid grid-cols-[max-content_minmax(0,1fr)] gap-x-3 gap-y-1 text-xs">
        {marker.facts.map((f, i) => (
          <React.Fragment key={i}>
            <dt className="text-muted-foreground">{f.label}</dt>
            <dd className={cn("min-w-0 break-words", f.mono && "font-mono")}>
              {f.value}
            </dd>
          </React.Fragment>
        ))}
        {marker.session && (
          <>
            <dt className="text-muted-foreground">Open</dt>
            <dd>
              <SessionLink
                session={{ session_id: marker.session, namespace }}
              />
            </dd>
          </>
        )}
      </dl>
      {marker.args?.map((a, i) => (
        <div key={i} className="flex flex-col gap-1">
          <span className="text-xs text-muted-foreground">
            Arguments of <span className="font-mono">{a.tool}</span>
          </span>
          <JsonView value={a.value} depth={2} />
        </div>
      ))}
    </div>
  )
}

export function SessionLink({
  session,
  turn,
}: {
  session: SessionRef
  /** Open at this turn (its key). */
  turn?: string
}) {
  return (
    <Link
      {...sessionLink(session, turn)}
      className="inline-flex max-w-full items-center gap-1 font-mono text-xs underline-offset-2 hover:underline"
    >
      <span className="truncate">{session.session_id}</span>
      <ArrowRightIcon aria-hidden className="size-3 flex-none" />
    </Link>
  )
}

/** OpenWaitBox: the turn waits for a decision now. The line, then each
 * waiting call: its exact arguments, how many must approve, when it
 * expires, and the decision, or who can take it. */
export function OpenWaitBox({
  wait,
  namespace,
}: {
  wait: OpenWait
  namespace: string | undefined
}) {
  return (
    <section
      aria-label="Waiting for a decision"
      className="flex min-w-0 flex-col gap-2 rounded-alert border border-warning/40 bg-warning-muted p-3"
    >
      <p className="flex items-center gap-1.5 text-xs">
        <HourglassIcon
          aria-hidden
          className="size-3.5 flex-none text-warning-foreground"
        />
        <span className="font-medium">{wait.text}</span>
      </p>
      {wait.calls.map((c) => (
        <div key={c.key} className="flex min-w-0 flex-col gap-1.5">
          <span className="text-xs text-muted-foreground">
            {c.call.session_id ? "A helper session wants" : "The agent wants"}{" "}
            to call{" "}
            <span className="font-mono font-medium text-foreground">
              {c.call.tool ?? "a tool that is not recorded"}
            </span>
            {c.noArgs ? `. ${c.noArgs}` : " with these arguments."}
          </span>
          {c.call.session_id && (
            <SessionLink
              session={{ session_id: c.call.session_id, namespace }}
            />
          )}
          <span className="text-xs text-muted-foreground">
            {[c.approvers, c.expires].filter(Boolean).join(" · ")}
          </span>
          {c.decide ? (
            <DecideForm approval={c.decide} showArgs={!c.noArgs} />
          ) : (
            <>
              {!c.noArgs && (
                <JsonView value={c.call.args} depth={3} className="bg-card" />
              )}
              <p className="text-xs text-muted-foreground">
                It cannot be decided here. {c.elsewhere}
              </p>
            </>
          )}
        </div>
      ))}
    </section>
  )
}
