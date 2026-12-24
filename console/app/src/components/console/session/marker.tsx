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

import { JsonView } from "@/components/console/json-view"
import { Button } from "@/components/ui/button"
import type { SessionRef } from "@/lib/api/types"
import { usePref } from "@/lib/prefs"
import { sessionLink } from "@/lib/search"
import type { Selection } from "@/lib/search"
import { cn } from "@/lib/utils"

import type { Marker, MarkerKind } from "./model"
import type { StepPlace } from "./version"
import { useWorkspace } from "./workspace-context"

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
  sides,
}: {
  marker: Marker
  /** The session's: another session a marker points to shares it. */
  namespace: string | undefined
  /** The steps before and after it. */
  sides?: Sides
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
      {open && (
        <MarkerFacts marker={marker} namespace={namespace} sides={sides} />
      )}
    </div>
  )
}

interface Sides {
  before?: StepPlace
  after?: StepPlace
}

function MarkerFacts({
  marker,
  namespace,
  sides,
}: {
  marker: Marker
  namespace: string | undefined
  sides?: Sides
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
      {marker.kind === "compaction" && (
        <div className="flex flex-wrap gap-2">
          {sides?.before && <Saw side="before" step={sides.before} />}
          {sides?.after && <Saw side="after" step={sides.after} />}
        </div>
      )}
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

/** Saw goes to what the model was given at a step. */
function Saw({ side, step }: { side: "before" | "after"; step: StepPlace }) {
  const { choose } = useWorkspace()
  const [, setSaw] = usePref("wb.fold.inspect.saw", "0")
  return (
    <Button
      size="sm"
      variant="secondary"
      onClick={() => {
        setSaw("1")
        choose(step.at)
      }}
    >
      What the model saw {side}: step {step.label}
    </Button>
  )
}

export function SessionLink({
  session,
  at,
}: {
  session: SessionRef
  /** What is chosen in it. */
  at?: Selection
}) {
  return (
    <Link
      {...sessionLink(session, at)}
      className="inline-flex min-h-6 max-w-full items-center gap-1 rounded-sm font-mono text-xs underline-offset-2 outline-none hover:underline focus-visible:outline-2 focus-visible:outline-ring"
    >
      <span className="truncate">{session.session_id}</span>
      <ArrowRightIcon aria-hidden className="size-3 flex-none" />
    </Link>
  )
}
