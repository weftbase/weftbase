import { useInfiniteQuery, useQuery } from "@tanstack/react-query"
import { createFileRoute } from "@tanstack/react-router"
import { ArrowLeftIcon, CircleCheckIcon, XIcon } from "lucide-react"
import * as React from "react"

import { AppCard } from "@/components/console/approval/app-card"
import { DecisionCard } from "@/components/console/approval/card"
import {
  NoAppWaits,
  Queue,
  appRow,
  hereRow,
} from "@/components/console/approval/queue"
import type { QueueRow } from "@/components/console/approval/queue"
import { DetailBoundary } from "@/components/console/detail-boundary"
import {
  EmptyState,
  ErrorState,
  LoadingRows,
} from "@/components/console/empty-state"
import { FilterBar, FilterSelect } from "@/components/console/filter-bar"
import { Page, PageHeader } from "@/components/console/page-header"
import { Segmented } from "@/components/console/segmented"
import { useWidth } from "@/components/console/use-width"
import { Button } from "@/components/ui/button"
import { q } from "@/lib/api/queries"
import { approvalState } from "@/lib/approval-view"
import { count } from "@/lib/format"
import {
  APPROVAL_STATUSES,
  useSetSearch,
  validateApprovals,
} from "@/lib/search"
import type { ApprovalsSearch } from "@/lib/search"

// Approvals: the calls that wait for a decision, what expires first at
// the top, and beside them the card of the one that is shown. The calls
// that were decided are the other view.
export const Route = createFileRoute("/approvals/")({
  validateSearch: validateApprovals,
  head: () => ({ meta: [{ title: "Approvals · weftbase" }] }),
  component: ApprovalsPage,
})

/** Narrower than this, the page is the queue or the card. */
const BOTH_FROM = 720

const OUTCOMES = APPROVAL_STATUSES.filter((s) => s !== "decided")

