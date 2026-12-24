import {
  BanIcon,
  BotIcon,
  CircleQuestionMarkIcon,
  CircleXIcon,
  HourglassIcon,
  LoaderIcon,
  WrenchIcon,
} from "lucide-react"
import type { LucideIcon } from "lucide-react"

import type { CallLine } from "@/lib/api/types"
import { cn } from "@/lib/utils"

const ICON: Record<CallLine["status"], [LucideIcon, string]> = {
  ok: [WrenchIcon, "text-subtle-foreground"],
  error: [CircleXIcon, "text-danger-foreground"],
  denied: [BanIcon, "text-danger-foreground"],
  waiting: [HourglassIcon, "text-warning-foreground"],
  running: [LoaderIcon, "animate-spin text-muted-foreground"],
  unknown: [CircleQuestionMarkIcon, "text-muted-foreground"],
}

/** CallIcon: what a call is (a tool, an agent it started), or, when it
 * did not simply work, its state. The words beside it say the same. */
export function CallIcon({
  call,
  className,
}: {
  call: Pick<CallLine, "status" | "child">
  className?: string
}) {
  const [Icon, tone] =
    call.status === "ok" && call.child
      ? ([BotIcon, "text-subtle-foreground"] as const)
      : ICON[call.status]
  return (
    <Icon aria-hidden className={cn("size-3.5 flex-none", tone, className)} />
  )
}
