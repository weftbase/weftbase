import { useInfiniteQuery, useQuery } from "@tanstack/react-query"
import { Link, createFileRoute } from "@tanstack/react-router"

import { useLiveState } from "@/components/console/app-shell"
import { DataTable } from "@/components/console/data-table"
import type { Column } from "@/components/console/data-table"
import {
  EmptyState,
  ErrorState,
  LoadingRows,
  StaleLine,
} from "@/components/console/empty-state"
import {
  FilterBar,
  FilterSelect,
  SearchInput,
} from "@/components/console/filter-bar"
import { Page, PageHeader } from "@/components/console/page-header"
import { RelativeTime } from "@/components/console/relative-time"
import { forkOrigin, sessionTitle } from "@/components/console/session/model"
import { OutcomeStrip } from "@/components/console/session/outcome-strip"
import { runsIn } from "@/components/console/session/header"
import { LivePill, StatusDot } from "@/components/console/status"
import { Button } from "@/components/ui/button"
import { q } from "@/lib/api/queries"
import { SESSION_LABEL, STATUS_HINT } from "@/lib/api/status"
import type { SessionRow } from "@/lib/api/types"
import { cost, costNote, count } from "@/lib/format"
import {
  SESSION_STATES,
  sessionLink,
  useSetSearch,
  validateSessions,
} from "@/lib/search"
import type { SessionsSearch } from "@/lib/search"
import { cn } from "@/lib/utils"

// Sessions: the dense list of conversations, newest activity first,
// live. One filter bar (search, status, agent), all of it in the URL.
// The search also finds a session by its public id or its own id.
export const Route = createFileRoute("/sessions/")({
  validateSearch: validateSessions,
  head: () => ({ meta: [{ title: "Sessions · weftbase" }] }),
  component: SessionsPage,
})

const STATE_LABEL: Record<(typeof SESSION_STATES)[number], string> = {
  ...SESSION_LABEL,
  failed: "Has a failed turn",
}

const COLUMNS: Column<SessionRow>[] = [
  {
    key: "state",
    header: "Status",
    width: "clamp(104px, 20vw, 192px)",
    cell: (s) => (
      <span className="flex min-w-0 items-center gap-1.5">
        <StatusDot state={s.status} session />
        <span
          className="w-[72px] flex-none truncate"
          title={STATUS_HINT[s.status]}
        >
          {SESSION_LABEL[s.status]}
        </span>
        <OutcomeStrip session={s} className="max-[720px]:hidden" />
      </span>
    ),
  },
  {
    key: "title",
    header: "Session",
    width: "minmax(110px, 1fr)",
    cell: (s) => <Title session={s} />,
  },
  {
    key: "agent",
    hideBelow: 560,
    header: "Agent",
    width: "minmax(88px, 0.25fr)",
    muted: true,
    cell: (s) => s.agent || "—",
  },
  {
    key: "place",
    hideBelow: 860,
    header: "Runs in",
    width: "minmax(88px, 0.25fr)",
    muted: true,
    cell: (s) => runsIn(s) || "an app",
  },
  {
    key: "turns",
    hideBelow: 700,
    header: "Turns",
    width: "56px",
    align: "right",
    mono: true,
    cell: (s) => count(s.turns),
  },
  {
    key: "cost",
    hideBelow: 560,
    header: "Cost",
    width: "136px",
    align: "right",
    mono: true,
    cell: (s) => <span title={costNote(s)}>{cost(s)}</span>,
  },
  {
    key: "last",
    header: "Last activity",
    width: "96px",
    align: "right",
    muted: true,
    cell: (s) => <RelativeTime time={s.last_seen} />,
  },
]

/** Title: what a session is called, and what it began with when that
 * says something else; a fork, of which. */
function Title({ session: s }: { session: SessionRow }) {
  const title = sessionTitle(s)
  const says = s.first_prompt && s.first_prompt !== title && s.first_prompt
  const origin = s.forked_from_session && forkOrigin(s.forked_from_session)
  return (
    <span className="flex min-w-0 items-baseline gap-1.5">
      <span
        className={cn(
          "min-w-0 truncate",
          s.title || s.first_prompt ? "font-medium" : "text-muted-foreground"
        )}
      >
        {title}
      </span>
      {origin && (
        <span
          className="max-w-40 min-w-[52px] shrink-[9999] truncate text-xs text-muted-foreground"
          title={`Fork of ${origin.session}`}
        >
          fork
        </span>
      )}
      {s.namespace && (
        <span
          className="max-w-32 flex-none truncate rounded-sm border px-1 font-mono text-[11px] leading-4 text-muted-foreground max-[720px]:hidden"
          title={`Namespace ${s.namespace}`}
        >
          {s.namespace}
        </span>
      )}
      {says && (
        <span className="min-w-0 flex-1 basis-0 truncate text-muted-foreground">
          {says}
        </span>
      )}
    </span>
  )
}