function ApprovalsPage() {
  const search = Route.useSearch()
  const set = useSetSearch<ApprovalsSearch>(Route.fullPath)
  const { id, agent, tool, run } = search
  const waiting = search.status === undefined
  // Another view or filter is another list: its first call is shown.
  const filter = (f: Omit<ApprovalsSearch, "id">) =>
    set({ ...f, id: undefined })

  const list = useInfiniteQuery(
    q.approvalsList({ status: search.status ?? "pending", agent, tool, run })
  )
  const project = useQuery(q.meta()).data?.principal.all_tenants
  const apps = useQuery({
    ...q.appWaits({ agent, tool }),
    enabled: waiting && !run && project === true,
  })
  const head = list.data?.pages.at(0)
  const more = apps.data?.app_waits_more === true
  const listed = React.useMemo(() => {
    const seen = new Set<string>()
    return [
      // A call may have moved between two pages meanwhile.
      ...(list.data?.pages ?? [])
        .flatMap((p) => p.approvals.map(hereRow))
        .filter((r) => !seen.has(r.key) && seen.add(r.key)),
      ...(waiting ? (apps.data?.app_waits ?? []).map(appRow) : []),
    ]
  }, [list.data, apps.data, waiting])
  const rows = useKept(listed, id)
  const shown = rows.find((r) => r.key === id)
  const settled = !!head && (apps.fetchStatus === "idle" || !!apps.data)

  // ── What is shown, and the focus ────────────────────────────────────
  const root = React.useRef<HTMLDivElement>(null)
  const queue = React.useRef<HTMLElement>(null)
  const width = useWidth(root)
  const both = width === undefined || width >= BOTH_FROM
  /** The card that is to take the focus. */
  const [toCard, setToCard] = React.useState<string>()
  /** The row that is to take it, once the queue is there again. */
  const back = React.useRef<string>(undefined)

  // On a page with room for both, the first call is shown at once. It is
  // then in the address, and stays when the list moves.
  const first = rows.at(0)?.key
  const pick = React.useEffectEvent(() => set({ id: first }))
  const empty = both && width !== undefined && settled && !id && !!first
  React.useEffect(() => {
    if (empty) pick()
  }, [empty])

  const rowOf = (key: string | undefined) =>
    Array.from(
      queue.current?.querySelectorAll<HTMLElement>("[data-row]") ?? []
    ).at(rows.findIndex((r) => r.key === key))
  React.useEffect(() => {
    if (id || back.current === undefined) return
    rowOf(back.current)?.focus()
    back.current = undefined
  })
  const close = () => {
    if (both) rowOf(id)?.focus()
    else {
      back.current = id
      set({ id: undefined })
    }
  }

  const move = (to: number) => {
    const next = rows[Math.min(rows.length - 1, Math.max(0, to))]
    setToCard(undefined)
    rowOf(next.key)?.focus()
    if (both && next.key !== id) set({ id: next.key })
  }
  const onKey = React.useEffectEvent((e: KeyboardEvent) => {
    if (e.defaultPrevented || e.metaKey || e.ctrlKey || e.altKey) return
    if (document.querySelector("[role=dialog], [role=menu], [role=listbox]"))
      return
    const el = document.activeElement
    if (e.key === "Escape") {
      if (!id || el?.closest("input, textarea, select")) return
      close()
    } else {
      const inQueue = queue.current?.contains(el)
      // Nothing on the page has the focus: the keys are the queue's.
      const free = el === document.body || el?.id === "main"
      if ((!inQueue && !free) || rows.length === 0) return
      const focused = el?.closest("[data-row]")
      const at = focused
        ? rows.findIndex((r) => rowOf(r.key) === focused)
        : rows.findIndex((r) => r.key === id)
      if (e.key === "ArrowDown" || e.key === "j") move(at + 1)
      else if (e.key === "ArrowUp" || e.key === "k") move(at - 1)
      else if (focused && e.key === "Home") move(0)
      else if (focused && e.key === "End") move(rows.length - 1)
      else return
    }
    e.preventDefault()
  })
  React.useEffect(() => {
    const on = (e: KeyboardEvent) => onKey(e)
    window.addEventListener("keydown", on)
    return () => window.removeEventListener("keydown", on)
  }, [])

  // The next call that waits here: the one after this in the queue, and
  // after the last the first.
  const at = rows.findIndex((r) => r.key === id)
  const next = [...rows.slice(at + 1), ...rows.slice(0, Math.max(0, at))].find(
    (r) => r.here && r.approval.status === "pending"
  )?.key
  const show = (key: string) => {
    setToCard(key)
    set({ id: key })
  }

  const here = head?.pending
  const inApps = apps.data?.app_waits?.length
  const filtered = Boolean(agent || tool || run)
  const total = head?.total ?? 0

  return (
    <Page
      flush
      header={
        <PageHeader
          title="Approvals"
          status={
            <Segmented
              label="Show"
              options={[
                {
                  label: "Waiting",
                  active: waiting,
                  count: here,
                  link: view(search, undefined),
                },
                {
                  label: "Decided",
                  active: !waiting,
                  link: view(search, "decided"),
                },
              ]}
            />
          }
          meta={
            waiting &&
            !!inApps && (
              <span className="truncate">
                {count(inApps)}
                {more ? " or more" : ""} in{" "}
                {inApps === 1 ? "its app" : "their apps"}
              </span>
            )
          }
        />
      }
      bar={
        <Filters search={search} onChange={filter}>
          {head && filtered && (
            <span className="font-mono tabular-nums">
              {count(total)} {total === 1 ? "call" : "calls"}
            </span>
          )}
        </Filters>
      }
    >
      <div ref={root} className="flex h-full min-h-0">
        {(both || !id) && (
          <div
            className={
              both
                ? "w-[clamp(240px,34%,340px)] flex-none overflow-y-auto border-r"
                : "min-w-0 flex-1 overflow-y-auto"
            }
          >
            {list.error && !head ? (
              <ErrorState
                error={list.error}
                what="Approvals"
                onRetry={() => void list.refetch()}
              />
            ) : !settled ? (
              <LoadingRows />
            ) : (
              <>
                {rows.length === 0 && (
                  <Nothing
                    filtered={filtered}
                    waiting={waiting}
                    onClear={() =>
                      filter({
                        agent: undefined,
                        tool: undefined,
                        run: undefined,
                      })
                    }
                  />
                )}
                <Queue
                  ref={queue}
                  rows={rows}
                  shown={id}
                  linkOf={(key) => ({
                    to: "/approvals",
                    search: { ...search, id: key },
                    // Back leads from the card to the queue where the page
                    // is one or the other.
                    replace: both,
                  })}
                  onOpen={(key, keyboard) =>
                    setToCard(keyboard || !both ? key : undefined)
                  }
                >
                  <LoadMore
                    key={JSON.stringify({ ...search, id: undefined })}
                    more={list.hasNextPage}
                    busy={list.isFetchingNextPage}
                    onMore={() => void list.fetchNextPage()}
                  />
                </Queue>
                {waiting && !run && (project === false || apps.error) && (
                  <NoAppWaits tenant={project === false} />
                )}
                {more && (
                  <p className="px-4 py-2 text-xs text-muted-foreground">
                    More calls wait in their apps than are listed here.
                  </p>
                )}
              </>
            )}
          </div>
        )}
        {id && (
          <div className="min-w-0 flex-1 overflow-y-auto">
            {!both && (
              <Button
                size="sm"
                variant="ghost"
                className="mx-2 mt-2"
                onClick={close}
              >
                <ArrowLeftIcon />
                All approvals
              </Button>
            )}
            <DetailBoundary key={id}>
              {isApp(id) ? (
                settled && (
                  <AppCard
                    wait={
                      shown?.here === false && !shown.over
                        ? shown.wait
                        : undefined
                    }
                    focus={toCard === id}
                  />
                )
              ) : (
                <DecisionCard
                  id={id}
                  known={shown?.here ? shown.approval : undefined}
                  variant="page"
                  focus={toCard === id}
                  onNext={
                    waiting ? (next ? () => show(next) : null) : undefined
                  }
                />
              )}
            </DetailBoundary>
          </div>
        )}
      </div>
    </Page>
  )
}

