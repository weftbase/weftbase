import {
  CircleCheckIcon,
  CircleDashedIcon,
  CircleDotDashedIcon,
  CircleSlashIcon,
  CircleOffIcon,
  CircleQuestionMarkIcon,
  CircleStopIcon,
  CircleXIcon,
  HourglassIcon,
  LoaderIcon,
  UnplugIcon,
} from "lucide-react"
import type { LucideIcon } from "lucide-react"

import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from "@/components/ui/tooltip"
import { SESSION_LABEL, STATUS_HINT, STATUS_LABEL } from "@/lib/api/status"
import type { TurnStatus } from "@/lib/api/types"
import { cn } from "@/lib/utils"

// The states of a run, a turn and a session (lib/api/status.ts). Every state has an icon and
// a word as well as a colour; the dot alone is used only in table rows,
// where it carries a tooltip and a screen-reader label.

const STYLE: Record<
  TurnStatus,
  { icon: LucideIcon; dot: string; text: string; ground: string }
> = {
  queued: {
    icon: CircleDotDashedIcon,
    dot: "border border-neutral bg-neutral-muted",
    text: "text-neutral-foreground",
    ground: "bg-neutral-muted",
  },
  running: {
    icon: LoaderIcon,
    dot: "bg-lane-1 live-pulse",
    text: "text-foreground",
    ground: "bg-neutral-muted",
  },
  succeeded: {
    icon: CircleCheckIcon,
    dot: "bg-success",
    text: "text-success-foreground",
    ground: "bg-success-muted",
  },
  failed: {
    icon: CircleXIcon,
    dot: "bg-danger",
    text: "text-danger-foreground",
    ground: "bg-danger-muted",
  },
  waiting: {
    icon: HourglassIcon,
    dot: "bg-warning",
    text: "text-warning-foreground",
    ground: "bg-warning-muted",
  },
  cancelled: {
    icon: CircleSlashIcon,
    dot: "bg-neutral",
    text: "text-neutral-foreground",
    ground: "bg-neutral-muted",
  },
  interrupted: {
    icon: CircleDashedIcon,
    dot: "border border-neutral bg-transparent",
    text: "text-neutral-foreground",
    ground: "bg-neutral-muted",
  },
  ended: {
    icon: CircleStopIcon,
    dot: "bg-neutral",
    text: "text-neutral-foreground",
    ground: "bg-neutral-muted",
  },
  unknown: {
    icon: CircleQuestionMarkIcon,
    dot: "border border-neutral bg-transparent",
    text: "text-neutral-foreground",
    ground: "bg-neutral-muted",
  },
  dropped: {
    icon: CircleOffIcon,
    dot: "border border-neutral bg-transparent",
    text: "text-neutral-foreground",
    ground: "bg-neutral-muted",
  },
}

/** StatusDot: the 8px state mark alone, where there is no room for the
 * word (a command menu row, a strip of turns). In a table use Status. */
export function StatusDot({
  state,
  session = false,
  cause,
  className,
}: {
  state: TurnStatus
  /** Of a session or a turn of one, not of a run. */
  session?: boolean
  /** Why, when there is a cause: "max_steps", "by user". */
  cause?: string
  className?: string
}) {
  const label = (session ? SESSION_LABEL : STATUS_LABEL)[state]
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span
          role="img"
          aria-label={label}
          className={cn(
            "inline-block size-2 flex-none rounded-full",
            STYLE[state].dot,
            className
          )}
        />
      </TooltipTrigger>
      <TooltipContent side="right">
        {label}: {cause ?? STATUS_HINT[state]}
      </TooltipContent>
    </Tooltip>
  )
}

/** Status: dot and word, the status of a table row. The tooltip adds
 * the cause when there is one (an error kind, who cancelled, what the
 * run waits on), else what the status means. */
export function Status({
  state,
  cause,
  className,
}: {
  state: TurnStatus
  cause?: string
  className?: string
}) {
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span
          className={cn(
            "inline-flex max-w-full min-w-0 items-center gap-1.5 text-sm",
            className
          )}
        >
          <span
            aria-hidden
            className={cn(
              "inline-block size-2 flex-none rounded-full",
              STYLE[state].dot
            )}
          />
          <span className="truncate">{STATUS_LABEL[state]}</span>
        </span>
      </TooltipTrigger>
      <TooltipContent side="right" className="max-w-80">
        {cause ? `${STATUS_LABEL[state]}: ${cause}` : STATUS_HINT[state]}
      </TooltipContent>
    </Tooltip>
  )
}

/** StatusBadge: icon + word, for headers and detail rows. */
export function StatusBadge({
  state,
  session = false,
  className,
}: {
  state: TurnStatus
  /** Of a session or a turn of one, not of a run. */
  session?: boolean
  className?: string
}) {
  const s = STYLE[state]
  return (
    <span
      title={STATUS_HINT[state]}
      className={cn(
        "inline-flex h-5 flex-none items-center gap-1 rounded-sm px-1.5 text-xs font-medium",
        s.ground,
        s.text,
        className
      )}
    >
      <s.icon
        aria-hidden
        className={cn("size-3", state === "running" && "animate-spin")}
      />
      {(session ? SESSION_LABEL : STATUS_LABEL)[state]}
    </span>
  )
}

/** LivePill: whether what is shown moves as it happens. Nothing is said
 * where nothing goes on, but always that the connection is down. */
export function LivePill({
  state,
  going = true,
}: {
  state: "connecting" | "live" | "reconnecting"
  /** Something may still happen in what is shown. */
  going?: boolean
}) {
  if (state === "reconnecting")
    return (
      <span
        role="status"
        className="inline-flex h-5 flex-none items-center gap-1 rounded-sm bg-warning-muted px-1.5 text-xs font-medium text-warning-foreground"
        title="The server cannot be reached. What is shown may be old; it is read again once the connection is back."
      >
        <UnplugIcon aria-hidden className="size-3" />
        Not live: connecting again
      </span>
    )
  if (state !== "live" || !going) return null
  return (
    <span
      className="inline-flex h-5 items-center gap-1.5 rounded-sm border px-1.5 text-xs text-muted-foreground"
      title="Updates arrive as they happen."
    >
      <span
        aria-hidden
        className="size-1.5 live-pulse rounded-full bg-success"
      />
      Live
    </span>
  )
}