function SessionsPage() {
  const search = Route.useSearch()
  const set = useSetSearch<SessionsSearch>(Route.fullPath)
  const live = useLiveState()
  const sessions = useInfiniteQuery(
    q.sessionsList({ q: search.q, state: search.state, agent: search.agent })
  )
  // Agent names: every agent that ran in the last 30 days.
  const agents = useQuery(q.options("agent"))
  const names = (agents.data?.groups.map((g) => g.key) ?? []).filter(Boolean)
  if (search.agent && !names.includes(search.agent)) names.push(search.agent)

  const filtered = Boolean(search.q || search.state || search.agent)
  const rows = sessions.data?.pages.flatMap((p) => p.sessions) ?? []
  const total = sessions.data?.pages[0]?.total

  return (
    <Page
      flush
      header={<PageHeader title="Sessions" meta={<LivePill state={live} />} />}
      bar={
        <FilterBar
          right={
            total !== undefined && (
              <span className="font-mono tabular-nums">
                {count(total)} {total === 1 ? "session" : "sessions"}
              </span>
            )
          }
        >
          <SearchInput
            value={search.q}
            onChange={(v) => set({ q: v })}
            placeholder="Search sessions or paste an id"
          />
          <FilterSelect
            label="Status"
            value={search.state}
            options={SESSION_STATES.map((s) => ({
              value: s,
              label: STATE_LABEL[s],
            }))}
            onChange={(state) => set({ state })}
          />
          <FilterSelect
            label="Agent"
            value={search.agent}
            options={names.sort().map((n) => ({ value: n, label: n }))}
            onChange={(agent) => set({ agent })}
          />
        </FilterBar>
      }
    >
      <StaleLine read={sessions} what="The sessions" />
      {sessions.error && !sessions.data ? (
        <ErrorState
          error={sessions.error}
          what="Sessions"
          onRetry={() => void sessions.refetch()}
        />
      ) : !sessions.data ? (
        <LoadingRows rows={12} />
      ) : rows.length === 0 ? (
        filtered ? (
          <EmptyState
            title="No sessions match these filters"
            action={
              <Button
                size="sm"
                variant="secondary"
                onClick={() =>
                  set({ q: undefined, state: undefined, agent: undefined })
                }
              >
                Clear filters
              </Button>
            }
          >
            {search.q !== undefined && (
              <p>
                Sessions are searched by title, first message and id. For a
                later message, search the runs.
              </p>
            )}
            <RunWithPublicId word={search.q} />
          </EmptyState>
        ) : (
          <EmptyState title="No sessions yet">
            A session appears here when runs carry a session id: a session is
            one conversation, turn by turn.
          </EmptyState>
        )
      ) : (
        <DataTable
          label="Sessions"
          columns={COLUMNS}
          rows={rows}
          rowKey={(s) => JSON.stringify([s.namespace, s.session_id])}
          rowLink={(s) => sessionLink(s)}
          footer={
            sessions.hasNextPage ? (
              <Button
                size="sm"
                variant="ghost"
                disabled={sessions.isFetchingNextPage}
                onClick={() => void sessions.fetchNextPage()}
              >
                {sessions.isFetchingNextPage ? "Loading…" : "Load more"}
              </Button>
            ) : undefined
          }
        />
      )}
    </Page>
  )
}

/** RunWithPublicId: the search found no session, but the word may be a
 * public id that runs outside any session carry. Then the run is one
 * click away instead of a dead end. */
function RunWithPublicId({ word }: { word: string | undefined }) {
  const id = word?.trim() ?? ""
  const runs = useQuery({
    ...q.runsPage({ public_id: id, limit: 1 }),
    enabled: id !== "" && !/\s/.test(id),
  })
  const run = runs.data?.runs.at(0)
  if (!run) return null
  return (
    <>
      A run of {run.agent} carries the public id{" "}
      <span className="font-mono">{id}</span>, outside any session.{" "}
      <Link
        to="/runs/$runId"
        params={{ runId: run.id }}
        className="font-medium text-foreground underline-offset-2 hover:underline"
      >
        Open the run
      </Link>
    </>
  )
}