/** The key of a call in an app has its session in it (appRow). */
const isApp = (key: string) => key.includes("/")

const view = (search: ApprovalsSearch, status: "decided" | undefined) =>
  ({
    to: "/approvals",
    search: { ...search, status, id: undefined },
  }) as const

/** useKept: the rows, and among them the shown one: it keeps its place
 * when a live update takes it off the list. */
function useKept(listed: QueueRow[], id: string | undefined): QueueRow[] {
  const kept = React.useRef<{ row: QueueRow; at: number }>(undefined)
  // What the shown one is now: its card reads it.
  const now = useQuery({ ...q.approval(id ?? ""), enabled: false }).data
  const at = listed.findIndex((r) => r.key === id)
  if (at >= 0) kept.current = { row: listed[at], at }
  const last = kept.current
  if (at >= 0 || !last || last.row.key !== id) return listed
  const row: QueueRow = last.row.here
    ? { ...last.row, approval: now ?? last.row.approval }
    : { ...last.row, over: true }
  return listed.toSpliced(last.at, 0, row)
}

function Filters({
  search,
  onChange,
  children,
}: {
  search: ApprovalsSearch
  onChange: (f: Omit<ApprovalsSearch, "id">) => void
  children: React.ReactNode
}) {
  const agents = useQuery(q.agentsSummary())
  const tools = useQuery(q.tools())
  const options = (names: string[], chosen: string | undefined) =>
    [...new Set(chosen ? [...names, chosen] : names)]
      .sort()
      .map((n) => ({ value: n, label: n }))
  return (
    <FilterBar right={children}>
      {search.status && (
        <FilterSelect
          label="Outcome"
          value={search.status === "decided" ? undefined : search.status}
          options={OUTCOMES.map((s) => ({
            value: s,
            label: approvalState({ status: s }).label,
          }))}
          onChange={(status) => onChange({ status: status ?? "decided" })}
        />
      )}
      <FilterSelect
        label="Agent"
        value={search.agent}
        options={options(
          (agents.data?.agents ?? []).map((a) => a.name),
          search.agent
        )}
        onChange={(agent) => onChange({ agent })}
      />
      <FilterSelect
        label="Tool"
        value={search.tool}
        options={options(
          (tools.data?.tools ?? [])
            .filter(
              (t) =>
                t.needs_approval ||
                t.agents.some((a) => a.versions.some((v) => v.needs_approval))
            )
            .map((t) => t.name),
          search.tool
        )}
        onChange={(tool) => onChange({ tool })}
      />
      {search.run && (
        <span className="inline-flex h-6 flex-none items-center gap-1 rounded-sm bg-muted pr-0.5 pl-2 text-xs">
          one run&apos;s approvals
          <button
            type="button"
            aria-label="Show every run's approvals"
            onClick={() => onChange({ run: undefined })}
            className="flex size-5 items-center justify-center rounded-sm text-subtle-foreground outline-none hover:bg-background hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring"
          >
            <XIcon className="size-3" />
          </button>
        </span>
      )}
    </FilterBar>
  )
}

function Nothing({
  filtered,
  waiting,
  onClear,
}: {
  filtered: boolean
  waiting: boolean
  onClear: () => void
}) {
  if (filtered)
    return (
      <EmptyState
        title="No call matches these filters"
        action={
          <Button size="sm" variant="secondary" onClick={onClear}>
            Clear filters
          </Button>
        }
      />
    )
  return waiting ? (
    <EmptyState icon={CircleCheckIcon} title="Nothing waits for you">
      A call appears here when an agent asks a person before it runs a tool.
    </EmptyState>
  ) : (
    <EmptyState title="Nothing was decided yet" />
  )
}

/** LoadMore: it stays when there is no more, so that the focus on it is
 * not lost. */
function LoadMore({
  more,
  busy,
  onMore,
}: {
  more: boolean
  busy: boolean
  onMore: () => void
}) {
  const [used, setUsed] = React.useState(false)
  if (!more && !used) return null
  return (
    <Button
      size="sm"
      variant="ghost"
      className="m-2 self-center"
      aria-disabled={!more || busy}
      onClick={() => {
        setUsed(true)
        if (more && !busy) onMore()
      }}
    >
      {busy ? "Loading…" : more ? "Load more" : "That is all of them"}
    </Button>
  )
}
