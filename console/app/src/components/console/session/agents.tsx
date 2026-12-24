import * as React from "react"

import { useNow } from "@/components/console/relative-time"
import { StatusBadge } from "@/components/console/status"
import type { FamilyNode } from "@/lib/api/types"
import { serverNow } from "@/lib/clock"
import {
  cost,
  costNote,
  count,
  duration,
  isPart,
  knownCost,
  tokensOf,
} from "@/lib/format"
import type { CostLike } from "@/lib/format"
import { cn } from "@/lib/utils"

import { belowOf, pathTo } from "./family"
import { useRoving } from "@/components/console/roving"
import { reasonOf } from "./model"
import { placeId, useWorkspace } from "./workspace-context"

/** The deepest indent: a family can go down further than a phone is
 * wide. */
const DEEPEST = 6

/** Agents: the agents that worked together, each under the one that
 * asked it. One stop of the Tab key; Enter shows one in the inspector. */
export function Agents({
  nodes,
  more = false,
  current,
}: {
  nodes: readonly FamilyNode[]
  /** There are more than these. */
  more?: boolean
  /** The one the page is at. */
  current?: FamilyNode
}) {
  const { chosen, choose } = useWorkspace()
  const now = Math.max(useNow(), serverNow())
  const roving = useRoving<HTMLDivElement>("[role=treeitem]")
  const rows = React.useMemo(() => rowsOf(nodes), [nodes])
  const spans = React.useMemo(() => spansOf(nodes, now), [nodes, now])
  const picked = chosen.agent !== undefined || chosen.run !== undefined
  return (
    <div className="@container h-full overflow-auto">
      <p className="px-4 pt-3 pb-2 text-xs text-muted-foreground">
        {more ? "More than " : ""}
        {count(nodes.length)} agents, {total(nodes)}. Each has its own tokens
        and cost, without those under it.
      </p>
      <div {...roving} role="tree" aria-label="Agents" className="pb-6">
        {rows.map(({ node, level, failed, waiting }) => (
          <Row
            key={node.id}
            node={node}
            level={level}
            failed={failed}
            waiting={waiting}
            chosen={picked && node === current}
            span={spans.get(node.id)}
            now={now}
            onPick={choose}
          />
        ))}
      </div>
    </div>
  )
}

const plural = (n: number, one: string) =>
  `${count(n)} ${one}${n === 1 ? "" : "s"}`

const rowsOf = (nodes: readonly FamilyNode[]) =>
  nodes.map((node) => {
    const { failed, waiting } = belowOf(nodes, node)
    return {
      node,
      level: pathTo(nodes, node).length,
      failed: failed.length,
      waiting: waiting.length,
    }
  })

const usedBy = ({ usage }: FamilyNode) =>
  usage.input_tokens + usage.output_tokens

function total(nodes: readonly FamilyNode[]): string {
  const usd = nodes.reduce((n, x) => n + knownCost(x), 0)
  const all: CostLike = {
    cost_usd: usd,
    cost_known: nodes.every((n) => n.cost_known || usedBy(n) === 0),
    cost_badge: nodes.some(isPart) ? "unknown" : undefined,
    cost_partial: { usd },
  }
  const price = cost(all)
  return `${tokensOf(
    nodes.reduce((n, x) => n + usedBy(x), 0),
    all
  )} tokens, ${price === "unknown" ? "cost unknown" : price}`
}

/** Where a bar begins and how long it is, in hundredths of its scale. */
interface Span {
  from: number
  width: number
}

/** spansOf: when each agent worked, drawn over the time all the agents
 * one turn started took. The first agent has none: its turns may be days
 * apart. */
function spansOf(nodes: readonly FamilyNode[], now: number) {
  const end = (n: FamilyNode) => (n.finished ? Date.parse(n.finished) : now)
  const groups = new Map<string, FamilyNode[]>()
  for (const n of nodes) {
    const [, first] = pathTo(nodes, n)
    if (!first) continue
    const key = first.from?.turn_key ?? ""
    const group = groups.get(key)
    if (group) group.push(n)
    else groups.set(key, [n])
  }
  const out = new Map<string, Span>()
  for (const group of groups.values()) {
    const from = Math.min(...group.map((n) => Date.parse(n.started)))
    const all = Math.max(1, Math.max(...group.map(end)) - from)
    for (const n of group)
      out.set(n.id, {
        from: ((Date.parse(n.started) - from) / all) * 100,
        width: ((end(n) - Date.parse(n.started)) / all) * 100,
      })
  }
  return out
}

const BAR: Partial<Record<FamilyNode["status"], string>> = {
  failed: "bg-danger",
  waiting: "bg-warning",
}

function Row({
  node: n,
  level,
  failed,
  waiting,
  chosen,
  span,
  now,
  onPick,
}: {
  node: FamilyNode
  level: number
  /** How many under it failed, and wait. */
  failed: number
  waiting: number
  chosen: boolean
  span?: Span
  now: number
  onPick: (at: { agent: string }) => void
}) {
  const ref = React.useRef<HTMLDivElement>(null)
  React.useEffect(() => {
    if (chosen) ref.current?.scrollIntoView?.({ block: "nearest" })
  }, [chosen])
  const first = level === 1
  const pick = () => onPick({ agent: n.id })
  return (
    <div
      ref={ref}
      role="treeitem"
      aria-level={level}
      aria-selected={chosen}
      tabIndex={-1}
      data-place={placeId({ agent: n.id })}
      onClick={pick}
      onKeyDown={(e) => {
        if (e.key !== "Enter" && e.key !== " ") return
        e.preventDefault()
        pick()
      }}
      className={cn(
        "cursor-default border-t py-2 pr-4 outline-none [contain-intrinsic-size:auto_84px] [content-visibility:auto] hover:bg-muted/60 focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring",
        chosen && "bg-muted shadow-[inset_2px_0_0_var(--ring)]"
      )}
      style={{ paddingLeft: 16 + (Math.min(level, DEEPEST) - 1) * 18 }}
    >
      <div
        className={cn("flex min-w-0 flex-col gap-1", !first && "border-l pl-3")}
      >
        <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1">
          <span className="min-w-0 truncate text-sm font-semibold">
            {n.agent}
          </span>
          <StatusBadge state={n.status} session={n.kind === "session"} />
          {failed > 0 && (
            <span className="text-xs font-medium text-danger-foreground">
              {plural(failed, "agent")} below failed
            </span>
          )}
          {waiting > 0 && (
            <span className="text-xs font-medium text-warning-foreground">
              {plural(waiting, "agent")} below{" "}
              {waiting === 1 ? "waits" : "wait"}
            </span>
          )}
          <span className="ml-auto flex flex-wrap gap-x-3 font-mono text-xs text-muted-foreground tabular-nums">
            {!first && (
              <span>
                {duration(
                  (n.finished ? Date.parse(n.finished) : now) -
                    Date.parse(n.started)
                )}
              </span>
            )}
            <span>{tokensOf(usedBy(n), n)} tokens</span>
            {usedBy(n) > 0 && (
              <span title={costNote(n)}>
                {cost(n) === "unknown" ? "cost unknown" : cost(n)}
              </span>
            )}
            {n.issues > 0 && <span>{plural(n.issues, "issue")}</span>}
          </span>
        </div>
        <Said label="Asked" text={n.asked} missing="not recorded" />
        {!first && (
          <Said
            label={n.status === "failed" ? "Gave back" : "Answered"}
            text={
              n.status === "failed"
                ? (reasonOf(n.answered) ?? null)
                : n.answered
            }
            missing={n.finished ? "no answer is recorded" : "nothing yet"}
            bad={n.status === "failed"}
          />
        )}
        {span && (
          <span
            aria-hidden
            className="relative mt-0.5 h-1 overflow-hidden rounded-full bg-muted"
          >
            <span
              className={cn(
                "absolute inset-y-0 min-w-[3px] rounded-full",
                BAR[n.status] ?? "bg-lane-1"
              )}
              style={{
                left: `min(${span.from}%, 100% - 3px)`,
                width: `${span.width}%`,
              }}
            />
          </span>
        )}
      </div>
    </div>
  )
}

const Said = ({
  label,
  text,
  missing,
  bad = false,
}: {
  label: string
  text: string | null
  missing: string
  bad?: boolean
}) => (
  <p className="line-clamp-2 text-xs break-words">
    <span className="text-muted-foreground">{label}: </span>
    <span className={cn(bad && "text-danger-foreground")}>
      {text || missing}
    </span>
  </p>
)
